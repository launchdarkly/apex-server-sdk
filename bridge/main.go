package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	LD_BASE_URI   = "https://sdk.launchdarkly.com"
	LD_EVENTS_URI = "https://events.launchdarkly.com"
	LD_STREAM_URI = "https://stream.launchdarkly.com"
	OAUTH_URI     = "https://login.salesforce.com/services/oauth2/token"
	// DEFAULT_STREAM_INITIAL_RECONNECT_DELAY is the first delay before the bridge
	// reconnects a dropped stream, as accepted by STREAM_INITIAL_RECONNECT_DELAY. Each
	// consecutive failure doubles it, up to STREAM_MAX_RETRY_DELAY.
	DEFAULT_STREAM_INITIAL_RECONNECT_DELAY = 1 * time.Second
	// DEFAULT_STREAM_MIN_PUSH_INTERVAL is the least time between two pushes of streamed
	// flag data to Salesforce, as accepted by STREAM_MIN_PUSH_INTERVAL. It is the
	// shortest interval that does not earn the warning about org-wide API limits: a
	// burst of flag changes still costs the org a push every few seconds rather than a
	// push per change, while a change that follows another closely lands within seconds
	// rather than up to a poll interval later. Refer to dataPushLoop.
	DEFAULT_STREAM_MIN_PUSH_INTERVAL = EVENT_POLL_INTERVAL_WARN_THRESHOLD
	// The OAuth flows the bridge can use to authenticate to Salesforce, as accepted by
	// OAUTH_GRANT_TYPE.
	//
	// GRANT_CLIENT_CREDENTIALS is the one to prefer for a new deployment: it needs no
	// certificate to generate or rotate, no username -- the run-as identity is designated
	// on the app in Salesforce -- and it sends no time-bound assertion, so it is
	// indifferent to host clock skew.
	//
	// GRANT_PASSWORD is deprecated. Salesforce disables the username-password flow by
	// default on new orgs and is retiring it, and it requires a security token appended to
	// the password.
	GRANT_JWT_BEARER         = "jwt-bearer"
	GRANT_CLIENT_CREDENTIALS = "client-credentials"
	GRANT_PASSWORD           = "password"
	DEFAULT_POLL_INTERVAL    = 30 * time.Second
	SDK_VERSION              = "1.7.0" // x-release-please-version
	USER_AGENT               = "ApexServerClient/" + SDK_VERSION
	HTTP_TIMEOUT             = 30 * time.Second
	// MIN_FLAG_POLL_INTERVAL is the shortest FLAG_POLL_INTERVAL the bridge honors,
	// matching the minimum polling interval used across LaunchDarkly's server SDKs.
	// A shorter configured value is clamped up to it.
	//
	// This must stay less than or equal to DEFAULT_POLL_INTERVAL. The fallback is
	// range-checked along with everything else, so a minimum above the default would
	// clamp the default itself and make it unreachable.
	//
	// EVENT_POLL_INTERVAL has no counterpart: draining events more often is a
	// legitimate tradeoff against Salesforce API consumption, so its only rule is
	// that the interval be positive.
	MIN_FLAG_POLL_INTERVAL = 30 * time.Second
	// EVENT_POLL_INTERVAL_WARN_THRESHOLD is the point below which a configured
	// EVENT_POLL_INTERVAL earns a warning at startup. It is advisory only -- no floor
	// is enforced, because whether a short interval is affordable depends on the org's
	// edition and license count, which the bridge cannot know.
	//
	// 5s is where the cost stops being incidental against the smallest production
	// allocation. Enterprise and Professional orgs start at 100,000 API calls per 24
	// hours, and a 5s drain spends roughly 17,280 of them, about 17%. Below that the
	// curve steepens fast: 2s is around 43% and 1s around 86% of the same allocation.
	EVENT_POLL_INTERVAL_WARN_THRESHOLD = 5 * time.Second
	// EVENT_PUSH_RETRY_DELAY is how long eventLoop waits between the two attempts it
	// makes at pushing a batch of events to LaunchDarkly. It matches the delay the
	// other LaunchDarkly server SDKs use between the same two attempts.
	//
	// It seeds a Bridge field rather than being read where the push happens, so tests
	// can shorten it. Nothing else changes it, and no environment variable exposes it.
	EVENT_PUSH_RETRY_DELAY = 1 * time.Second
	// MAX_EVENT_FLUSH_WORKERS is how many event pushes the bridge runs at once. It
	// matches maxFlushWorkers in the other LaunchDarkly server SDKs.
	//
	// The push runs apart from the drain so that a slow events endpoint does not hold up
	// the next drain. Concurrency is bounded rather than unlimited, because the bound is
	// what makes the backpressure decision below meaningful.
	MAX_EVENT_FLUSH_WORKERS = 5
	// FLUSH_DRAIN_GRACE is how long eventLoop waits at shutdown for pushes that are
	// already running.
	//
	// A push that is still in flight holds events Salesforce has already deleted, so
	// abandoning it loses them. Waiting is bounded rather than open-ended: HTTP_TIMEOUT
	// alone allows 30s per attempt, and a shutdown that takes that long reads as a hang.
	// The bridge waits briefly, which saves the batch whenever the push is merely in
	// progress, then gives up and says how many it abandoned.
	FLUSH_DRAIN_GRACE = 5 * time.Second
	// MAX_EVENT_PUSH_ATTEMPTS is how many times eventLoop sends one batch of events
	// before it abandons them. Two means the original attempt and one retry, matching
	// the other LaunchDarkly server SDKs.
	MAX_EVENT_PUSH_ATTEMPTS = 2
	// INSTANCE_ID_HEADER is the HTTP header used to identify this bridge instance for
	// estimating server-connection-minutes when polling LaunchDarkly. Its value is a
	// v4 UUID generated once per bridge process and constant for that process's lifetime.
	//
	// See: sdk-specs / SCMP-server-connection-minutes-polling (section 1.1).
	INSTANCE_ID_HEADER = "X-LaunchDarkly-Instance-Id"
	// PAYLOAD_ID_HEADER identifies one batch of events. LaunchDarkly deduplicates on it,
	// so a batch that is sent twice is ingested once. The value is generated per batch
	// and repeated by that batch's retry, which is what makes the retry safe.
	PAYLOAD_ID_HEADER = "X-LaunchDarkly-Payload-ID"
	// SCOPE_HEADER names the LaunchDarkly scope on Salesforce-bound requests, so the
	// org can scope stored flag data and queued events to one of them. It is sent only
	// when LD_SCOPE_KEY is configured, which keeps a bridge that has not opted in
	// indistinguishable from one running an older version.
	SCOPE_HEADER = "LD-Scope-Key"
	// MAX_EVENTS_PARAM bounds how many events one drain reads and deletes, and
	// MAX_EVENTS_PER_DRAIN is what the bridge asks for by default. 10,000 is the rows
	// one Apex transaction can delete, and a drain deletes exactly the rows it read.
	// The org enforces the same ceiling, so the value sent is a request.
	MAX_EVENTS_PARAM     = "maxEvents"
	MAX_EVENTS_PER_DRAIN = 10000
)

type Bridge struct {
	// restClient makes every request that has a definite end: polls, event posts,
	// token requests, and pushes to the org. The stream has its own client, because this
	// one's Timeout bounds the whole exchange and a stream never ends.
	restClient    http.Client
	salesforceURL string
	// salesforceInstanceURL is the instance_url of the last auth response. It is compared
	// against SALESFORCE_URL after a refused request and read nowhere else, and it is
	// guarded by lock, because both loops authenticate through requestWithOauth.
	salesforceInstanceURL string
	launchDarklyKey       string
	launchDarklyBaseURI   string
	launchDarklyEventsURI string
	launchDarklyStreamURI string
	// streaming selects how flags are delivered. False, the default, polls
	// launchDarklyBaseURI every flagPollInterval; true holds a streaming connection to
	// LaunchDarkly and pushes each change as it arrives. Refer to stream.go. Every
	// field below it down to dataPushMinInterval is set only when streaming.
	streaming bool
	// streamInitialReconnectDelay is the first delay before a dropped stream is
	// reconnected, streamExtendedRetryDelay the first delay after a status a retry is
	// unlikely to fix, and streamReadTimeout how long the stream may stay silent before
	// it is dropped. The last two always hold STREAM_EXTENDED_RETRY_DELAY and
	// STREAM_READ_TIMEOUT outside of tests.
	streamInitialReconnectDelay time.Duration
	streamExtendedRetryDelay    time.Duration
	// streamRetryResetInterval is how long the stream must be healthy before its
	// backoff starts over. It always holds STREAM_RETRY_RESET_INTERVAL outside of tests.
	streamRetryResetInterval time.Duration
	streamReadTimeout        time.Duration
	// streamClient is the HTTP client the stream uses. It is separate from restClient
	// because restClient's Timeout would end a stream after HTTP_TIMEOUT; refer to
	// newStreamClient.
	streamClient *http.Client
	// dataStore is the bridge's copy of the environment's flags and segments while
	// streaming, and dataChanged wakes dataPushLoop when it changes.
	dataStore   dataStore
	dataChanged chan struct{}
	// dataPushRetryDelay is how long dataPushLoop first waits before retrying a failed
	// push, and dataPushMinInterval the least time between two pushes. The first always
	// holds DATA_PUSH_RETRY_DELAY outside of tests.
	dataPushRetryDelay  time.Duration
	dataPushMinInterval time.Duration
	oauthId             string
	oauthSecret         string
	oauthUsername       string
	oauthPassword       string
	oauthCurrentToken   string
	oauthJWTKey         *rsa.PrivateKey
	// oauthGrantType is the resolved OAuth flow, always one of the GRANT_ constants.
	oauthGrantType string
	oauthURI       url.URL
	// instanceID is a v4 UUID generated once per bridge process. It is sent on every
	// LaunchDarkly-bound request (see INSTANCE_ID_HEADER) so the platform can estimate
	// server-connection-minutes for polling clients.
	instanceID string
	// scopeKey scopes this bridge's records within the Salesforce org. A scope is one
	// environment of one project, because LD_SDK_KEY names a single environment, so each
	// project and environment pair sharing an org needs its own value here. Empty means
	// unscoped, matching records that carry no scope. It must agree with the scope key
	// configured on the Apex side or evaluation finds no flag data.
	scopeKey string
	// eventPollInterval is how long eventLoop waits between drains of EventData__c,
	// and flagPollInterval is how long featureLoop waits between flag polls. Both
	// default to DEFAULT_POLL_INTERVAL and are configurable per loop.
	eventPollInterval time.Duration
	flagPollInterval  time.Duration
	// maxEventsPerDrain is how many events the bridge asks one drain to take. It rides
	// on the poll URI as MAX_EVENTS_PARAM. It is range-checked at startup, so it is
	// always positive and never above MAX_EVENTS_PER_DRAIN.
	maxEventsPerDrain int
	// eventPushRetryDelay is how long eventLoop waits before it retries an event
	// push. It always holds EVENT_PUSH_RETRY_DELAY outside of tests.
	eventPushRetryDelay time.Duration
	// flushSlots bounds how many event pushes run at once. It is created holding
	// MAX_EVENT_FLUSH_WORKERS tokens, and a cycle takes one before it drains.
	//
	// The token is taken before the drain rather than after, and that ordering is the
	// whole design. EventREST.prepareEvents deletes the rows as it hands them over, so a
	// batch drained with no free push is a batch with nowhere to go. Declining to drain
	// leaves the events in EventData__c instead, which is what the other LaunchDarkly
	// SDKs do when every flush worker is busy: they keep the events buffered rather than
	// dropping them. Here the org's table is that buffer.
	flushSlots chan struct{}
	// flushGroup counts pushes that are in flight, so shutdown can wait for them.
	flushGroup sync.WaitGroup
	// flushFatal carries an error that has to stop the daemon but was found on a push
	// goroutine, which cannot return from eventLoop. Capacity one: the first report is
	// as good as any later one.
	flushFatal chan error
	lock       sync.Mutex
	context    context.Context
	cancel     context.CancelFunc
}

func parseDurationFromEnv(name string, fallback time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		log.Printf("%s is not set, using the default of %s", name, fallback)
		return fallback
	}

	parsed, err := time.ParseDuration(raw)
	if err != nil {
		log.Printf("%s (%s) failed to parse to a duration, using %s", name, raw, fallback)
		return fallback
	}

	return parsed
}

// parseBoolFromEnv reads a boolean the way strconv.ParseBool does, so "true", "false",
// "1", "0", "t", "f" and their upper-case forms are all accepted. Anything else keeps
// the fallback and says so, matching how the duration variables behave.
func parseBoolFromEnv(name string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		log.Printf("%s is not set, using the default of %t", name, fallback)
		return fallback
	}

	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		log.Printf("%s (%s) is not a boolean, using %t", name, raw, fallback)
		return fallback
	}

	return parsed
}

func parseIntFromEnv(name string, fallback int) int {
	raw := os.Getenv(name)
	if raw == "" {
		log.Printf("%s is not set, using the default of %d", name, fallback)
		return fallback
	}

	parsed, err := strconv.Atoi(raw)
	if err != nil {
		log.Printf("%s (%s) failed to parse to an integer, using %d", name, raw, fallback)
		return fallback
	}

	return parsed
}

// resolveMaxEventsPerDrain reads MAX_EVENTS_PER_DRAIN and holds it to the range the org
// can honor.
//
// The range is checked here rather than left to the org so that a value the bridge cannot
// use is named at startup. The org lowers an over-large request as well, but a drain the
// org lowered says nothing about why it was lowered.
func resolveMaxEventsPerDrain() int {
	resolved := parseIntFromEnv("MAX_EVENTS_PER_DRAIN", MAX_EVENTS_PER_DRAIN)

	if resolved <= 0 {
		log.Printf("MAX_EVENTS_PER_DRAIN (%d) is non-positive, using %d", resolved, MAX_EVENTS_PER_DRAIN)
		return MAX_EVENTS_PER_DRAIN
	}

	if resolved > MAX_EVENTS_PER_DRAIN {
		log.Printf("MAX_EVENTS_PER_DRAIN (%d) is more than the %d rows one drain can delete, using %d",
			resolved, MAX_EVENTS_PER_DRAIN, MAX_EVENTS_PER_DRAIN)
		return MAX_EVENTS_PER_DRAIN
	}

	return resolved
}

// tokenEndpointFrom builds an org's token endpoint from its Apex REST URL.
//
// The client credentials grant is only accepted on the org's own domain; the shared
// login host answers "invalid_grant: request not supported on this domain". Since
// SALESFORCE_URL already names the right host, the endpoint is derived from it rather
// than being made the operator's problem to discover.
func tokenEndpointFrom(salesforceURL string) (string, error) {
	parsed, err := url.Parse(salesforceURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("cannot derive a token endpoint from SALESFORCE_URL '" +
			salesforceURL + "'; set OAUTH_URI explicitly")
	}

	return parsed.Scheme + "://" + parsed.Host + "/services/oauth2/token", nil
}

// resolveGrantType decides which OAuth flow to use.
//
// An explicit OAUTH_GRANT_TYPE always wins. When it is unset the flow is inferred from the
// credentials present, which is exactly how the bridge behaved before the variable existed:
// a JWT key means the JWT bearer grant, and its absence means the password grant. That keeps
// every deployment predating this option working untouched.
//
// Inference cannot be extended to the client credentials grant, because its credentials --
// OAUTH_ID and OAUTH_SECRET -- are a subset of the password grant's. Selecting it therefore
// requires saying so, which is the reason the variable exists.
func resolveGrantType(oauthJWTKey string) (string, error) {
	configured := strings.ToLower(strings.TrimSpace(os.Getenv("OAUTH_GRANT_TYPE")))

	if configured == "" {
		if oauthJWTKey != "" {
			return GRANT_JWT_BEARER, nil
		}
		return GRANT_PASSWORD, nil
	}

	switch configured {
	case GRANT_JWT_BEARER, GRANT_CLIENT_CREDENTIALS, GRANT_PASSWORD:
		return configured, nil
	}

	return "", errors.New("OAUTH_GRANT_TYPE '" + configured + "' is not recognized; use " +
		GRANT_JWT_BEARER + ", " + GRANT_CLIENT_CREDENTIALS + " or " + GRANT_PASSWORD)
}

// initFlushControls prepares the state that bounds and tracks concurrent event pushes.
// newBridge and the test helper both call it, so the token count has one definition.
func (bridge *Bridge) initFlushControls() {
	bridge.flushSlots = make(chan struct{}, MAX_EVENT_FLUSH_WORKERS)
	for i := 0; i < MAX_EVENT_FLUSH_WORKERS; i++ {
		bridge.flushSlots <- struct{}{}
	}

	bridge.flushFatal = make(chan error, 1)
}

func newBridge() (*Bridge, error) {
	var bridge Bridge

	bridge.launchDarklyKey = os.Getenv("LD_SDK_KEY")
	if bridge.launchDarklyKey == "" {
		return nil, errors.New("LD_SDK_KEY not set")
	}

	bridge.salesforceURL = os.Getenv("SALESFORCE_URL")
	if bridge.salesforceURL == "" {
		return nil, errors.New("SALESFORCE_URL not set")
	}

	bridge.launchDarklyBaseURI = os.Getenv("LD_BASE_URI")
	if bridge.launchDarklyBaseURI == "" {
		bridge.launchDarklyBaseURI = LD_BASE_URI
	}

	bridge.launchDarklyEventsURI = os.Getenv("LD_EVENTS_URI")
	if bridge.launchDarklyEventsURI == "" {
		bridge.launchDarklyEventsURI = LD_EVENTS_URI
	}

	bridge.launchDarklyStreamURI = os.Getenv("LD_STREAM_URI")
	if bridge.launchDarklyStreamURI == "" {
		bridge.launchDarklyStreamURI = LD_STREAM_URI
	}

	bridge.oauthId = os.Getenv("OAUTH_ID")
	if bridge.oauthId == "" {
		return nil, errors.New("OAUTH_ID not set")
	}

	oauthJWTKey := os.Getenv("OAUTH_JWT_KEY")

	grantType, err := resolveGrantType(oauthJWTKey)
	if err != nil {
		return nil, err
	}
	bridge.oauthGrantType = grantType

	// The token endpoint depends on the grant, so it is resolved after it.
	oauthURIString := os.Getenv("OAUTH_URI")
	if oauthURIString == "" {
		if grantType == GRANT_CLIENT_CREDENTIALS {
			derived, err := tokenEndpointFrom(bridge.salesforceURL)
			if err != nil {
				return nil, err
			}
			oauthURIString = derived
			log.Printf("OAUTH_URI is not set; using %s derived from SALESFORCE_URL, because the "+
				"client credentials grant is not accepted on the shared login host", derived)
		} else {
			oauthURIString = OAUTH_URI
		}
	}

	oauthURI, err := url.Parse(oauthURIString)
	if err != nil {
		return nil, errors.New("OAUTH_URI parse failed")
	}
	bridge.oauthURI = *oauthURI

	// A configured login host cannot work for this grant, and Salesforce's rejection --
	// "request not supported on this domain" -- does not point at the cause.
	if grantType == GRANT_CLIENT_CREDENTIALS {
		host := strings.ToLower(bridge.oauthURI.Host)
		if host == "login.salesforce.com" || host == "test.salesforce.com" {
			log.Printf("OAUTH_URI points at %s, which rejects the client credentials grant; "+
				"use the org's own domain, such as %s", host,
				"https://MyDomainName.my.salesforce.com/services/oauth2/token")
		}
	}
	log.Printf("authenticating to Salesforce with the %s grant", grantType)
	if grantType == GRANT_PASSWORD {
		log.Print("the password grant is deprecated: Salesforce disables it by default on new " +
			"orgs and is retiring it. Prefer " + GRANT_CLIENT_CREDENTIALS + " or " + GRANT_JWT_BEARER)
	}

	// Each grant needs a different subset of the OAUTH_ variables, so they are validated per
	// grant rather than unconditionally. In particular the client credentials grant needs no
	// username: the run-as identity is designated on the app in Salesforce.
	switch grantType {
	case GRANT_JWT_BEARER:
		if oauthJWTKey == "" {
			return nil, errors.New("OAUTH_JWT_KEY not set")
		}
		decodedString, err := base64.StdEncoding.DecodeString(oauthJWTKey)
		if err != nil {
			return nil, errors.New("OAUTH_JWT_KEY is not valid standard-encoding base64")
		}
		pem, _ := pem.Decode(decodedString)
		if pem == nil {
			return nil, errors.New("OAUTH_JWT_KEY is not a valid PEM-encoded block")
		}
		if pem.Type != "RSA PRIVATE KEY" {
			return nil, errors.New("OAUTH_JWT_KEY PEM block must be called 'RSA PRIVATE KEY'")
		}
		decodedX509, err := x509.ParsePKCS1PrivateKey(pem.Bytes)
		if err != nil {
			return nil, errors.New("OAUTH_JWT_KEY failed to decode PKCS1 private key from PEM bytes")
		}
		bridge.oauthJWTKey = decodedX509

		bridge.oauthUsername = os.Getenv("OAUTH_USERNAME")
		if bridge.oauthUsername == "" {
			return nil, errors.New("OAUTH_USERNAME not set")
		}
	case GRANT_CLIENT_CREDENTIALS:
		bridge.oauthSecret = os.Getenv("OAUTH_SECRET")
		if bridge.oauthSecret == "" {
			return nil, errors.New("OAUTH_SECRET not set")
		}
	case GRANT_PASSWORD:
		bridge.oauthPassword = os.Getenv("OAUTH_PASSWORD")
		if bridge.oauthPassword == "" {
			return nil, errors.New("OAUTH_PASSWORD not set")
		}
		bridge.oauthSecret = os.Getenv("OAUTH_SECRET")
		if bridge.oauthSecret == "" {
			return nil, errors.New("OAUTH_SECRET not set")
		}

		bridge.oauthUsername = os.Getenv("OAUTH_USERNAME")
		if bridge.oauthUsername == "" {
			return nil, errors.New("OAUTH_USERNAME not set")
		}
	}

	httpTimeoutDuration := HTTP_TIMEOUT
	httpTimeout := os.Getenv("HTTP_TIMEOUT")
	if httpTimeout != "" {
		httpTimeout, err := time.ParseDuration(httpTimeout)
		if err != nil {
			return nil, errors.New("HTTP_TIMEOUT parse failed")
		}
		if httpTimeout < 0 {
			return nil, errors.New("HTTP_TIMEOUT must be >= 0")
		}
		httpTimeoutDuration = httpTimeout
	}

	bridge.eventPollInterval = parseDurationFromEnv("EVENT_POLL_INTERVAL", DEFAULT_POLL_INTERVAL)
	if bridge.eventPollInterval <= 0 {
		log.Printf("%s duration (%s) is non-positive, using %s", "EVENT_POLL_INTERVAL", bridge.eventPollInterval, DEFAULT_POLL_INTERVAL)
		bridge.eventPollInterval = DEFAULT_POLL_INTERVAL
	}

	if bridge.eventPollInterval < EVENT_POLL_INTERVAL_WARN_THRESHOLD {
		log.Printf("%s duration (%s) is below %s, polling may trigger organization wide API limits",
			"EVENT_POLL_INTERVAL", bridge.eventPollInterval, EVENT_POLL_INTERVAL_WARN_THRESHOLD)
	}

	bridge.flagPollInterval = parseDurationFromEnv("FLAG_POLL_INTERVAL", DEFAULT_POLL_INTERVAL)
	if bridge.flagPollInterval < MIN_FLAG_POLL_INTERVAL {
		log.Printf("%s duration (%s) is less than the minimum of %s, using %s", "FLAG_POLL_INTERVAL", bridge.flagPollInterval, MIN_FLAG_POLL_INTERVAL, MIN_FLAG_POLL_INTERVAL)
		bridge.flagPollInterval = MIN_FLAG_POLL_INTERVAL
	}

	// Polling is the default, as it always has been. Streaming is opt-in until the next
	// major version: a long-lived connection is something proxies and firewalls often
	// have to be told to allow, and a deployment that upgrades must not find its flag
	// delivery depending on that. An operator who set the poll interval and turned
	// streaming on is told the interval has no effect.
	bridge.streaming = parseBoolFromEnv("FLAG_STREAMING", false)
	if bridge.streaming {
		if os.Getenv("FLAG_POLL_INTERVAL") != "" {
			log.Print("FLAG_POLL_INTERVAL has no effect while FLAG_STREAMING is on; " +
				"set FLAG_STREAMING=false to poll for flags instead")
		}

		bridge.streamInitialReconnectDelay = parseDurationFromEnv("STREAM_INITIAL_RECONNECT_DELAY",
			DEFAULT_STREAM_INITIAL_RECONNECT_DELAY)
		if bridge.streamInitialReconnectDelay <= 0 {
			log.Printf("%s duration (%s) is non-positive, using %s", "STREAM_INITIAL_RECONNECT_DELAY",
				bridge.streamInitialReconnectDelay, DEFAULT_STREAM_INITIAL_RECONNECT_DELAY)
			bridge.streamInitialReconnectDelay = DEFAULT_STREAM_INITIAL_RECONNECT_DELAY
		}
		// The library caps every delay at STREAM_MAX_RETRY_DELAY, so a larger first delay
		// has no effect. The cap also keeps the first delay below the slower schedule's.
		if bridge.streamInitialReconnectDelay > STREAM_MAX_RETRY_DELAY {
			log.Printf("%s duration (%s) is above %s, using %s", "STREAM_INITIAL_RECONNECT_DELAY",
				bridge.streamInitialReconnectDelay, STREAM_MAX_RETRY_DELAY, STREAM_MAX_RETRY_DELAY)
			bridge.streamInitialReconnectDelay = STREAM_MAX_RETRY_DELAY
		}

		// Zero is allowed, and means every change is pushed as soon as the one before it
		// has finished. It is warned about the way a short event interval is, since
		// under a burst of changes it costs the org a Salesforce API call per change.
		bridge.dataPushMinInterval = parseDurationFromEnv("STREAM_MIN_PUSH_INTERVAL",
			DEFAULT_STREAM_MIN_PUSH_INTERVAL)
		if bridge.dataPushMinInterval < 0 {
			log.Printf("%s duration (%s) is negative, using %s", "STREAM_MIN_PUSH_INTERVAL",
				bridge.dataPushMinInterval, DEFAULT_STREAM_MIN_PUSH_INTERVAL)
			bridge.dataPushMinInterval = DEFAULT_STREAM_MIN_PUSH_INTERVAL
		}
		if bridge.dataPushMinInterval < EVENT_POLL_INTERVAL_WARN_THRESHOLD {
			log.Printf("%s duration (%s) is below %s, a burst of flag changes may trigger organization wide API limits",
				"STREAM_MIN_PUSH_INTERVAL", bridge.dataPushMinInterval, EVENT_POLL_INTERVAL_WARN_THRESHOLD)
		}

		bridge.streamExtendedRetryDelay = STREAM_EXTENDED_RETRY_DELAY
		bridge.streamRetryResetInterval = STREAM_RETRY_RESET_INTERVAL
		bridge.streamReadTimeout = STREAM_READ_TIMEOUT
		bridge.dataPushRetryDelay = DATA_PUSH_RETRY_DELAY
		bridge.initDataStream(httpTimeoutDuration)

		log.Printf("delivering flags by streaming from %s, pushing to Salesforce at most every %s",
			bridge.launchDarklyStreamURI, bridge.dataPushMinInterval)
	} else {
		log.Printf("delivering flags by polling %s every %s", bridge.launchDarklyBaseURI, bridge.flagPollInterval)
	}

	bridge.maxEventsPerDrain = resolveMaxEventsPerDrain()

	bridge.eventPushRetryDelay = EVENT_PUSH_RETRY_DELAY

	bridge.initFlushControls()

	bridge.restClient = http.Client{
		Timeout: httpTimeoutDuration,
	}

	// Optional. Unset means this bridge owns the records that carry no scope, which is
	// both the behavior from before scoping and the state an existing deployment upgrades
	// into without changing anything. Logged either way, because a mismatch against the
	// Apex-side scope key produces no error -- evaluation simply finds no flag data and
	// every variation returns its fallback.
	bridge.scopeKey = strings.TrimSpace(os.Getenv("LD_SCOPE_KEY"))
	if bridge.scopeKey == "" {
		log.Print("LD_SCOPE_KEY is not set, scoping to records with no scope")
	} else {
		log.Printf("LD_SCOPE_KEY is %q; the Apex client must be configured with the same value",
			bridge.scopeKey)
	}

	context, cancel := context.WithCancel(context.Background())
	bridge.context = context
	bridge.cancel = cancel

	// Generate a stable v4 UUID once per bridge instance. This identifier travels on
	// every LaunchDarkly-bound request via INSTANCE_ID_HEADER for the lifetime of the
	// process, per the SCMP-server-connection-minutes-polling spec.
	bridge.instanceID = uuid.New().String()

	return &bridge, nil
}

type AuthBody struct {
	AccessToken string `json:"access_token"`
	// InstanceURL is the URL Salesforce issued the session for, and the only place that
	// URL appears. All three grants the bridge uses return it.
	InstanceURL string `json:"instance_url"`
}

type JWTClaim struct {
	ISS string `json:"iss"`
	Sub string `json:"sub"`
	Aud string `json:"aud"`
	Exp string `json:"exp"`
}

func (bridge *Bridge) makeJWT() (*string, error) {
	var claim JWTClaim

	claim.ISS = bridge.oauthId
	claim.Sub = bridge.oauthUsername
	claim.Aud = bridge.oauthURI.Host
	claim.Exp = strconv.FormatInt(time.Now().Unix()+(60*2), 10)

	bytesClaim, err := json.Marshal(claim)
	if err != nil {
		return nil, err
	}
	base64Header := base64.URLEncoding.EncodeToString([]byte("{\"alg\":\"RS256\"}"))
	base64Claim := base64.URLEncoding.EncodeToString(bytesClaim)
	jwt := base64Header + "." + base64Claim

	hasher := sha256.New()
	hasher.Write([]byte(jwt))
	digest := hasher.Sum(nil)

	signature, err := rsa.SignPKCS1v15(rand.Reader, bridge.oauthJWTKey, crypto.SHA256, digest)
	if err != nil {
		return nil, err
	}
	base64Signature := base64.URLEncoding.EncodeToString(signature)
	jwt += "." + base64Signature

	return &jwt, nil
}

func (bridge *Bridge) authorizeSalesforce() (error, bool) {
	query := url.Values{}
	switch bridge.oauthGrantType {
	case GRANT_JWT_BEARER:
		jwt, err := bridge.makeJWT()
		if err != nil {
			return err, true
		}
		query.Add("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
		query.Add("assertion", *jwt)
	case GRANT_CLIENT_CREDENTIALS:
		// No username: the app in Salesforce designates the run-as identity, so the
		// daemon holds no user credential at all.
		query.Add("grant_type", "client_credentials")
		query.Add("client_id", bridge.oauthId)
		query.Add("client_secret", bridge.oauthSecret)
	case GRANT_PASSWORD:
		query.Add("grant_type", "password")
		query.Add("client_id", bridge.oauthId)
		query.Add("client_secret", bridge.oauthSecret)
		query.Add("username", bridge.oauthUsername)
		query.Add("password", bridge.oauthPassword)
	default:
		// newBridge resolves the grant to one of the constants above and refuses to start
		// otherwise, so reaching here means the two have drifted apart.
		return errors.New("unsupported OAuth grant type '" + bridge.oauthGrantType + "'"), true
	}

	authRequest, err := http.NewRequest("POST", bridge.oauthURI.String(), strings.NewReader(query.Encode()))
	if err != nil {
		return err, true
	}

	authRequest.Header.Add("Content-Type", "application/x-www-form-urlencoded")

	authResponse, err := bridge.restClient.Do(authRequest)
	if err != nil {
		return err, false
	}
	// readErr is named apart from err because which error is in hand matters below. The
	// status line arrives ahead of the body, so net/http hands back a complete StatusCode
	// whether or not the body read finished. That makes the read error irrelevant to some
	// of the branches below and decisive in others, so each one judges it for itself
	// rather than one check up front settling it for all three.
	errorBody, readErr := ioutil.ReadAll(authResponse.Body)
	authResponse.Body.Close()

	// A 401 or 403 is Salesforce rejecting the credential, and it rejects the same
	// credential on every retry. The status code alone establishes that, so the failure
	// stays permanent even when the body arrives short. Here the body is a log detail and
	// nothing more, which makes the log line the only record of readErr. Returning readErr
	// instead would be the worse bug: the caller reads a non-permanent error as worth
	// retrying, so the daemon would spin forever against a credential that cannot work.
	if authResponse.StatusCode == 401 || authResponse.StatusCode == 403 {
		log.Print("Salesforce permanent auth failure: ", authResponse.StatusCode, string(errorBody), readErr)
		return errors.New("Salesforce Unauthorized"), true
	}

	// Every other non-200 turns the body into the error message, so a short read has to be
	// reported rather than quietly truncating what the caller logs. The status code goes in
	// the message either way. A token endpoint can answer with no body at all -- a 503 from
	// a load balancer in front of Salesforce does -- and errors.New on an empty body yields
	// an error that prints nothing.
	if authResponse.StatusCode != 200 {
		log.Print("Salesforce auth failure: ", authResponse.StatusCode, string(errorBody), readErr)
		if readErr != nil {
			// Wrapped rather than returned bare, so the status code reaches the
			// operator on this path as well. The caller only logs this error, and
			// "unexpected EOF" on its own does not say what failed.
			return fmt.Errorf("Salesforce auth failure, status %d, response body read failed: %w",
				authResponse.StatusCode, readErr), false
		}
		return errors.New("Salesforce auth failure, status " +
			strconv.Itoa(authResponse.StatusCode) + ": " + string(errorBody)), false
	}

	// A 200 whose body did not arrive in full cannot be trusted to hold the whole token
	// document, so the read error decides this branch. Retrying is right: Salesforce
	// accepted the credential, and only the transfer failed.
	if readErr != nil {
		return readErr, false
	}

	var parsed AuthBody
	json.Unmarshal(errorBody, &parsed)
	if parsed.AccessToken == "" {
		return errors.New("expected access token in body"), false
	}

	bridge.lock.Lock()
	defer bridge.lock.Unlock()
	bridge.oauthCurrentToken = parsed.AccessToken
	bridge.salesforceInstanceURL = parsed.InstanceURL

	return nil, false
}

// reportPossibleHostMismatch reports that SALESFORCE_URL and the URL Salesforce issued the
// session for disagree, after a Salesforce request has been refused twice.
//
// The second refusal is what makes it worth saying, the first usually being a token expiry
// that the refresh above fixes on its own. Nothing is compared while requests succeed,
// because a URL that differs can still be the right one and success settles that -- a
// SALESFORCE_URL carrying userinfo is the known wrong answer, since userinfo sits ahead of
// the host and so fails the test below. Neither URL is logged, because SALESFORCE_URL can
// carry a credential and neither is needed to act on the message.
func (bridge *Bridge) reportPossibleHostMismatch() {
	bridge.lock.Lock()
	instanceURL := bridge.salesforceInstanceURL
	bridge.lock.Unlock()

	// A prefix test, because SALESFORCE_URL carries the Apex REST path while instance_url
	// is a bare origin, so the two are never equal. An empty one is a prefix of anything.
	if strings.HasPrefix(strings.ToLower(bridge.salesforceURL), strings.ToLower(instanceURL)) {
		return
	}

	log.Print("Salesforce refused the request again after a token refresh, and SALESFORCE_URL " +
		"does not match the URL Salesforce issued the session for. A session is only valid on " +
		"the URL it was issued for, so check SALESFORCE_URL against the org's \"My Domain\" host.")
}

// drainAndClose finishes with a response whose body the caller does not need.
//
// Both halves matter. Closing releases the connection's file descriptor, and draining
// is what lets the transport put the connection back in its pool: a body that never
// reaches EOF leaves the connection unusable, so the next request has to dial a new
// one. Draining copies to ioutil.Discard rather than reading into a buffer, so an
// oversized error body costs bandwidth but is never held in memory.
//
// StatusCode and Header remain readable afterwards, so a caller can finish with a
// response before inspecting it.
func drainAndClose(response *http.Response) {
	_, _ = io.Copy(ioutil.Discard, response.Body)
	_ = response.Body.Close()
}

// sendWithToken stamps the current OAuth token on a request and sends it.
//
// It is a separate function because requestWithOauth can send the same request twice,
// and everything here has to happen again on the second attempt. The token is re-read
// from the bridge each time, so a second attempt carries what authorizeSalesforce just
// stored rather than the value that was refused.
//
// The body is replayed from GetBody, because the transport consumes and closes it while
// writing the request. Leaving that out fails intermittently rather than consistently,
// which is worse than failing outright: the transport sees a request that declared a
// ContentLength and then wrote no body, and if the attempt went out on a pooled connection
// it rewinds through GetBody and retries itself, so the bug stays invisible. That cover
// disappears as soon as the retry has to dial -- because the org closed the connection, or
// the pool reaped it while idle -- and the send fails with "ContentLength=N with Body
// length 0" instead.
//
// http.NewRequest supplies a GetBody for every body the bridge builds, and leaves it nil
// when the request carries no body at all, which is the case for both poll requests.
// Replaying on the first attempt swaps an unread body for an equivalent unread body, so
// the rule can live here, at the send, rather than only on the path that needs it.
func (bridge *Bridge) sendWithToken(request *http.Request) (*http.Response, error) {
	bridge.lock.Lock()
	token := bridge.oauthCurrentToken
	bridge.lock.Unlock()

	request.Header.Set("Authorization", "Bearer "+token)

	// Every Salesforce-bound request goes through this function, so the scope is stamped
	// here rather than at each call site. When unset the header is omitted entirely, so the
	// request is indistinguishable from one sent by a bridge predating scope
	// support -- which is what makes either upgrade order safe.
	if bridge.scopeKey != "" {
		request.Header.Set(SCOPE_HEADER, bridge.scopeKey)
	}

	if request.GetBody != nil {
		body, err := request.GetBody()
		if err != nil {
			return nil, err
		}
		request.Body = body
	}

	return bridge.restClient.Do(request)
}

// requestWithOauth sends a Salesforce-bound request, and on a rejected token refreshes
// it and sends the request a second time.
//
// The second attempt is what makes a token expiry cheap. Salesforce ends a session on
// its own schedule, so the bridge only learns its token is dead by having a request
// refused. Refreshing alone leaves the new token unused until the next cycle, and the
// caller has already treated this one as failed -- so a routine expiry costs a whole
// poll interval of stale flag data or undelivered events. Sending again costs one round
// trip instead.
//
// One retry, never more. A token minted seconds ago being refused is not an expiry, so
// refreshing again cannot change the answer: it means the connected app's permissions or its
// run-as identity changed, or the request is going to a host the session does not belong to.
// That response is handed back as it stands, so the loop logs it and waits, instead of
// spending the org's API allocation on a rejection that repeats.
//
// The caller owns the returned response and must finish with it. Every response this
// function does not return is drained and closed here, so nothing keeps holding a
// connection and nothing is closed twice.
func (bridge *Bridge) requestWithOauth(request *http.Request) (*http.Response, error, bool) {
	response, err := bridge.sendWithToken(request)
	if err != nil {
		return nil, err, false
	}

	if response.StatusCode != 401 && response.StatusCode != 403 {
		return response, nil, false
	}

	// No path below returns this response or reads its body, so finish with it here.
	// Draining before authorizing also returns the connection to the pool in time for the
	// token request to reuse it.
	drainAndClose(response)

	err, permanent := bridge.authorizeSalesforce()
	if err != nil {
		return nil, err, permanent
	}

	response, err = bridge.sendWithToken(request)
	if err != nil {
		return nil, err, false
	}

	// A token minted seconds ago being refused is the one moment a hint cannot be premature.
	if response.StatusCode == 401 || response.StatusCode == 403 {
		bridge.reportPossibleHostMismatch()
	}

	return response, nil, false
}

// waitForEventCycle waits out the event poll interval. It reports whether another cycle
// should run, so a shutdown during the wait ends the loop instead of polling again.
func (bridge *Bridge) waitForEventCycle() bool {
	log.Print("event polling waiting for: ", bridge.eventPollInterval)

	select {
	case <-bridge.context.Done():
		return false
	case <-time.After(bridge.eventPollInterval):
		return true
	}
}

// shutdownError reports why the loop is stopping. A push goroutine that met a permanent
// failure leaves it here and cancels the context, so the loop wakes and answers with that
// error rather than reporting a clean stop.
func (bridge *Bridge) shutdownError() error {
	select {
	case err := <-bridge.flushFatal:
		return err
	default:
		return nil
	}
}

// reportFlushFatal records a failure that has to stop the daemon and wakes the loop.
//
// The send does not block. A second push meeting the same rejection has nothing to add,
// and the daemon is already on its way out.
func (bridge *Bridge) reportFlushFatal(err error) {
	select {
	case bridge.flushFatal <- err:
	default:
	}

	bridge.cancel()
}

// awaitFlushes gives pushes that are still running a bounded chance to finish.
//
// Those pushes hold events Salesforce has already deleted, so leaving without them loses
// the batches. The wait is capped because a push can legitimately occupy HTTP_TIMEOUT, and
// a shutdown that takes that long is indistinguishable from a hang. Whatever is still
// running when the grace period ends is abandoned and counted.
func (bridge *Bridge) awaitFlushes() {
	done := make(chan struct{})
	go func() {
		bridge.flushGroup.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(FLUSH_DRAIN_GRACE):
		log.Print("gave up waiting for event pushes still running after ", FLUSH_DRAIN_GRACE,
			"; those batches are lost")
	}
}

// flushEvents pushes one batch of events to LaunchDarkly and releases the slot it was
// given. It runs on its own goroutine so the drain does not wait for the push.
//
// The batch has already been deleted from Salesforce, so nothing here can put it back. A
// batch that fails every attempt is gone.
func (bridge *Bridge) flushEvents(pushURI string, pollBytes []byte) {
	defer bridge.flushGroup.Done()
	defer func() { bridge.flushSlots <- struct{}{} }()

	// Generated per batch rather than per attempt, and deliberately outside the loop
	// below. A retry that carried a fresh id would look like a new batch to LaunchDarkly,
	// so the events would be counted twice.
	//
	// That matters for the one failure a retry cannot see: an attempt the service
	// accepted whose response never reached the bridge. The retry cannot tell that from
	// an attempt nobody received, so it sends again either way, and this header is what
	// keeps the first outcome from double-counting. It mirrors the reference Go SDK's
	// event sender.
	payloadID := uuid.New().String()

	// The push gets two attempts a second apart, which is what the other LaunchDarkly
	// server SDKs give it. Most push failures are transient -- a dropped connection, a
	// rate limit, one unhealthy node answering 503 -- and a second attempt clears them
	// without waiting for another batch.
	for attempt := 1; attempt <= MAX_EVENT_PUSH_ATTEMPTS; attempt++ {
		if attempt > 1 {
			log.Print("retrying the event push in: ", bridge.eventPushRetryDelay)

			// The delay watches the context as well as the clock, so a shutdown during
			// it abandons the retry rather than holding the process open for it.
			select {
			case <-bridge.context.Done():
				log.Print("shutting down, abandoning the event push retry, this batch is lost")
				return
			case <-time.After(bridge.eventPushRetryDelay):
			}
		}

		// Each attempt builds its own request. client.Do reads the body to the end, so
		// sending one request twice would send the events once and an empty body after
		// that.
		pushRequest, err := http.NewRequest("POST", pushURI, bytes.NewReader(pollBytes))
		if err != nil {
			// The URI is fixed for the process, so this cannot improve on a retry.
			bridge.reportFlushFatal(err)
			return
		}

		pushRequest.Header.Set("Content-Type", "application/json")
		pushRequest.Header.Set("X-LaunchDarkly-Event-Schema", "3")
		pushRequest.Header.Set("Authorization", bridge.launchDarklyKey)
		pushRequest.Header.Set("User-Agent", USER_AGENT)
		// Sent on every LaunchDarkly-bound request (matches the reference Go SDK, where
		// DefaultHeaders carries the instance id across poll/stream/events).
		pushRequest.Header.Set(INSTANCE_ID_HEADER, bridge.instanceID)
		pushRequest.Header.Set(PAYLOAD_ID_HEADER, payloadID)

		log.Print("pushing events to: " + pushURI)

		pushResponse, err := bridge.restClient.Do(pushRequest)
		if err != nil {
			// A failure below the HTTP layer says nothing about the request, so another
			// attempt is always worth making. Only the attempt budget decides the
			// outcome here.
			log.Print("failed pushing events to LaunchDarkly: ", err,
				", ", pushDisposition(attempt, true))
			continue
		}
		// Only the status matters here, so the body is discarded rather than read.
		drainAndClose(pushResponse)

		// A retry cannot make a rejected SDK key acceptable, so an attempt spent on one
		// is wasted. The daemon stops instead, because the same key authorizes every
		// other LaunchDarkly request it makes.
		if pushResponse.StatusCode == 401 || pushResponse.StatusCode == 403 {
			bridge.reportFlushFatal(errors.New("Pushing events to LaunchDarkly unauthorized"))
			return
		}

		if pushResponse.StatusCode == 200 || pushResponse.StatusCode == 202 {
			return
		}

		recoverable := isHTTPErrorRecoverable(pushResponse.StatusCode)

		log.Print("event push expected 200/202 got: ", pushResponse.StatusCode,
			", ", pushDisposition(attempt, recoverable))

		if recoverable {
			continue
		}

		// The same request cannot recover, so this batch gets no retry. Which kind of
		// permanent failure it is still matters to whoever reads the log.
		//
		// The other SDKs stop event processing for a status that is not locally
		// recoverable, and keep going for one that is. The bridge cannot make that
		// distinction act yet: eventLoop returning cancels the context, which takes
		// featureLoop and flag delivery with it, so stopping the event side alone is not
		// available. Killing flag delivery over a misdirected events endpoint would be
		// worse than what the SDKs do, not closer to it. Both branches therefore drop the
		// batch and carry on, and differ in what they report. Decoupling the loops is what
		// would let the second one stop.
		if !isHTTPErrorLocallyRecoverable(pushResponse.StatusCode) {
			log.Print("the event push is failing for a reason no batch will satisfy; "+
				"check LD_EVENTS_URI and LD_SDK_KEY: ", pushURI)
		}

		return
	}
}

func (bridge *Bridge) eventLoop() error {
	// The parameter bounds what one drain reads and deletes. The org lowers it to the rows
	// one transaction can delete, so this is a request rather than a guarantee. It rides on
	// the URI, which also puts it in the poll log below.
	pollURI := fmt.Sprintf("%sevent?%s=%d", bridge.salesforceURL, MAX_EVENTS_PARAM, bridge.maxEventsPerDrain)
	pushURI := bridge.launchDarklyEventsURI + "/bulk"

	// Pushes outlive the cycle that started them, so the loop cannot simply return while
	// any are running -- they hold events the org has already deleted.
	defer bridge.awaitFlushes()

	for {
		// Taken before the drain. Refer to flushSlots for why the ordering is the point:
		// with no free push, not draining is what keeps this cycle's events in the org
		// rather than in a batch with nowhere to go.
		select {
		case <-bridge.flushSlots:
		default:
			log.Print("all ", MAX_EVENT_FLUSH_WORKERS, " event pushes are busy, leaving "+
				"this cycle's events in Salesforce")

			if !bridge.waitForEventCycle() {
				return bridge.shutdownError()
			}
			continue
		}

		// From here the slot is held. Every path either hands it to a push or returns it
		// at the end of the cycle.
		handedOff := false

		pollRequest, err := http.NewRequest("GET", pollURI, nil)
		if err != nil {
			return err
		}

		pollRequest.Header.Set("Content-Type", "application/json")

		log.Print("requesting events from: " + pollURI)
		pollResponse, err, permanent := bridge.requestWithOauth(pollRequest)
		if permanent {
			return errors.New("Requesting events from Salesforce OAuth failure")
		}

		if err != nil {
			log.Print("poll events failed")

			goto End
		} else {
			if pollResponse.StatusCode != 200 {
				// Nothing below needs the body, so stream it away instead of
				// allocating it.
				drainAndClose(pollResponse)
				log.Print("poll events expected 200 but got ", pollResponse.StatusCode)
				goto End
			}

			pollBytes, readErr := ioutil.ReadAll(pollResponse.Body)
			pollResponse.Body.Close()
			if readErr != nil {
				log.Print("failed to read poll events response body")
				goto End
			}

			if bytes.Equal(pollBytes, []byte("[]")) {
				log.Print("No new events skipping delivery")
				goto End
			}

			// The push runs on its own goroutine and releases the slot when it finishes,
			// so the next drain waits only for the poll interval rather than for
			// LaunchDarkly.
			bridge.flushGroup.Add(1)
			handedOff = true
			go bridge.flushEvents(pushURI, pollBytes)
		}

	End:
		if !handedOff {
			bridge.flushSlots <- struct{}{}
		}

		if !bridge.waitForEventCycle() {
			return bridge.shutdownError()
		}
	}
}

// pushDisposition says what becomes of a batch after a failed push attempt, so every
// failure the bridge logs also reports whether the events still have a chance. The
// other LaunchDarkly SDKs annotate their event push failures the same way, and without
// it a reader cannot tell a first failure from a final one -- the two lines are
// otherwise identical.
//
// A lost batch is named as lost, because nothing sends it again. Salesforce deleted the
// events as it handed them over, so no later cycle retries them.
//
// attempt counts from 1, matching the loop that calls this.
func pushDisposition(attempt int, recoverable bool) string {
	if !recoverable {
		return "not retryable, this batch is lost"
	}

	if attempt < MAX_EVENT_PUSH_ATTEMPTS {
		return "will retry"
	}

	return "out of attempts, this batch is lost"
}

// isHTTPErrorLocallyRecoverable reports whether a status the same request cannot recover
// from might still be recovered by a different one.
//
// It matches isHttpLocallyRecoverable in js-core, which the event senders use to separate
// two kinds of permanent failure. 413 rejects this payload's size; it says nothing about
// the endpoint or the key, so resending these bytes is pointless while the next batch may
// be perfectly fine. Every other permanent status reports something a different payload
// would not fix.
//
// The event push classifies with this rather than with isHTTPErrorRecoverable alone,
// because reusing the general function makes not retrying a 413 incidental -- it lands in
// the same bucket as a 404 -- rather than a decision a reader can see.
func isHTTPErrorLocallyRecoverable(statusCode int) bool {
	if statusCode == 413 {
		return true
	}

	return isHTTPErrorRecoverable(statusCode)
}

// isHTTPErrorRecoverable reports whether an HTTP error status might answer
// differently if the same request is sent again. It matches the function of the same
// name in go-sdk-events, so the bridge gives up on the statuses the other
// LaunchDarkly server SDKs give up on.
//
// Among the 4xx statuses only 400, 408 and 429 are recoverable. A request timeout and
// a rate limit both clear on their own, and LaunchDarkly's SDKs treat 400 as
// recoverable as well. Every other 4xx reports something wrong with the request
// itself, which repeating it verbatim cannot change.
//
// Everything outside 4xx is recoverable. That covers 5xx and any status the service
// has not returned before, so an unexpected one costs a retry rather than a batch.
func isHTTPErrorRecoverable(statusCode int) bool {
	if statusCode >= 400 && statusCode < 500 {
		switch statusCode {
		case 400, 408, 429:
			return true
		default:
			return false
		}
	}

	return true
}

// pushFlags sends one complete set of flag data to the org's store endpoint, which
// replaces everything the scope held with it. Both ways of getting flag data deliver
// through here: pollLoop with the body of a poll, dataPushLoop with a snapshot of the
// streamed store.
//
// The second value reports a failure no retry of this push can fix: a URI the request
// cannot be built from, or Salesforce rejecting the credential on a refresh. The caller
// stops the daemon on it. Every other failure is one the next push may not see.
//
// The request carries the bridge context, so a shutdown during a push ends the push
// rather than waiting out HTTP_TIMEOUT -- or, with HTTP_TIMEOUT at zero, forever.
//
// The body is a bytes.Reader rather than a bytes.Buffer, because requestWithOauth can
// send this request a second time after refreshing the token. Both give http.NewRequest
// enough to build a GetBody, so both replay as the code stands, but only the Reader is a
// read-only view of payload. A Buffer is a writable staging area that http.NewRequest
// snapshots once, so a later write to it would leave the two attempts sending different
// bytes.
func (bridge *Bridge) pushFlags(pushURI string, payload []byte) (error, bool) {
	pushRequest, err := http.NewRequestWithContext(bridge.context, "POST", pushURI, bytes.NewReader(payload))
	if err != nil {
		// Logged as well as returned, which is not redundant. run() reads one error from
		// each loop and returns only the first to arrive, so an error from here reaches
		// the operator only when the flag loop loses that race. The log line does not
		// depend on the race.
		log.Print("failed constructing flag push request: ", err)
		return err, true
	}
	pushRequest.Header.Set("Content-Type", "application/json")

	log.Print("pushing flags to: " + pushURI)
	pushResponse, err, permanent := bridge.requestWithOauth(pushRequest)
	if permanent {
		return errors.New("Feature push Salesforce OAuth failure"), true
	}
	if err != nil {
		return err, false
	}
	// Only the status matters here, so the body is discarded rather than read.
	drainAndClose(pushResponse)

	if pushResponse.StatusCode != 200 {
		return fmt.Errorf("push flags expected 200 got %d", pushResponse.StatusCode), false
	}

	return nil, false
}

// featureLoop keeps the org's flag data current with LaunchDarkly's, by whichever means
// the bridge is configured for. It returns when the bridge shuts down, or with the error
// that stopped it.
func (bridge *Bridge) featureLoop() error {
	if bridge.streaming {
		return bridge.streamLoop()
	}

	return bridge.pollLoop()
}

// pollLoop is featureLoop's polling form: it asks LaunchDarkly for all flag data every
// flagPollInterval, and pushes what it gets when the ETag says it changed.
func (bridge *Bridge) pollLoop() error {
	etag := ""

	pollURI := bridge.launchDarklyBaseURI + "/sdk/latest-all"

	for {
		pollRequest, err := http.NewRequest("GET", pollURI, nil)
		if err != nil {
			return err
		}

		pollRequest.Header.Set("Authorization", bridge.launchDarklyKey)
		pollRequest.Header.Set("User-Agent", USER_AGENT)
		pollRequest.Header.Set(INSTANCE_ID_HEADER, bridge.instanceID)

		if etag != "" {
			pollRequest.Header.Set("If-None-Match", etag)
		}

		log.Print("requesting flags from: " + pollURI)

		pollResponse, err := bridge.restClient.Do(pollRequest)

		if err != nil {
			log.Print("poll flags failed: ", err)

			goto End
		} else {
			if pollResponse.StatusCode != 200 {
				// None of the cases below need the body -- a 304 does not even carry
				// one -- so stream it away instead of allocating it.
				drainAndClose(pollResponse)

				if pollResponse.StatusCode == 401 || pollResponse.StatusCode == 403 {
					return errors.New("requesting flags unauthorized")
				}

				if pollResponse.StatusCode == 304 {
					log.Print("poll flags received 304 skipping update")
					goto End
				}

				log.Print("poll flags expected 200, got ", pollResponse.StatusCode)
				goto End
			}

			etag = ""

			pollBytes, readErr := ioutil.ReadAll(pollResponse.Body)
			pollResponse.Body.Close()
			if readErr != nil {
				log.Print("failed to read flag poll response body")
				goto End
			}

			err, permanent := bridge.pushFlags(bridge.salesforceURL+"store", pollBytes)
			if permanent {
				return err
			}
			if err != nil {
				// The ETag stays unset, so the next poll fetches the data again rather
				// than being told nothing changed while the org still holds the old set.
				log.Print("failed pushing flags to salesforce: ", err)
				goto End
			}

			etag = pollResponse.Header.Get("ETag")
		}

	End:
		log.Print("feature polling waiting for: ", bridge.flagPollInterval)

		select {
		case <-bridge.context.Done():
			return nil
		case <-time.After(bridge.flagPollInterval):
		}
	}
}

func (bridge *Bridge) run() error {
	err, _ := bridge.authorizeSalesforce()
	if err != nil {
		return err
	}

	c := make(chan error)
	go func() {
		c <- bridge.eventLoop()
		bridge.cancel()
	}()
	go func() {
		c <- bridge.featureLoop()
		bridge.cancel()
	}()

	err1 := <-c
	err2 := <-c

	if err1 != nil {
		return err1
	}

	return err2
}

func main() {
	bridge, err := newBridge()
	if err != nil {
		log.Fatal("Error creating bridge: ", err)
	}

	err = bridge.run()
	if err != nil {
		log.Fatal("Error running bridge: ", err)
	}
}
