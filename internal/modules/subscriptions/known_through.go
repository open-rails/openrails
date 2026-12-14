package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Nothing ends, cancels, revokes or queues a provider stop for a
// provider-billed subscription unless its PSP's record is known through the
// decision: stale data is outdated, not evidence. Such an end waits for a
// read of the provider and is decided on what the read finds. A person's
// cancel, a chargeback and an engine subscription's own attempts need none.

// ErrRecordStale refuses an end decided past what OpenRails knows of the
// subscription's PSP.
var ErrRecordStale = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the PSP's record is not known through this decision; its provider is read first")

// StaleRemedy is what lets an end the record held apply.
const StaleRemedy = "OpenRails reads the provider first and decides on what the read finds; connect the PSP if it cannot be read."

type providerReadKey struct{}

type providerRead struct {
	psp uuid.UUID
	at  time.Time
}

// WithProviderRead marks the decisions under ctx as resting on evidence of
// psp's provider through at: a read made for them, a provider's notice, or a
// person's decision.
func WithProviderRead(ctx context.Context, psp uuid.UUID, at time.Time) context.Context {
	if r, ok := ctx.Value(providerReadKey{}).(providerRead); ok && r.psp == psp && r.at.After(at) {
		return ctx
	}
	return context.WithValue(ctx, providerReadKey{}, providerRead{psp: psp, at: at.UTC()})
}

// providerEnd reports sub's lifecycle decision as the end its provider
// decided, on a read or notice of it under ctx: the provider's cancel, not
// OpenRails' dunning.
func providerEnd(ctx context.Context, sub *models.Subscription) bool {
	if r, ok := ctx.Value(providerReadKey{}).(providerRead); !ok || r.psp != sub.PspID {
		return false
	}
	switch sub.LifecycleDecision() {
	case "provider_canceled", "cancel":
		return true
	}
	return false
}

// RecordHoldsEnds reports a subscription whose ends wait for its PSP's record:
// a provider-billed one. An engine subscription decides on OpenRails' own
// attempts.
func RecordHoldsEnds(sub *models.Subscription) bool {
	return sub != nil && sub.CollectionPolicy != models.CollectionPolicyEngine && sub.Rail != models.RailSolana && sub.PspID != uuid.Nil
}

// inferredEnd reports an end OpenRails decided on its record: not a person's
// cancel or a chargeback.
func inferredEnd(sub *models.Subscription) bool {
	if sub.EndReason == nil {
		return true
	}
	switch *sub.EndReason {
	case models.EndReasonUser, models.EndReasonMerchant, models.EndReasonChargeback, models.EndReasonRefund, models.EndReasonUpgrade:
		return false
	}
	return true
}

// StaleRecord is the hold on ending sub at at, none when its record is known
// through at: its PSP is current, its latest evidence reaches at, or ctx
// carries a provider read of its PSP through at.
func StaleRecord(ctx context.Context, q *gen.Queries, sub *models.Subscription, at time.Time) (TerminalHold, error) {
	if !RecordHoldsEnds(sub) {
		return TerminalHold{}, nil
	}
	if r, ok := ctx.Value(providerReadKey{}).(providerRead); ok && r.psp == sub.PspID && !r.at.Before(at.UTC()) {
		return TerminalHold{}, nil
	}
	known, err := q.GetPSPKnownThrough(ctx, gen.GetPSPKnownThroughParams{MerchantID: sub.MerchantID, PspID: sub.PspID})
	if errors.Is(err, pgx.ErrNoRows) {
		return TerminalHold{}, nil
	}
	if err != nil {
		return TerminalHold{}, fmt.Errorf("known-through of PSP %s: %w", sub.PspID, err)
	}
	if known.Current || known.HasEvidence && !known.EvidenceAt.Before(at.UTC()) {
		return TerminalHold{}, nil
	}
	reason := "its PSP has not been read"
	if known.HasEvidence {
		reason = "its PSP's record is known only through " + known.EvidenceAt.UTC().Format(time.RFC3339)
	}
	return TerminalHold{Reason: reason, Remedy: StaleRemedy, Stale: true}, nil
}

// checkRecordKnown refuses an inferred end of sub at at on a stale record.
func checkRecordKnown(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) error {
	if !inferredEnd(sub) {
		return nil
	}
	hold, err := StaleRecord(ctx, d.Gen(ctx), sub, at)
	if err != nil {
		return err
	}
	if hold.Reason != "" {
		return fmt.Errorf("%w: subscription %s: %s", ErrRecordStale, sub.ID, hold.Reason)
	}
	return nil
}

// CheckEnding refuses ending sub at at on a record of its PSP that stops short
// of at (ErrRecordStale). Local endings do not wait on writes=readonly; any
// external provider stop is queued separately in billing.actions and gated there.
func (s *SubscriptionLifecycleService) CheckEnding(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) error {
	return checkRecordKnown(ctx, d, sub, at)
}
