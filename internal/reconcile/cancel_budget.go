package reconcile

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Pass-level brakes on convergence-driven cancellation. Each bounds the local
// cancel + entitlement revoke, not just the provider intent: an
// `absent_from_exhaustive_roster` cancel carries RemoteGone and creates no
// provider intent, so the destructive-action breaker never sees it, yet it
// still revokes the customer's access.

const (
	// DefaultMaxCancelsPerPass is the absolute per-merchant, per-pass ceiling
	// on cancellations. Converging a real
	// book never needs more than a handful per pass; a number in the hundreds
	// is a broken roster, not a churn event.
	DefaultMaxCancelsPerPass = 25
	// DefaultMaxCancelFraction is the share of a merchant's live book one pass
	// may cancel.
	DefaultMaxCancelFraction = 0.05
	// DefaultMinCancelAllowance keeps the percentage cap from livelocking
	// small books: 5% of nine rounds to zero, which would hold genuinely
	// provider-canceled subscriptions (and their entitlements) forever. A
	// handful still makes mass cancellation impossible.
	DefaultMinCancelAllowance = 3
	// DefaultTinyBook is the largest live book a pass may cancel entirely. A
	// merchant with a handful of subscribers whose schedules the provider
	// ended must converge; above it, no pass cancels the whole book.
	DefaultTinyBook = 5
	// DefaultBreakerRatio: a roster reporting less than this share of the local
	// live book is more likely truncated/broken than true.
	DefaultBreakerRatio = 0.10
	// DefaultBreakerMinLocal is 1, NOT 10: a merchant with nine subscribers can
	// lose all nine, so small books need MORE protection, not an exemption.
	DefaultBreakerMinLocal = 1
)

// CancelBudget bounds how many local subscription cancellations one
// convergence pass may apply for one merchant, and (AdmitCancels) all of them
// in an hour. It is all-or-nothing by design:
// when a pass plans more cancellations than the budget allows, NONE of them are
// applied. A pass that wants to cancel 850 customers is not a pass that should
// cancel the first 25 of them.
type CancelBudget struct {
	// Max is the absolute ceiling (<=0 → DefaultMaxCancelsPerPass).
	Max int
	// Fraction is the share of the live book (<=0 → DefaultMaxCancelFraction).
	Fraction float64
	// MinAllowance is the small-book floor (<=0 → DefaultMinCancelAllowance).
	MinAllowance int
}

// Limit is how many cancellations this pass may apply against a book of
// localLive live subscriptions:
//
//	min(Max, max(MinAllowance, floor(localLive * Fraction)))
//
// raised to the whole book when it holds at most DefaultTinyBook live
// subscriptions. The percentage is the real guard on a big book (5% of 1 000
// = 50, capped to 25); MinAllowance keeps a small book from livelocking on a
// cap that rounds to zero. A nine-subscriber merchant losing all nine still
// trips it; a four-subscriber merchant whose four schedules ended converges.
func (b CancelBudget) Limit(localLive int) int {
	maxAbs := b.Max
	if maxAbs <= 0 {
		maxAbs = DefaultMaxCancelsPerPass
	}
	frac := b.Fraction
	if frac <= 0 {
		frac = DefaultMaxCancelFraction
	}
	minAllow := b.MinAllowance
	if minAllow <= 0 {
		minAllow = DefaultMinCancelAllowance
	}
	limit := int(math.Floor(float64(localLive) * frac))
	if limit < minAllow {
		limit = minAllow
	}
	if limit > maxAbs {
		limit = maxAbs
	}
	if localLive <= DefaultTinyBook && localLive > limit {
		limit = localLive
	}
	return limit
}

// Exceeded reports whether a pass planning `planned` cancellations against a
// book of `localLive` live subscriptions blows the budget, with the operator-
// facing explanation.
func (b CancelBudget) Exceeded(planned, localLive int) (bool, string) {
	limit := b.Limit(localLive)
	if planned <= limit {
		return false, ""
	}
	return true, fmt.Sprintf(
		"cancellation cap: this pass planned %d cancellations against %d locally-live subscriptions, over the %d-row limit (at most %d rows or %.0f%% of the book, whichever is smaller). NONE were applied and the merchant's pass halted — converging %d cancellations at once is a broken roster, not %d customers all leaving. Review the findings, then re-run once the provider data is trusted",
		planned, localLive, limit, b.maxAbs(), b.fraction()*100, planned, planned)
}

// CancelWindow is the hour a merchant's convergence cancellations are counted
// in, whichever pass, read batch or replica applies them, on the database's
// clock.
const CancelWindow = time.Hour

// AdmitCancels admits planned cancellations against the merchant's hour, under
// its row lock: they and what its passes admitted this hour must stay within
// the cap of its book as the hour began (its live book now plus those
// admitted). Admitted, they count; refused, none applies and reason says why.
func AdmitCancels(ctx context.Context, database *db.DB, merchantID uuid.UUID, planned int) (admitted bool, reason string, err error) {
	if planned <= 0 {
		return true, "", nil
	}
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		window := CancelWindow.Seconds()
		before, err := q.LockCancelWindow(ctx, gen.LockCancelWindowParams{MerchantID: merchantID, WindowSeconds: window})
		if err != nil {
			return fmt.Errorf("lock the merchant's cancellation hour: %w", err)
		}
		live, err := q.CountMerchantLiveLinkedSubscriptions(ctx, merchantID)
		if err != nil {
			return fmt.Errorf("count the merchant's live book: %w", err)
		}
		book := int(live) + int(before)
		limit := (CancelBudget{}).Limit(book)
		if int(before)+planned > limit {
			reason = fmt.Sprintf("cancellation cap: this merchant's convergence applied %d cancellations in the last hour, and %d more would pass the %d-row limit of its %d-subscription book. NONE of these were applied: cancellations converging this fast are a broken roster, not customers leaving. Review the findings; they are read again once the hour has passed",
				before, planned, limit, book)
			return nil
		}
		if _, err := q.AdmitCancelWindow(ctx, gen.AdmitCancelWindowParams{MerchantID: merchantID, WindowSeconds: window, Admitted: int64(before) + int64(planned)}); err != nil {
			return fmt.Errorf("count the merchant's admitted cancellations: %w", err)
		}
		admitted = true
		return nil
	})
	return admitted, reason, err
}

func (b CancelBudget) maxAbs() int {
	if b.Max <= 0 {
		return DefaultMaxCancelsPerPass
	}
	return b.Max
}

func (b CancelBudget) fraction() float64 {
	if b.Fraction <= 0 {
		return DefaultMaxCancelFraction
	}
	return b.Fraction
}

// RosterBreaker is the ratio guard on absence-as-truth: when a provider's
// exhaustive roster reports implausibly few live subscriptions against local
// state, refuse to treat absence as cancellation at all.
type RosterBreaker struct {
	// MinLocal is the smallest local live book the breaker applies to
	// (<=0 → DefaultBreakerMinLocal = 1: no small-merchant blind spot).
	MinLocal int
	// Ratio (<=0 → DefaultBreakerRatio).
	Ratio float64
}

func (r RosterBreaker) minLocal() int {
	if r.MinLocal > 0 {
		return r.MinLocal
	}
	return DefaultBreakerMinLocal
}

func (r RosterBreaker) ratio() float64 {
	if r.Ratio > 0 {
		return r.Ratio
	}
	return DefaultBreakerRatio
}

// Implausible reports whether the roster is too small to be believed, with the
// operator-facing explanation.
func (r RosterBreaker) Implausible(provider Provider, remoteLive, localLive int) (bool, string) {
	if localLive < r.minLocal() {
		return false, ""
	}
	if float64(remoteLive) >= float64(localLive)*r.ratio() {
		return false, ""
	}
	return true, fmt.Sprintf(
		"circuit breaker: %s reports only %d live subscriptions against %d locally-live linked subscriptions (< %.0f%%); refusing to treat absence as cancellation — the report is more likely truncated/broken than %d users all canceled. No findings were generated; investigate the provider report before re-running",
		provider, remoteLive, localLive, r.ratio()*100, localLive)
}

// ratioOf is the breaker's own quantity — remote live over local live — as a
// number an alert rule can threshold. Zero local live has no ratio; report 1
// (perfectly plausible) rather than a division by zero.
func ratioOf(remoteLive, localLive int) float64 {
	if localLive <= 0 {
		return 1
	}
	return float64(remoteLive) / float64(localLive)
}

// countPlannedCancellations counts the decider transitions in a diff that would
// terminally cancel a local subscription (and revoke its entitlements).
func countPlannedCancellations(findings []Finding) int {
	n := 0
	for i := range findings {
		a := findings[i].Apply
		if a != nil && a.Decide != nil && a.Decide.Decision.Kind == TransitionCancel {
			n++
		}
	}
	return n
}

// cancellationCapFinding is the operator-facing record of a halted pass. One
// stable subject per provider, so re-runs update rather than pile up.
func cancellationCapFinding(provider Provider, planned, endable, remoteLive int, reason string) Finding {
	return Finding{
		Provider:      provider,
		Type:          FindingCancellationCapped,
		SubjectKey:    "cancellation_cap",
		Severity:      SeverityCritical,
		Status:        FindingStatusRequiresReview,
		RequiresAdmin: true,
		LocalEvidence: map[string]any{
			"planned_cancellations": planned,
			"local_endable":         endable,
		},
		RemoteEvidence: map[string]any{
			"remote_live": remoteLive,
		},
		RecommendedAction: reason,
	}
}
