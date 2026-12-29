package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/billingauth"

	"github.com/open-rails/openrails/billing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/cadence"
)

// AdminOperation identifies one abuse-prone merchant-console action; each has
// its own counters. Destructive effects are admitted by internal/destructive.
type AdminOperation string

const (
	AdminOperationExtend           AdminOperation = "extend"
	AdminOperationOffChannel       AdminOperation = "off_channel"
	AdminOperationGrant            AdminOperation = "grant"
	AdminOperationRenewal          AdminOperation = "access_renewal"
	AdminOperationDeploymentConfig AdminOperation = "deployment_config"
)

const adminLockoutDuration = time.Hour

type adminRateLimitWindow struct {
	name     string
	duration time.Duration
	limit    int64
}

var adminRateLimitPolicies = map[AdminOperation][]adminRateLimitWindow{
	AdminOperationExtend: {
		{name: "minute", duration: time.Minute, limit: 3},
	},
	AdminOperationOffChannel: {
		{name: "minute", duration: time.Minute, limit: 10},
	},
	// Grants are counted by item: one full batch a minute.
	AdminOperationGrant: {
		{name: "minute", duration: time.Minute, limit: billing.MaxBatchItems},
	},
	// A renewal wave goes out in full batches, each previewed first.
	AdminOperationRenewal: {
		{name: "minute", duration: time.Minute, limit: 10 * billing.MaxBatchItems},
	},
	AdminOperationDeploymentConfig: {
		{name: "minute", duration: time.Minute, limit: 10},
	},
}

// AdminRateLimitEvent is the structured audit/alert record emitted for every
// protected request and explicit unlock. Threshold and lockout kinds are logged
// at warning/error severity so production log alerting can page on them.
type AdminRateLimitEvent struct {
	Kind       string
	UserID     string
	ActorID    string
	MerchantID string
	Operation  AdminOperation
	Counts     map[string]int64
	RetryAfter time.Duration
	RequestID  string
}

type adminRateLimitDecision struct {
	allowed    bool
	wasLocked  bool
	retryAfter time.Duration
	counts     map[string]int64
	thresholds []string
}

// AdminOperationLimiter enforces operation-specific, per-human-admin limits,
// counted in the process's abuse state.
type AdminOperationLimiter struct {
	state *abusestate.Store
	Log   *slog.Logger
}

// NewAdminOperationLimiter builds the shared limiter used by both merchant
// action middleware and the root-only unlock endpoint.
func NewAdminOperationLimiter(logger *slog.Logger, state *abusestate.Store) *AdminOperationLimiter {
	return &AdminOperationLimiter{state: state, Log: logger}
}

// AdminRateLimitMW applies one operation policy after the route gate has
// admitted its staff member, keyed on the invoker: who actually acts,
// whatever credential they signed in with. A route the gate admitted nobody
// to is refused.
func (l *AdminOperationLimiter) AdminRateLimitMW(operation AdminOperation) router.Middleware {
	return func(next router.Handler) router.Handler {
		return func(r *request.Request) {
			err := l.Admit(r, operation)
			var limited *AdminRateLimitError
			switch {
			case errors.As(err, &limited):
				r.APIError(limited.APIError())
			case err != nil:
				r.AbortCode(billing.CodeAuthenticationRequired, "")
			default:
				next(r)
			}
		}
	}
}

// AdminRateLimitError refuses an administrator past an operation's limit,
// locked out for RetryAfter.
type AdminRateLimitError struct{ RetryAfter time.Duration }

func (e *AdminRateLimitError) Error() string {
	return "administrative operation rate limit exceeded"
}

// RetryAfterSeconds is RetryAfter in whole seconds, at least one.
func (e *AdminRateLimitError) RetryAfterSeconds() int64 {
	return max(int64(math.Ceil(e.RetryAfter.Seconds())), 1)
}

// APIError is the refusal's answer.
func (e *AdminRateLimitError) APIError() *api.APIError {
	return &api.APIError{HTTPStatus: http.StatusTooManyRequests, Type: billing.ErrorTypeRateLimit, Code: billing.CodeRateLimitExceeded, Message: e.Error(), RetryAfter: time.Duration(e.RetryAfterSeconds()) * time.Second}
}

// Admit meters operation for the staff member the gate admitted to r: nil
// within its limits, an *AdminRateLimitError past them. An application
// acting itself keeps its own admission controls; a user, or anyone acting
// on a subject's behalf, is metered as its invoker. A request the gate
// admitted nobody to is an error.
func (l *AdminOperationLimiter) Admit(r *request.Request, operation AdminOperation) error {
	return l.AdmitWeighted(r, operation, requestItems(r))
}

// AdmitWeighted is Admit for weight operations at once: a handler running
// another route's effect on several objects spends one per object.
func (l *AdminOperationLimiter) AdmitWeighted(r *request.Request, operation AdminOperation, weight int64) error {
	if l == nil {
		return nil
	}
	if staff, ok := r.Staff(); ok {
		return l.AdmitStaff(r.Request.Context(), staff, operation, weight, r.RequestID())
	}
	if root, ok := billingauth.RootFromContext(r.Request.Context()); ok {
		return l.admitIdentity(r.Request.Context(), root.Identity, operation, weight, r.RequestID())
	}
	return errors.New("no staff or root operator was admitted")
}

// AdmitStaff is AdmitWeighted for staff the gate admitted outside a
// request: the in-process host.
func (l *AdminOperationLimiter) AdmitStaff(ctx context.Context, staff billingauth.Staff, operation AdminOperation, weight int64, requestID string) error {
	return l.admitIdentity(ctx, staff.Identity, operation, weight, requestID)
}

func (l *AdminOperationLimiter) admitIdentity(ctx context.Context, ident billingauth.Identity, operation AdminOperation, weight int64, requestID string) error {
	if l == nil || l.state == nil || ident.SubjectKind == billingauth.SubjectApplication && billingauth.SelfActing(ident) {
		return nil
	}
	userID := adminActorKey(ident.Invoker.Issuer, ident.Invoker.ID)
	decision := l.evaluate(ctx, userID, operation, weight)
	event := AdminRateLimitEvent{
		UserID:     userID,
		Operation:  operation,
		Counts:     decision.counts,
		RetryAfter: decision.retryAfter,
		RequestID:  requestID,
	}
	if mid, found := merchant.FromContext(ctx); found {
		event.MerchantID = mid.String()
	}
	if !decision.allowed {
		event.Kind = "lockout"
		if decision.wasLocked {
			event.Kind = "blocked"
		}
		l.emit(ctx, event)
		return &AdminRateLimitError{RetryAfter: decision.retryAfter}
	}
	event.Kind = "allowed"
	l.emit(ctx, event)
	for _, window := range decision.thresholds {
		thresholdEvent := event
		thresholdEvent.Kind = "threshold"
		thresholdEvent.Counts = map[string]int64{window: decision.counts[window]}
		l.emit(ctx, thresholdEvent)
	}
	return nil
}

// Unlock clears the active lockout and current counters of admin,
// "<issuer>|<subject>" as its lockout was logged. The actor is recorded
// separately because root operators may unlock another admin.
func (l *AdminOperationLimiter) Unlock(ctx context.Context, admin, actorID string) error {
	if l == nil {
		return nil
	}
	userID, err := parseAdminActor(admin)
	if err != nil {
		return fmt.Errorf("admin rate limit unlock: %w", err)
	}
	// Memory is cleared regardless; an error is a Redis that was not.
	err = l.state.Release(ctx, adminRateLimitLockKey(userID))
	for operation, windows := range adminRateLimitPolicies {
		for _, window := range windows {
			if e := l.state.ResetCounts(ctx, window.duration, adminRateLimitCounterKey(userID, operation, window)); err == nil {
				err = e
			}
		}
	}
	if err != nil {
		return fmt.Errorf("admin rate limit unlock: %w", err)
	}
	l.emit(ctx, AdminRateLimitEvent{Kind: "unlocked", UserID: userID, ActorID: actorID})
	return nil
}

// requestItems is how many operations a request carries: the length of its
// JSON body's "items" batch, else one. Limits count operations, so a batch
// never buys more than the same calls one at a time. A batch past
// billing.MaxBatchItems counts as the most it may carry: it is refused
// unrun.
func requestItems(r *request.Request) int64 {
	var batch struct {
		Items []json.RawMessage `json:"items"`
	}
	if r.PeekJSON(&batch) != nil || len(batch.Items) == 0 {
		return 1
	}
	return int64(min(len(batch.Items), billing.MaxBatchItems))
}

func (l *AdminOperationLimiter) evaluate(ctx context.Context, userID string, operation AdminOperation, weight int64) adminRateLimitDecision {
	windows := adminRateLimitPolicies[operation]
	if len(windows) == 0 {
		return adminRateLimitDecision{allowed: true}
	}
	lock := adminRateLimitLockKey(userID)
	if left := l.state.Held(ctx, lock); left > 0 {
		return adminRateLimitDecision{wasLocked: true, retryAfter: left}
	}
	decision := adminRateLimitDecision{allowed: true, counts: make(map[string]int64, len(windows))}
	breached := false
	for _, window := range windows {
		count, _ := l.state.Count(ctx, adminRateLimitCounterKey(userID, operation, window), weight, window.duration)
		decision.counts[window.name] = count
		if crossed(count, weight, adminRateLimitAlertThreshold(window.limit)) {
			decision.thresholds = append(decision.thresholds, window.name)
		}
		breached = breached || count > window.limit
	}
	if breached {
		l.state.Hold(ctx, lock, adminLockoutDuration)
		decision.allowed, decision.retryAfter = false, adminLockoutDuration
	}
	return decision
}

// emit logs an audit or alert record of the limiter.
func (l *AdminOperationLimiter) emit(ctx context.Context, event AdminRateLimitEvent) {
	if l == nil {
		return
	}
	entry := l.Log.With("audit_event", "admin_rate_limit."+event.Kind, "admin_user_id", event.UserID, "actor_user_id", event.ActorID, "merchant_id", event.MerchantID, "operation", event.Operation, "counts", event.Counts, "retry_after", cadence.FormatDuration(time.Duration(math.Ceil(event.RetryAfter.Seconds()))*time.Second), "request_id", event.RequestID)
	switch event.Kind {
	case "lockout":
		entry.ErrorContext(ctx, "admin operation lockout activated")
	case "blocked":
		// Once a lockout: the lockout is known by when it ends.
		level := slog.LevelDebug
		if blockedNoted.Changed(event.UserID, time.Now().Add(event.RetryAfter).Truncate(time.Minute).String()) {
			level = slog.LevelWarn
		}
		entry.Log(ctx, level, "admin operation rate limit alert")
	case "threshold":
		entry.WarnContext(ctx, "admin operation rate limit alert")
	case "allowed":
		entry.DebugContext(ctx, "admin operation rate limit audit")
	default:
		entry.InfoContext(ctx, "admin operation rate limit audit")
	}
}

// blockedNoted is the lockout each admin's blocked operations last warned of.
var blockedNoted logx.States

// crossed reports whether adding weight brought count to threshold.
func crossed(count, weight, threshold int64) bool {
	return count >= threshold && count-weight < threshold
}

func adminRateLimitAlertThreshold(limit int64) int64 {
	return int64(math.Ceil(float64(limit) * 0.8))
}

func adminRateLimitCounterKey(userID string, operation AdminOperation, window adminRateLimitWindow) string {
	return fmt.Sprintf("admin-rl:{%s}:%s:%s", userID, operation, window.name)
}

func adminRateLimitLockKey(userID string) string {
	return fmt.Sprintf("admin-rl:{%s}:lock", userID)
}

// adminActorKey is an invoker's limiter key, issuer|subject with a % or |
// inside either escaped (%25, %7C): an issuer vouches only for its own
// subjects, so two issuers' ids never share a lockout, whatever either holds.
func adminActorKey(issuer, subject string) string {
	subject = strings.TrimSpace(subject)
	if id, err := uuid.Parse(subject); err == nil {
		subject = id.String()
	}
	return actorEscaper.Replace(strings.TrimSpace(issuer)) + "|" + actorEscaper.Replace(subject)
}

var actorEscaper = strings.NewReplacer("%", "%25", "|", "%7C")

// parseAdminActor is the limiter key of "<issuer>|<subject>" as the lockout
// was logged: one | between its escaped parts.
func parseAdminActor(admin string) (string, error) {
	refused := fmt.Errorf("%q is not <issuer>|<subject> as the lockout was logged, a | or %% inside either written %%7C or %%25", admin)
	issuer, subject, ok := strings.Cut(admin, "|")
	if !ok || strings.Contains(subject, "|") {
		return "", refused
	}
	issuer, ierr := url.PathUnescape(issuer)
	subject, serr := url.PathUnescape(subject)
	if ierr != nil || serr != nil || strings.TrimSpace(issuer) == "" || strings.TrimSpace(subject) == "" {
		return "", refused
	}
	return adminActorKey(issuer, subject), nil
}
