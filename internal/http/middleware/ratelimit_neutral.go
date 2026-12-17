package middleware

// The rate-limit and captcha engine. EvaluateRateLimit returns a decision
// without writing the response; RateLimitHTTP, the one middleware for the
// standalone and embedded surfaces, writes the internal/api envelope.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/billing"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/captcha"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/iputil"
)

// RateLimitScopeIP / RateLimitScopeUser are the rate-limit subject scopes
// accepted by EvaluateRateLimit (combineRateLimitResults takes the strictest).
// RateLimitHTTP runs before authentication and populates RateLimitScopeIP only;
// authenticated staff actions have their own per-invoker limiter after the gate.
const (
	RateLimitScopeIP   = "ip"
	RateLimitScopeUser = "user"
)

// BucketMaxContentLength caps each bucket's request body; a larger declared
// Content-Length gets 413 before any counting or body read. Unlisted buckets
// (e.g. "webhook", capped per rail in the handler) are not checked here.
var BucketMaxContentLength = map[string]int64{
	"purchase":        64 << 10, // 64 KiB
	"subscriptions":   64 << 10, // 64 KiB
	"payment-methods": 64 << 10, // 64 KiB
}

// RateLimitSubject is one rate-limit/captcha subject: an IP or a user.
type RateLimitSubject struct {
	Scope string
	Value string
	Key   string
}

type rateLimitResult struct {
	allowed   bool
	remaining int
	reset     time.Duration
	count     int
}

type subjectRateLimitResult struct {
	subject RateLimitSubject
	result  rateLimitResult
}

// RateLimitOutcome is the engine's verdict; the caller writes the response.
type RateLimitOutcome int

const (
	// RateLimitAllow lets the request proceed (the caller pins SubjectKeys and
	// calls the next handler).
	RateLimitAllow RateLimitOutcome = iota
	// RateLimitTooLarge rejects an oversized declared payload with 413.
	RateLimitTooLarge
	// RateLimitTooMany rejects a rate-limited request with 429 + Retry-After.
	RateLimitTooMany
	// RateLimitCaptchaRequired demands a captcha solve (403, X-Captcha-Required).
	RateLimitCaptchaRequired
	// RateLimitCaptchaInvalid rejects a failed captcha solve (403).
	RateLimitCaptchaInvalid
)

// RateLimitDecision is the engine verdict. Headers holds every response header
// to set; the caller writes the status and body. On allow, SubjectKeys is
// pinned on the context so the abuse tracker reads the same subjects.
type RateLimitDecision struct {
	Outcome        RateLimitOutcome
	Bucket         string
	Headers        map[string]string
	SubjectKeys    []string
	CaptchaMessage string
	// CaptchaSolved: the request's captcha token was verified; a token
	// verifies once, so nothing later in the request asks for it again.
	CaptchaSolved bool
}

// RateLimitDeps is the engine's collaborator set. State and ChallengeStore
// are required; Verifier may be nil (no captcha).
type RateLimitDeps struct {
	Limits         billing.RateLimitsConfig
	Captcha        billing.CaptchaAccount
	State          *abusestate.Store
	ChallengeStore *captcha.ChallengeStore
	Verifier       *captcha.Verifier
}

// EvaluateRateLimit decides rate limit and captcha for a request. It reads the
// declared Content-Length and captcha token header, and never writes the
// response. Actual stream capping is enforced once by RequestLimitsHTTP.
func EvaluateRateLimit(logger *slog.Logger, _ http.ResponseWriter, r *http.Request, subjects []RateLimitSubject, deps RateLimitDeps) RateLimitDecision {
	limit, bucket := resolveRateLimitPolicy(deps.Limits, r)
	if limit == nil {
		return RateLimitDecision{Outcome: RateLimitAllow, Bucket: bucket}
	}

	// Payload-size throttling: reject an oversized declared Content-Length here
	// before counting against the rate-limit bucket; RequestLimitsHTTP enforces
	// the single MaxBytesReader wrap for streaming/chunked bodies.
	if maxBytes := bucketMaxBytes(r, bucket); maxBytes > 0 && r != nil && r.ContentLength > maxBytes {
		logger.Log(r.Context(), refusedNoted.level("too large", strings.Join(SubjectKeys(subjects), ","), bucket), "Request rejected: Content-Length exceeds route threshold", "bucket", bucket, "content_length", r.ContentLength, "max", maxBytes)
		return RateLimitDecision{
			Outcome: RateLimitTooLarge,
			Bucket:  bucket,
			Headers: map[string]string{"Retry-After": "60"},
		}
	}

	keys := SubjectKeys(subjects)
	clientIP := ""
	userID := ""
	for _, subject := range subjects {
		switch subject.Scope {
		case RateLimitScopeIP:
			clientIP = subject.Value
		case RateLimitScopeUser:
			userID = subject.Value
		}
	}

	// A captcha gates only the browser buckets (purchase, payment methods,
	// subscriptions). Merchant, console and server-to-server API traffic is
	// never challenged: an API key cannot solve a captcha.
	captchaEnforced := captcha.ShouldApply(deps.Captcha, bucket)
	solved := false
	if captchaEnforced && deps.ChallengeStore != nil {
		// A merchant's card-attack mode is checked behind the route's gate
		// (CardAttackCaptcha): here nothing is known of the merchant.
		challenged := false
		for _, subject := range subjects {
			if deps.ChallengeStore.IsChallenged(r.Context(), subject.Key) {
				challenged = true
			}
		}
		if challenged {
			verdict := evaluateCaptchaVerify(logger, r, deps, bucket, clientIP, keys)
			if verdict.Outcome != RateLimitAllow {
				verdict.Bucket = bucket
				return verdict
			}
			// Solved: fall through to normal counting (with the buckets just reset).
			solved = true
		}
	}

	results := make([]subjectRateLimitResult, 0, len(subjects))
	for _, subject := range subjects {
		result := allow(r.Context(), deps.State, subject.Key, bucket, effectiveLimit(limit))
		results = append(results, subjectRateLimitResult{subject: subject, result: result})
	}
	combined := combineRateLimitResults(results)

	headers := map[string]string{
		"X-RateLimit-Limit":     strconv.Itoa(effectiveLimit(limit)),
		"X-RateLimit-Remaining": strconv.Itoa(combined.result.remaining),
	}
	if combined.result.reset > 0 {
		headers["X-RateLimit-Reset"] = strconv.FormatInt(time.Now().Add(combined.result.reset).Unix(), 10)
	}
	decision := RateLimitDecision{Bucket: bucket, Headers: headers, SubjectKeys: keys, CaptchaSolved: solved}

	if !combined.result.allowed {
		if captchaEnforced && deps.ChallengeStore != nil {
			extremeThreshold := captcha.ExtremeThreshold(limit, deps.Captcha)
			markedChallenge := false
			for _, item := range results {
				if !item.result.allowed && item.result.count >= extremeThreshold {
					deps.ChallengeStore.MarkChallenged(r.Context(), item.subject.Key, config.CaptchaChallengeTTL)
					markedChallenge = true
				}
			}
			if markedChallenge {
				headers["X-Captcha-Required"] = "true"
				decision.Outcome = RateLimitCaptchaRequired
				return decision
			}
		}

		retryAfter := int(math.Ceil(combined.result.reset.Seconds()))
		if retryAfter <= 0 {
			retryAfter = 60
		}
		headers["Retry-After"] = strconv.Itoa(retryAfter)
		logger.Log(r.Context(), refusedNoted.level("limited", combined.subject.Key, bucket), "Rate limit exceeded", "limited_subject", combined.subject.Key, "client_ip", clientIP, "user_id", userID, "path", loggedPath(r), "method", r.Method, "bucket", bucket)
		decision.Outcome = RateLimitTooMany
		return decision
	}

	decision.Outcome = RateLimitAllow
	return decision
}

// refusedNoted is the subjects refused this minute: a subject's first refusal
// in a bucket a minute warns, the rest are debug. It is dropped each minute,
// so a flood of subjects holds at most a minute of them.
var refusedNoted minuteSet

type minuteSet struct {
	mu     sync.Mutex
	minute int64
	seen   map[string]struct{}
}

// level is warn for the first of why, subject and bucket this minute, else
// debug.
func (m *minuteSet) level(why, subject, bucket string) slog.Level {
	key := why + "\x00" + subject + "\x00" + bucket
	minute := time.Now().Unix() / 60
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil || m.minute != minute {
		m.minute, m.seen = minute, map[string]struct{}{}
	}
	if _, ok := m.seen[key]; ok {
		return slog.LevelDebug
	}
	m.seen[key] = struct{}{}
	return slog.LevelWarn
}

// evaluateCaptchaVerify verifies the captcha token and, on success, clears the
// challenge and resets the affected rate-limit buckets.
func evaluateCaptchaVerify(logger *slog.Logger, r *http.Request, deps RateLimitDeps, bucket, clientIP string, keys []string) RateLimitDecision {
	token := strings.TrimSpace(r.Header.Get(captcha.TokenHeader))
	if token == "" {
		return RateLimitDecision{Outcome: RateLimitCaptchaRequired, Headers: map[string]string{"X-Captcha-Required": "true"}}
	}
	// Verifier is non-nil whenever captcha enforcement is on;
	// TestEnabledCaptchaAlwaysHasVerifier asserts it.
	result, err := deps.Verifier.Verify(r.Context(), captcha.VerifyRequest{Token: token, RemoteIP: clientIP, Bucket: bucket})
	if err != nil {
		logger.WarnContext(r.Context(), "captcha verification failed", logx.Err(err), "bucket", bucket)
		return RateLimitDecision{Outcome: RateLimitCaptchaInvalid, Headers: map[string]string{"X-Captcha-Required": "true"}, CaptchaMessage: "captcha verification failed"}
	}
	if result == nil || !result.Success {
		return RateLimitDecision{Outcome: RateLimitCaptchaInvalid, Headers: map[string]string{"X-Captcha-Required": "true"}, CaptchaMessage: "captcha invalid"}
	}

	for _, subjectKey := range keys {
		deps.ChallengeStore.ClearChallenged(r.Context(), subjectKey)
	}
	if err := deps.State.ResetCounts(r.Context(), time.Minute, bucketKeys(keys, config.CaptchaChallengeBuckets())...); err != nil {
		logger.WarnContext(r.Context(), "failed to reset rate limits after captcha", logx.Err(err), "bucket", bucket)
	}
	return RateLimitDecision{Outcome: RateLimitAllow}
}

// RateLimitHTTP is the net/http rate-limit and captcha middleware; it lets the
// embedded surface enforce limits without a fronting gateway.
//
// It runs before any route authenticates its caller, so it limits each
// client IP; the admin operation limiter keys the admitted caller after the
// gate. resolver picks the client IP behind trusted proxies, so each real
// client is limited rather than the load balancer; nil or empty uses the
// socket peer. state is the process's abuse state; nil counts in memory of
// this middleware's own.
func RateLimitHTTP(logger *slog.Logger, limits billing.RateLimitsConfig, captchaCfg billing.CaptchaAccount, state *abusestate.Store, challengeStore *captcha.ChallengeStore, resolver *iputil.TrustedProxies) HTTPMiddleware {
	if unlimited(limits) {
		return func(next http.Handler) http.Handler { return next }
	}
	static := &billing.Config{RateLimits: limits, Captcha: captchaCfg}
	return RateLimitHTTPDynamic(logger, func() *billing.Config { return static }, state, challengeStore, resolver)
}

type cachedVerifier struct {
	cfg      billing.CaptchaAccount
	verifier *captcha.Verifier
}

// verifierCache caches captcha.Verifier per CaptchaAccount configuration value
// so dynamic config hot-reloads take effect immediately without per-request
// verifier allocations.
type verifierCache struct {
	client *http.Client
	cur    atomic.Pointer[cachedVerifier]
}

func newVerifierCache() *verifierCache {
	return &verifierCache{client: &http.Client{Timeout: 5 * time.Second}}
}

func (c *verifierCache) get(cfg billing.CaptchaAccount) *captcha.Verifier {
	if cur := c.cur.Load(); cur != nil && cur.cfg == cfg {
		return cur.verifier
	}
	v := captcha.NewVerifier(cfg, c.client)
	c.cur.Store(&cachedVerifier{cfg: cfg, verifier: v})
	return v
}

// RateLimitHTTPDynamic is RateLimitHTTP reading rate limits and captcha
// configuration live from cfgFn on every request so deployment configuration
// edits in Vault take effect without restart.
func RateLimitHTTPDynamic(logger *slog.Logger, cfgFn func() *billing.Config, state *abusestate.Store, challengeStore *captcha.ChallengeStore, resolver *iputil.TrustedProxies) HTTPMiddleware {
	if cfgFn == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	if state == nil {
		state = abusestate.New(logger, nil)
	}
	if challengeStore == nil {
		challengeStore = captcha.NewChallengeStore(logger, state)
	}
	addresses := &addressSubjects{state: state}
	verifiers := newVerifierCache()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cfg := cfgFn()
			if cfg == nil || unlimited(cfg.RateLimits) {
				next.ServeHTTP(w, r)
				return
			}
			deps := RateLimitDeps{
				Limits:         cfg.RateLimits,
				Captcha:        cfg.Captcha,
				State:          state,
				ChallengeStore: challengeStore,
				Verifier:       verifiers.get(cfg.Captcha),
			}
			subjects := rateLimitSubjectsHTTP(r, resolver, addresses)
			decision := EvaluateRateLimit(logger, w, r, subjects, deps)
			applyRateLimitDecisionHTTP(w, r, next, decision, cfg.Captcha)
		})
	}
}

// applyRateLimitDecisionHTTP writes the net/http response for a decision (or calls
// next on allow, pinning the subject keys for downstream abuse tracking).
func applyRateLimitDecisionHTTP(w http.ResponseWriter, r *http.Request, next http.Handler, decision RateLimitDecision, captchaCfg billing.CaptchaAccount) {
	for k, v := range decision.Headers {
		w.Header().Set(k, v)
	}
	// Error outcomes emit the canonical internal/api envelope.
	switch decision.Outcome {
	case RateLimitTooLarge:
		apiErr := api.Coded(billing.CodeRequestBodyTooLarge, "request payload too large")
		writeJSONResponse(w, apiErr.HTTPStatus, apiErr.ToResponse())
	case RateLimitCaptchaRequired:
		w.Header().Set("X-Captcha-Required", "true")
		apiErr := api.NewAPIError(http.StatusForbidden, billing.ErrorTypeInvalidRequest, billing.CodeCaptchaRequired, "Captcha verification required").
			WithMetadata(map[string]any{
				"provider": config.CaptchaProvider(captchaCfg),
				"site_key": strings.TrimSpace(captchaSiteKey(captchaCfg)),
				"bucket":   decision.Bucket,
			})
		writeJSONResponse(w, apiErr.HTTPStatus, apiErr.ToResponse())
	case RateLimitCaptchaInvalid:
		w.Header().Set("X-Captcha-Required", "true")
		msg := strings.TrimSpace(decision.CaptchaMessage)
		if msg == "" {
			msg = "Captcha verification failed"
		}
		apiErr := api.NewAPIError(http.StatusForbidden, billing.ErrorTypeInvalidRequest, billing.CodeCaptchaInvalid, msg)
		writeJSONResponse(w, apiErr.HTTPStatus, apiErr.ToResponse())
	case RateLimitTooMany:
		apiErr := api.Coded(billing.CodeRateLimitExceeded, "Rate limit exceeded")
		writeJSONResponse(w, apiErr.HTTPStatus, apiErr.ToResponse())
	default:
		if len(decision.SubjectKeys) > 0 {
			r = r.WithContext(WithSubjectKeys(r.Context(), decision.SubjectKeys))
		}
		if decision.CaptchaSolved {
			r = r.WithContext(context.WithValue(r.Context(), captchaSolvedKey{}, true))
		}
		next.ServeHTTP(w, r)
	}
}

type captchaSolvedKey struct{}

func writeJSONResponse(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func captchaSiteKey(cfg billing.CaptchaAccount) string { return cfg.SiteKey }

// rateLimitSubjectsHTTP derives the ip: subject from the resolver's client IP
// (nil resolver: the socket peer), keyed by addresses.
func rateLimitSubjectsHTTP(r *http.Request, resolver *iputil.TrustedProxies, addresses *addressSubjects) []RateLimitSubject {
	if r == nil {
		return nil
	}
	subjects := make([]RateLimitSubject, 0, 2)
	resolved := resolver.ClientIP(r)
	if clientIP := strings.TrimSpace(resolved); clientIP != "" {
		subjects = append(subjects, RateLimitSubject{Scope: RateLimitScopeIP, Value: clientIP, Key: addresses.key(r.Context(), clientIP)})
	}
	return subjects
}

// addressKeyTTL is the life of the fleet's address key, from its creation:
// then a new key replaces it and every ip: subject changes at once, so a
// captcha challenge or burst block on an address ends with it (the card
// testing ledger keys the address itself). A stored subject names no one
// once its key is gone.
const addressKeyTTL = 7 * 24 * time.Hour

// addressSubjects keys a client's ip: subject: HMAC-SHA256 of its
// iputil.Subscriber block under that key, kept in the abuse state, so
// neither the limiter's state nor an operation that stores the subjects
// (order_captcha_subjects) holds an address. Each process reads the key at
// most once a minute, apart from the request asking.
type addressSubjects struct {
	state *abusestate.Store
	mu    sync.Mutex
	mac   []byte
	read  time.Time
}

func (a *addressSubjects) key(ctx context.Context, ip string) string {
	a.mu.Lock()
	key, read := a.mac, a.read
	a.mu.Unlock()
	if now := time.Now(); key == nil || now.Sub(read) > time.Minute {
		fresh := make([]byte, 32)
		_, _ = rand.Read(fresh)
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		key = a.state.Keep(kctx, "ratelimit_address_key", fresh, addressKeyTTL)
		cancel()
		a.mu.Lock()
		a.mac, a.read = key, now
		a.mu.Unlock()
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(iputil.Subscriber(ip)))
	return RateLimitScopeIP + ":" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

// SubjectKeys returns the non-empty Key of each subject.
func SubjectKeys(subjects []RateLimitSubject) []string {
	keys := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		if subject.Key != "" {
			keys = append(keys, subject.Key)
		}
	}
	return keys
}

type subjectKeysCtxKey struct{}

// WithSubjectKeys pins the rate-limit subject keys for downstream handlers.
func WithSubjectKeys(ctx context.Context, keys []string) context.Context {
	return context.WithValue(ctx, subjectKeysCtxKey{}, keys)
}

// SubjectKeysFromContext returns the subject keys the rate-limit middleware
// computed for this request, or nil, so handlers mark the same captcha
// subjects it enforces.
func SubjectKeysFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	keys, _ := ctx.Value(subjectKeysCtxKey{}).([]string)
	return keys
}

func combineRateLimitResults(results []subjectRateLimitResult) subjectRateLimitResult {
	if len(results) == 0 {
		return subjectRateLimitResult{result: rateLimitResult{allowed: true}}
	}
	combined := results[0]
	combined.result.allowed = true
	blockedCount := -1
	for _, item := range results {
		if item.result.remaining < combined.result.remaining {
			combined.result.remaining = item.result.remaining
		}
		if item.result.reset > combined.result.reset {
			combined.result.reset = item.result.reset
		}
		if item.result.count > combined.result.count {
			combined.result.count = item.result.count
		}
		if !item.result.allowed {
			combined.result.allowed = false
			if item.result.count >= blockedCount {
				blockedCount = item.result.count
				combined.subject = item.subject
			}
		}
	}
	return combined
}

// allow counts one request in subjectKey's bucket this clock minute.
func allow(ctx context.Context, state *abusestate.Store, subjectKey, bucket string, threshold int) rateLimitResult {
	if threshold <= 0 {
		return rateLimitResult{allowed: true}
	}
	count, reset := state.Count(ctx, rateLimitKey(bucket, subjectKey), 1, time.Minute)
	return rateLimitResult{allowed: count <= int64(threshold), remaining: max(threshold-int(count), 0), reset: reset, count: int(count)}
}

func rateLimitKey(bucket, subjectKey string) string {
	return "rl:" + bucket + ":" + subjectKey
}

// bucketKeys are the subjects' rate-limit keys in buckets.
func bucketKeys(subjectKeys []string, buckets []string) []string {
	keys := make([]string, 0, len(buckets)*len(subjectKeys))
	for _, subjectKey := range subjectKeys {
		subjectKey = strings.TrimSpace(subjectKey)
		if subjectKey == "" {
			continue
		}
		for _, bucket := range buckets {
			bucket = strings.ToLower(strings.TrimSpace(bucket))
			if bucket == "" {
				continue
			}
			keys = append(keys, rateLimitKey(bucket, subjectKey))
		}
	}
	return keys
}

func bucketMaxBytes(r *http.Request, bucket string) int64 {
	if policy, ok := routePolicyFromContext(r); ok && policy.Path != "" {
		return policy.MaxBodyBytes
	}
	return BucketMaxContentLength[bucket]
}

// resolveRateLimitPolicy is the limit of req's bucket, nil when it is not
// limited.
func resolveRateLimitPolicy(cfg billing.RateLimitsConfig, req *http.Request) (*billing.RateLimit, string) {
	if req == nil {
		return nil, ""
	}
	var bucket string
	if policy, ok := routePolicyFromContext(req); ok && policy.Path != "" {
		bucket = policy.Bucket
	} else {
		bucket = ClassifyBucket(strings.ToLower(policyRequestPath(req)), req.Method)
	}
	return limitForBucket(cfg, bucket), bucket
}

func limitForBucket(cfg billing.RateLimitsConfig, bucket string) *billing.RateLimit {
	var limit *billing.RateLimit
	switch bucket {
	case "webhook":
		limit = cfg.Webhook
	case "subscriptions":
		limit = cfg.Subscribe
	case "purchase":
		limit = cfg.Purchase
	case "payment-methods":
		limit = cfg.Payment
	}
	// Generic per-address ceilings belong to the proxy in front of OpenRails.
	if limit == nil || limit.RequestsPerMinute <= 0 {
		return nil
	}
	return limit
}

// unlimited reports limits that limit no bucket: a host fronting billing
// with its own limiter.
func unlimited(limits billing.RateLimitsConfig) bool {
	for _, limit := range config.RateLimitBuckets(&limits) {
		if *limit != nil && (*limit).RequestsPerMinute > 0 {
			return false
		}
	}
	return true
}

// ClassifyBucket maps a route catalog path and method to a rate-limit
// bucket; "" for a route OpenRails does not limit.
func ClassifyBucket(path, method string) string {
	method = strings.ToUpper(method)
	switch {
	case strings.HasPrefix(path, "/v1/webhooks"):
		return "webhook"
	case strings.HasPrefix(path, "/v1/me/payment-methods"):
		return "payment-methods"
	case strings.HasPrefix(path, "/v1/me/subscriptions") && (method == http.MethodPost || method == http.MethodPut || method == http.MethodDelete):
		return "subscriptions"
	case method == http.MethodPost && isPurchasePath(path):
		return "purchase"
	default:
		return ""
	}
}

// isPurchasePath recognizes the customer and wallet operations that can pay.
func isPurchasePath(path string) bool {
	switch path {
	case "/v1/me/checkout-sessions":
		return true
	}
	if strings.HasPrefix(path, "/v1/me/invoices/") || strings.HasPrefix(path, "/v1/me/checkout-sessions/") {
		return strings.HasSuffix(path, "/pay") || strings.HasSuffix(path, "/confirm")
	}
	return (strings.HasPrefix(path, "/v1/invoices/") || strings.HasPrefix(path, "/v1/checkout-sessions/")) && strings.HasSuffix(path, "/solana-pay")
}

// CardAttackCaptcha is the captcha a merchant under a card-testing attack
// puts in front of its card routes: every request to them solves one, and one
// solve never lifts the attack. It runs behind the route's gate, which bound
// the merchant; ahead of the gate nothing is known of it, and limits key on
// the address. A captcha the address limiter verified on this request is not
// asked for again. Reads live deployment configuration on every request so
// enabling or changing captcha in Vault takes effect immediately.
func CardAttackCaptcha(rt *app.Runtime, bucket string) router.Middleware {
	if rt == nil || rt.CaptchaStore == nil || rt.AbuseState == nil {
		return nil
	}
	verifiers := newVerifierCache()
	return func(next router.Handler) router.Handler {
		return func(r *request.Request) {
			cfg := rt.EffectiveConfig()
			if cfg == nil || unlimited(cfg.RateLimits) || !config.CaptchaEnabled(cfg.Captcha) {
				next(r)
				return
			}
			b := bucket
			if b == "" {
				_, b = resolveRateLimitPolicy(cfg.RateLimits, r.Request)
			}
			limit := limitForBucket(cfg.RateLimits, b)
			ctx := r.Request.Context()
			mid, bound := merchant.FromContext(ctx)
			solved, _ := ctx.Value(captchaSolvedKey{}).(bool)
			if !bound || limit == nil || solved || !captcha.ShouldApply(cfg.Captcha, b) ||
				!rt.CaptchaStore.IsChallenged(ctx, captcha.CardAttackModeSubject(mid.UUID())) {
				next(r)
				return
			}
			deps := RateLimitDeps{
				Limits:         cfg.RateLimits,
				Captcha:        cfg.Captcha,
				State:          rt.AbuseState,
				ChallengeStore: rt.CaptchaStore,
				Verifier:       verifiers.get(cfg.Captcha),
			}
			verdict := evaluateCaptchaVerify(r.Log, r.Request, deps, b, r.ClientIP(), SubjectKeysFromContext(ctx))
			if verdict.Outcome == RateLimitAllow {
				next(r)
				return
			}
			verdict.Bucket = b
			r.Through(func(http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					applyRateLimitDecisionHTTP(w, req, nil, verdict, deps.Captcha)
				})
			}, func(*request.Request) {})
		}
	}
}

func effectiveLimit(limit *billing.RateLimit) int {
	if limit == nil {
		return 0
	}
	return limit.RequestsPerMinute
}

// Limits per pay URL per minute: its secret is the credential, so
// it is limited whatever address presents it. Polling reads every three
// seconds; a pay is a buyer's click.
const (
	PayURLReadsPerMinute = 120
	PayURLPaysPerMinute  = 10
)

// PayURLRateLimit limits the requests under one pay URL, keyed by the
// document it pays (key; "" passes), whatever address presents it.
func PayURLRateLimit(rt *app.Runtime, bucket string, perMinute int, key func(*request.Request) string) router.Middleware {
	if rt == nil || rt.AbuseState == nil {
		return func(next router.Handler) router.Handler { return next }
	}
	return func(next router.Handler) router.Handler {
		return func(r *request.Request) {
			document := key(r)
			cfg := rt.EffectiveConfig()
			if cfg == nil || unlimited(cfg.RateLimits) || document == "" || limitSubject(r, rt, "cks:"+document, bucket, perMinute) {
				next(r)
			}
		}
	}
}

// limitSubject counts one request of subject in bucket; false answered 429.
func limitSubject(r *request.Request, rt *app.Runtime, subject, bucket string, perMinute int) bool {
	result := allow(r.Request.Context(), rt.AbuseState, subject, bucket, perMinute)
	if result.allowed {
		return true
	}
	retryAfter := int(math.Ceil(result.reset.Seconds()))
	if retryAfter <= 0 {
		retryAfter = 60
	}
	r.SetHeader("Retry-After", strconv.Itoa(retryAfter))
	r.AbortCode(billing.CodeRateLimitExceeded, "Rate limit exceeded")
	return false
}
