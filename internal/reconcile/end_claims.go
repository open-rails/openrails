package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// An import queues no provider write. What its source says of a
// subscription's end, while the provider's schedule may still bill, is an end
// claim; once the PSP can be read, a read of the schedule settles it: approved
// charges after the claimed end make the subscription live again, a schedule
// with none a dunning window past it becomes a proposal to delete it a person
// approves, and a schedule the provider no longer holds needs nothing.

// End claim kinds: what the source said, a declared end's reason or its
// declines spending dunning.
const (
	EndClaimUserCanceled     = string(billing.EndUserCanceled)
	EndClaimChargeback       = string(billing.EndChargeback)
	EndClaimPaymentFailed    = string(billing.EndPaymentFailed)
	EndClaimUnknown          = string(billing.EndUnknown)
	EndClaimDunningExhausted = "dunning_exhausted"
)

// FindingEndContradicted is a subscription a source said ended that its
// provider charged since.
const FindingEndContradicted = "life.import.end_contradicted"

// EndClaims stands in for an import's provider-cancel scheduler: an end the
// import's lifecycle would stop at the provider is recorded as the source's
// claim, and nothing is sent.
type EndClaims struct {
	db   *db.DB
	asOf time.Time
}

// NewEndClaims records claims on d as of the book's asOf.
func NewEndClaims(d *db.DB, asOf time.Time) *EndClaims {
	return &EndClaims{db: d, asOf: asOf.UTC()}
}

func (c *EndClaims) WithTx(tx pgx.Tx) subscriptions.ProviderCancelScheduler {
	return &EndClaims{db: c.db.NewWithPgxTx(tx), asOf: c.asOf}
}

// ScheduleProviderCancel records the claim of sub's end; its slot stays held
// while the provider may still bill.
func (c *EndClaims) ScheduleProviderCancel(ctx context.Context, sub *models.Subscription, now time.Time) error {
	if sub == nil || strings.TrimSpace(sub.RailSubscriptionID) == "" || !rails.RemoteDeleteOnTerminalCancel(sub.Rail) {
		return nil
	}
	at := now
	if sub.DeletionScheduledAt != nil {
		at = *sub.DeletionScheduledAt
	}
	sub.DeletionScheduledAt = &at
	if err := c.db.Gen(ctx).MarkProviderStopPending(ctx, gen.MarkProviderStopPendingParams{ID: sub.ID, MerchantID: sub.MerchantID, At: at}); err != nil {
		return fmt.Errorf("hold slot for end claim: %w", err)
	}
	return c.Record(ctx, sub, endClaimKind(sub), endOf(sub, now))
}

// ScheduleNMIDelete records the claim of the ended subscription's end.
func (c *EndClaims) ScheduleNMIDelete(ctx context.Context, _ string, subscriptionID uuid.UUID, _ time.Time) error {
	sub, err := subscriptions.NewSubscriptionRepo(c.db).GetByID(ctx, subscriptionID)
	if err != nil {
		return fmt.Errorf("load subscription for end claim: %w", err)
	}
	return c.Record(ctx, sub, endClaimKind(sub), endOf(sub, c.asOf))
}

// CancelNMIDelete withdraws the claim: the subscription is live again.
func (c *EndClaims) CancelNMIDelete(ctx context.Context, _ string, subscriptionID uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	_, err = c.db.Gen(ctx).SettleEndClaim(ctx, gen.SettleEndClaimParams{MerchantID: mid.UUID(), SubscriptionID: subscriptionID})
	return err
}

// HoldNMISchedule sends nothing: an import pauses no schedule.
func (c *EndClaims) HoldNMISchedule(context.Context, *models.Subscription, bool, string, time.Time) error {
	return nil
}

// Record keeps the claim that sub ended at end, due to be read at once.
func (c *EndClaims) Record(ctx context.Context, sub *models.Subscription, kind string, end time.Time) error {
	return c.db.Gen(ctx).RecordEndClaim(ctx, gen.RecordEndClaimParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, PspID: sub.PspID,
		Kind: kind, EndedAt: end.UTC(), ClaimedAt: c.asOf, DueAt: c.asOf})
}

func endClaimKind(sub *models.Subscription) string {
	if sub.CancelType != nil {
		switch *sub.CancelType {
		case models.CancelTypeUser, models.CancelTypeMerchant:
			return EndClaimUserCanceled
		case models.CancelTypeChargeback:
			return EndClaimChargeback
		case models.CancelTypeProvider, models.CancelTypeUnknown:
			return EndClaimUnknown
		}
	}
	return EndClaimDunningExhausted
}

func endOf(sub *models.Subscription, fallback time.Time) time.Time {
	if sub.EndedAt != nil {
		return sub.EndedAt.UTC()
	}
	if sub.CanceledAt != nil {
		return sub.CanceledAt.UTC()
	}
	return fallback.UTC()
}

// settleEndClaims reads the PSP's claims due by now, NMI's batch at a time,
// and settles each from what NMI holds. Only NMI ends a schedule on a local
// end, so only its claims are read.
func settleEndClaims(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, armed MerchantPullClients, provider Provider, psp uuid.UUID, now time.Time) error {
	if provider != ProviderNMI {
		return nil
	}
	client, _ := NMIReader(armed)
	if client == nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	afterAt, afterID := time.Time{}, uuid.Nil
	for {
		page, err := database.Gen(ctx).ListDueEndClaims(ctx, gen.ListDueEndClaimsParams{MerchantID: mid.UUID(), PspID: psp, Now: now,
			AfterDueAt: afterAt, AfterID: afterID, RowLimit: int32(nmi.MaxQueryIDs)})
		if err != nil {
			return fmt.Errorf("end claims of PSP %s: %w", psp, err)
		}
		if len(page) == 0 {
			return nil
		}
		if err := settleClaimPage(ctx, database, lc, client, mid.UUID(), page, now); err != nil {
			return err
		}
		last := page[len(page)-1]
		afterAt, afterID = last.DueAt, last.SubscriptionID
		if len(page) < nmi.MaxQueryIDs {
			return nil
		}
	}
}

func settleClaimPage(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmi.NMIClient, mid uuid.UUID, page []gen.ListDueEndClaimsRow, now time.Time) error {
	q := database.Gen(ctx)
	repo := subscriptions.NewSubscriptionRepo(database)
	claims := map[uuid.UUID]gen.ListDueEndClaimsRow{}
	var subs []*models.Subscription
	var since time.Time
	for _, claim := range page {
		sub, err := repo.GetByID(ctx, claim.SubscriptionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, subscriptions.ErrSubscriptionNotFound) {
			return fmt.Errorf("end claim of %s: %w", billing.SubscriptionID(claim.SubscriptionID), err)
		}
		if sub == nil || err != nil || sub.Status != models.StatusCanceled || strings.TrimSpace(sub.RailSubscriptionID) == "" {
			// Gone, or live again: nothing is claimed any more.
			if _, err := q.SettleEndClaim(ctx, gen.SettleEndClaimParams{MerchantID: mid, SubscriptionID: claim.SubscriptionID}); err != nil {
				return err
			}
			continue
		}
		claims[sub.ID] = claim
		subs = append(subs, sub)
		from := claim.EndedAt
		if claim.Kind == EndClaimUnknown {
			// Its reason is read from the declines before its end.
			lookback, err := reasonLookback(ctx, database, sub)
			if err != nil {
				return err
			}
			from = from.Add(-lookback)
		}
		if since.IsZero() || from.Before(since) {
			since = from
		}
	}
	if len(subs) == 0 {
		return nil
	}
	snaps, errs := readNMISchedules(ctx, database, client, subs, since.Add(-24*time.Hour), now)
	if snaps == nil {
		return errs
	}
	for _, sub := range subs {
		snap := snaps[sub.ID]
		if snap == nil {
			continue
		}
		if err := settleClaim(ctx, database, lc, sub, claims[sub.ID], snap, now); err != nil {
			errs = errors.Join(errs, fmt.Errorf("end claim of %s: %w", billing.SubscriptionID(sub.ID), err))
		}
	}
	return errs
}

// settleClaim decides one claim from the read of its schedule.
func settleClaim(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, claim gen.ListDueEndClaimsRow, snap *RemoteSnapshot, now time.Time) error {
	q := database.Gen(ctx)
	var paid []RemoteTransaction
	for _, t := range snap.Transactions {
		if t.Success && chargeAttempt(t.Type) && t.OccurredAt.After(claim.EndedAt) {
			paid = append(paid, t)
		}
	}
	present := len(snap.Subscriptions) == 1
	settle := func() error {
		_, err := q.SettleEndClaim(ctx, gen.SettleEndClaimParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
		return err
	}
	if claim.Kind == EndClaimUnknown && len(paid) == 0 {
		if err := recoverClaimedReason(ctx, database, sub, claim, snap); err != nil {
			return err
		}
	}
	switch {
	case len(paid) > 0:
		revived, err := reviveClaimed(ctx, database, lc, sub, snap, paid, present, now)
		if err != nil {
			return err
		}
		if err := recordEndContradicted(ctx, q, sub, claim, paid, revived); err != nil {
			return err
		}
		if !revived {
			if _, err := q.ClearSubscriptionDeletionMarker(ctx, gen.ClearSubscriptionDeletionMarkerParams{MerchantID: sub.MerchantID, ID: sub.ID,
				PspID: sub.PspID, RailSubscriptionID: sub.RailSubscriptionID, Now: now}); err != nil {
				return err
			}
		}
		return settle()
	case !present:
		// NMI no longer holds the schedule: nothing bills it.
		if _, err := q.ClearSubscriptionDeletionMarker(ctx, gen.ClearSubscriptionDeletionMarkerParams{MerchantID: sub.MerchantID, ID: sub.ID,
			PspID: sub.PspID, RailSubscriptionID: sub.RailSubscriptionID, Now: now}); err != nil {
			return err
		}
		return settle()
	}
	window, err := dunningWindowOf(ctx, database, sub)
	if err != nil {
		return err
	}
	if due := claim.EndedAt.Add(window); now.Before(due) {
		// NMI may yet charge it: read it again once a dunning window passed.
		return q.DeferEndClaim(ctx, gen.DeferEndClaimParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DueAt: due, ReadAt: now})
	}
	if err := proposeScheduleDelete(ctx, q, sub, claim, snap, now); err != nil {
		return err
	}
	return settle()
}

// reviveClaimed makes the subscription live again with the period NMI's
// charges paid: from the latest approved charge to the schedule's next
// charge, else one cycle on. A schedule NMI ended whose paid period is over
// stays ended. Reports whether it revived.
func reviveClaimed(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, snap *RemoteSnapshot, paid []RemoteTransaction, present bool, now time.Time) (bool, error) {
	last := paid[0]
	for _, t := range paid[1:] {
		if t.OccurredAt.After(last.OccurredAt) {
			last = t
		}
	}
	start := last.OccurredAt.UTC()
	var end time.Time
	if present && snap.Subscriptions[0].NextBillingAt != nil && snap.Subscriptions[0].NextBillingAt.After(start) {
		end = snap.Subscriptions[0].NextBillingAt.UTC()
	} else {
		hours, err := cycleHours(ctx, database, sub)
		if err != nil {
			return false, err
		}
		if hours <= 0 {
			return false, nil
		}
		end = start.Add(time.Duration(hours) * time.Hour)
	}
	if !present && !end.After(now) {
		return false, nil
	}
	revived, err := lc.Decide(ctx, database, sub.ID, lifecycle.Reinstate{PeriodStart: start, PeriodEnd: end}, subscriptions.EffectOptions{},
		func(_ context.Context, _ *db.DB, locked *models.Subscription) (bool, error) {
			return locked.Status == models.StatusCanceled, nil
		})
	if pgErr := (*pgconn.PgError)(nil); errors.As(err, &pgErr) && pgErr.Code == "23505" {
		// Another live row holds the customer's product: the finding says so.
		return false, nil
	}
	return revived, err
}

// recoverClaimedReason gives a claimed end of unknown reason the failed
// payment its schedule's declines before the end show. Without them it stays
// unknown. sub is reloaded as recovered: whatever the same read goes on to
// propose is computed on the row it left.
func recoverClaimedReason(ctx context.Context, database *db.DB, sub *models.Subscription, claim gen.ListDueEndClaimsRow, snap *RemoteSnapshot) error {
	hours, err := cycleHours(ctx, database, sub)
	if err != nil || hours <= 0 {
		return err
	}
	window, err := dunningWindowOf(ctx, database, sub)
	if err != nil {
		return err
	}
	if !failedBeforeEnd(snap.Transactions, claim.EndedAt, time.Duration(hours)*time.Hour, window) {
		return nil
	}
	changed, err := recoverEndReason(ctx, database.Gen(ctx), sub, models.CancelTypeExpired, nil)
	if err != nil || !changed {
		return err
	}
	recovered, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, sub.ID)
	if err != nil {
		return err
	}
	*sub = *recovered
	return nil
}

// reasonLookback is how far before its end a claim's read reaches for the
// declines that would explain it: a cycle and a dunning window.
func reasonLookback(ctx context.Context, database *db.DB, sub *models.Subscription) (time.Duration, error) {
	hours, err := cycleHours(ctx, database, sub)
	if err != nil {
		return 0, err
	}
	window, err := dunningWindowOf(ctx, database, sub)
	return time.Duration(hours)*time.Hour + window, err
}

// cycleHours is the subscription's billing cycle: its period's, else its
// price's.
func cycleHours(ctx context.Context, database *db.DB, sub *models.Subscription) (int, error) {
	if sub.CurrentPeriodStartsAt != nil && sub.CurrentPeriodEndsAt != nil {
		if hours := collection.CycleHoursBetween(*sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt); hours > 0 {
			return hours, nil
		}
	}
	price, err := database.Gen(ctx).GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if price.BillingIntervalHours == nil {
		return 0, nil
	}
	return int(*price.BillingIntervalHours), nil
}

// recordEndContradicted tells the merchant the source was wrong.
func recordEndContradicted(ctx context.Context, q *gen.Queries, sub *models.Subscription, claim gen.ListDueEndClaimsRow, paid []RemoteTransaction, revived bool) error {
	charges := make([]map[string]any, 0, len(paid))
	for _, t := range paid {
		charges = append(charges, map[string]any{"transaction_id": t.TransactionID, "amount": t.formatAmount(), "at": t.OccurredAt.UTC().Format(time.RFC3339)})
	}
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "psp_id": billing.PSPID(sub.PspID).String(),
		"claim":         map[string]any{"kind": claim.Kind, "ended_at": claim.EndedAt.UTC().Format(time.RFC3339), "claimed_at": claim.ClaimedAt.UTC().Format(time.RFC3339)},
		"charges_since": charges, "live": revived})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("the import said subscription %s ended (%s) at %s, but its provider charged it %d time(s) since; ", billing.SubscriptionID(sub.ID), claim.Kind,
		claim.EndedAt.UTC().Format(time.RFC3339), len(paid))
	if revived {
		action += "it is live again with the period those charges paid. Correct the source."
	} else {
		action += "its schedule is gone and that period is over, so it stays ended. Correct the source."
	}
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID,
		FindingType: FindingEndContradicted, SubjectKey: "subscription:" + sub.ID.String(),
		Severity: string(SeverityHigh), Status: string(FindingStatusRequiresReview), RecommendedAction: &action, Evidence: evidence})
	return err
}

// proposeScheduleDelete raises the proposal to delete a schedule NMI still
// holds with no approved charge a dunning window past the claimed end. Only a
// person approves it.
func proposeScheduleDelete(ctx context.Context, q *gen.Queries, sub *models.Subscription, claim gen.ListDueEndClaimsRow, snap *RemoteSnapshot, now time.Time) error {
	declines := 0
	for _, t := range snap.Transactions {
		if !t.Success && t.OccurredAt.After(claim.EndedAt) {
			declines++
		}
	}
	remote := map[string]any{"rail_subscription_id": sub.RailSubscriptionID, "declines_since": declines,
		"claim": map[string]any{"kind": claim.Kind, "ended_at": claim.EndedAt.UTC().Format(time.RFC3339)}}
	if next := snap.Subscriptions[0].NextBillingAt; next != nil {
		remote["next_charge_at"] = next.UTC().Format(time.RFC3339)
	}
	f := Finding{Provider: ProviderNMI, PSPID: sub.PspID, Type: FindingOrphanedSchedule, SubjectKey: sub.ID.String(),
		Severity: SeverityMedium, Status: FindingStatusAdminRequired, RequiresAdmin: true, RemoteEvidence: remote, Source: billing.ProposalSourceVerification,
		RecommendedAction: fmt.Sprintf("the import said this subscription ended (%s) at %s; NMI still holds its schedule with no approved charge since. Approving deletes the schedule at NMI.",
			claim.Kind, claim.EndedAt.UTC().Format(time.RFC3339))}
	rv := sub.RowVersion
	customer := billing.CustomerID(sub.CustomerID)
	f.Change = &Change{FindingChange: billing.FindingChange{Kind: billing.ChangeCancelProviderSchedule, Subject: subscriptionSubject(sub.ID), CustomerID: &customer,
		From:    map[string]any{"status": string(sub.Status), "current_period_ends_at": timeOrNil(sub.CurrentPeriodEndsAt)},
		To:      map[string]any{"provider_schedule": "canceled"},
		Effects: billing.ChangeEffects{ProviderWrite: true}, Basis: billing.ChangeBasis{RowVersion: &rv}, ObservedAt: now.UTC(),
		Evidence: billing.ChangeEvidence{Read: "by_id", Provider: remote}},
		Apply: ChangeApply{CancelSchedule: &CancelScheduleAction{SubscriptionID: sub.ID}}}
	cols, err := proposalColumns(f)
	if err != nil {
		return err
	}
	action := f.RecommendedAction
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID, PspID: &sub.PspID,
		FindingType: string(f.Type), SubjectKey: f.SubjectKey, Severity: string(f.Severity), Status: string(f.Status), RecommendedAction: &action,
		Evidence: findingEvidence(f), Change: cols.change, Source: cols.source, EvidenceDigest: cols.digest})
	return err
}
