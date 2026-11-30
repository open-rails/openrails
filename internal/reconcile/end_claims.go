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
// subscription's end, while the provider's schedule may still bill, for no
// recorded reason, for a failed payment, or with a runway past its book's
// horizon, is an end claim; once the PSP can be read, a read of the schedule
// settles it from what the provider records, never from what it does not:
// approved charges after an end that was no member's cancel make the
// subscription live again; after a member's own cancel they are refund
// proposals and the schedule is stopped; a runway the provider's payments do
// not cover ends where they do, through the cancel gate; a schedule with no
// charge a dunning window past its end becomes a proposal to delete it a
// person approves; a schedule the provider's record shows deleted needs
// nothing; one it says it never held proves nothing and is read again later.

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
	return c.recordEnd(ctx, sub)
}

// ScheduleNMIDelete records the claim of the ended subscription's end.
func (c *EndClaims) ScheduleNMIDelete(ctx context.Context, _ string, subscriptionID uuid.UUID, _ time.Time) error {
	sub, err := subscriptions.NewSubscriptionRepo(c.db).GetByID(ctx, subscriptionID)
	if err != nil {
		return fmt.Errorf("load subscription for end claim: %w", err)
	}
	return c.recordEnd(ctx, sub)
}

// recordEnd claims sub's end as its row dates it. An end no source dated is
// no claim a read can settle: its provider's record dates it instead.
func (c *EndClaims) recordEnd(ctx context.Context, sub *models.Subscription) error {
	if sub.EndedAt == nil {
		return nil
	}
	return c.Record(ctx, sub, endClaimKind(sub), sub.EndedAt.UTC())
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
		if err := settleClaimPage(ctx, database, lc, client, mid.UUID(), psp, page, now); err != nil {
			return err
		}
		last := page[len(page)-1]
		afterAt, afterID = last.DueAt, last.SubscriptionID
		if len(page) < nmi.MaxQueryIDs {
			return nil
		}
	}
}

func settleClaimPage(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmi.NMIClient, mid, psp uuid.UUID, page []gen.ListDueEndClaimsRow, now time.Time) error {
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
		if runway(claim) {
			// What paid the runway is read from the cycles before it.
			hours, months, err := cycleOf(ctx, database, sub)
			if err != nil {
				return err
			}
			from = minTime(from, claimReadSince(claim.EndedAt, cycleSpan(hours, months), now))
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
	covers, err := runwayCovers(ctx, database, client, subs, claims, snaps, now)
	errs = errors.Join(errs, err)
	// A runway the read refutes ends access: the page's corrections pass
	// the cancel gate together.
	refuted := 0
	for _, sub := range subs {
		if _, ok := refutedRunway(claims[sub.ID], covers[sub.ID], now); ok {
			refuted++
		}
	}
	ctx = GateCancelPass(ctx, database, billing.MerchantID(mid), ProviderNMI, psp, refuted)
	for _, sub := range subs {
		snap := snaps[sub.ID]
		if snap == nil {
			continue
		}
		if err := settleClaim(ctx, database, lc, sub, claims[sub.ID], snap, covers[sub.ID], now); err != nil {
			errs = errors.Join(errs, fmt.Errorf("end claim of %s: %w", billing.SubscriptionID(sub.ID), err))
		}
	}
	return errs
}

// runwayCovers is what NMI's payments cover of each runway claim still
// ahead, read back to the schedule's start when the page's read holds no
// approved charge of it.
func runwayCovers(ctx context.Context, database *db.DB, client *nmi.NMIClient, subs []*models.Subscription, claims map[uuid.UUID]gen.ListDueEndClaimsRow, snaps map[uuid.UUID]*RemoteSnapshot, now time.Time) (map[uuid.UUID]paidCover, error) {
	out := map[uuid.UUID]paidCover{}
	cycles := map[uuid.UUID][2]int{}
	var back []*models.Subscription
	for _, sub := range subs {
		snap, claim := snaps[sub.ID], claims[sub.ID]
		if snap == nil || !runway(claim) || !claim.EndedAt.After(now) {
			continue
		}
		hours, months, err := cycleOf(ctx, database, sub)
		if err != nil {
			return out, err
		}
		cycles[sub.ID] = [2]int{hours, months}
		cover, known := providerCover(ProviderNMI, snap, hours, months)
		switch {
		case !known:
		case cover.none:
			back = append(back, sub)
		default:
			out[sub.ID] = cover
		}
	}
	if len(back) == 0 {
		return out, nil
	}
	older, _, err := readBack(ctx, database, client, back, now)
	for _, sub := range back {
		if snap := older[sub.ID]; snap != nil {
			if cover, known := providerCover(ProviderNMI, snap, cycles[sub.ID][0], cycles[sub.ID][1]); known && !cover.none {
				out[sub.ID] = cover
			}
		}
	}
	return out, err
}

// runway reports a claim whose end its source put past the book's horizon:
// time the provider's payments must cover.
func runway(claim gen.ListDueEndClaimsRow) bool {
	return claim.EndedAt.After(claim.ClaimedAt)
}

// refutedRunway is what the provider's payments cover of a runway claim
// still ahead, when they positively cover less than its end; ok is false when
// they cover it, or the read cannot tell (no cover: none read, or no approved
// charge in the schedule's whole record).
func refutedRunway(claim gen.ListDueEndClaimsRow, cover paidCover, now time.Time) (paidCover, bool) {
	if !runway(claim) || !claim.EndedAt.After(now) || cover.end.IsZero() || !cover.end.Before(claim.EndedAt.Add(-claimSlack)) {
		return paidCover{}, false
	}
	return cover, true
}

// FindingRunwayRefuted is an ended subscription whose source said it was
// paid through an end its provider's payments do not cover.
const FindingRunwayRefuted = "life.import.runway_refuted"

// settleRunway ends a refuted runway where its provider's payments cover
// it, unless the cancel gate holds the correction (the claim then stands, its
// access kept); either way a finding says so. It reports whether the claim
// still has its end to read: a runway the read confirms, or one corrected,
// leaves only what comes after the end.
func settleRunway(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, claim *gen.ListDueEndClaimsRow, snap *RemoteSnapshot, cover paidCover, now time.Time) error {
	cover, ok := refutedRunway(*claim, cover, now)
	if !ok {
		return nil
	}
	paid := cover.end
	held, err := cancelHeld(subscriptions.WithProviderRead(ctx, sub.PspID, snap.FetchedAt), database, sub, Decision{Kind: TransitionCancel, Reason: "runway_refuted"}, now)
	if err != nil {
		return err
	}
	q := database.Gen(ctx)
	if !held {
		corrected, err := CorrectPaidThrough(ctx, database, lc, sub, cover.startPtr(), paid, now)
		if errors.Is(err, ErrNothingPaid) {
			// Nothing paid since its start: it ends now.
			corrected, err = lc.CorrectPaidThrough(ctx, database, sub.ID, sub.StartedAt, now, now)
		}
		if err != nil {
			return err
		}
		if corrected != nil {
			*sub = *corrected
			claim.EndedAt = corrected.EndedAt.UTC()
			if err := q.RecordEndClaim(ctx, gen.RecordEndClaimParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, PspID: sub.PspID,
				Kind: claim.Kind, EndedAt: claim.EndedAt, ClaimedAt: claim.ClaimedAt, DueAt: claim.DueAt}); err != nil {
				return err
			}
		}
	}
	covered := paid.UTC().Format(time.RFC3339)
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "psp_id": billing.PSPID(sub.PspID).String(),
		"claimed_end": claim.EndedAt.UTC().Format(time.RFC3339), "claimed_at": claim.ClaimedAt.UTC().Format(time.RFC3339), "provider_paid_through": covered, "held": held})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("the import said canceled subscription %s keeps access until its end, but its provider's payments cover only through %s; it ends there (never before now). Correct the source.",
		billing.SubscriptionID(sub.ID), covered)
	if held {
		action = fmt.Sprintf("the import said canceled subscription %s keeps access until its end, but its provider's payments cover only through %s. The correction, which ends access beyond it, is held by the cancel gate (the merchant's destructive posture or the pass's budget): the end and its access stand until a later read may apply it.",
			billing.SubscriptionID(sub.ID), covered)
	}
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID, FindingType: FindingRunwayRefuted,
		SubjectKey: "subscription:" + sub.ID.String(), Severity: string(SeverityMedium), Status: string(FindingStatusRequiresReview), RecommendedAction: &action, Evidence: evidence})
	return err
}

// settleClaim decides one claim from the read of its schedule.
func settleClaim(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, claim gen.ListDueEndClaimsRow, snap *RemoteSnapshot, cover paidCover, now time.Time) error {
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
	if !present && !snap.Capabilities.Subscriptions {
		// NMI says it never held the schedule under this key: that settles
		// nothing. It is read again a day on.
		return q.DeferEndClaim(ctx, gen.DeferEndClaimParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DueAt: now.Add(24 * time.Hour), ReadAt: now})
	}
	if err := settleRunway(ctx, database, lc, sub, &claim, snap, cover, now); err != nil {
		return err
	}
	if claim.Kind == EndClaimUnknown && len(paid) == 0 && !present {
		// Only a schedule NMI's record shows deleted ended for its declines.
		if err := recoverClaimedReason(ctx, database, sub, claim, snap); err != nil {
			return err
		}
	}
	switch {
	case len(paid) > 0 && claim.Kind == EndClaimUserCanceled:
		// The member's own cancel stands: no charge revives it. Each is
		// recorded, its refund proposed, and the schedule stopped.
		if err := chargedAfterMemberCancel(ctx, database, sub, paid, now); err != nil {
			return err
		}
		if err := recordEndContradicted(ctx, q, sub, claim, paid, false, present); err != nil {
			return err
		}
		return settle()
	case len(paid) > 0:
		revived, err := reviveClaimed(ctx, database, lc, sub, snap, paid, present)
		if err != nil {
			return err
		}
		if err := recordEndContradicted(ctx, q, sub, claim, paid, revived, present); err != nil {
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
		// NMI's record shows the schedule deleted: nothing bills it.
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
// charges paid, as a paid-through claim's cover reads it: from the latest
// approved charge through its price's cycle, or NMI's next charge date when
// that charge paid the cycle ending there. A schedule NMI's record shows
// deleted is not revived: nothing bills it. Reports whether it revived.
func reviveClaimed(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, snap *RemoteSnapshot, paid []RemoteTransaction, present bool) (bool, error) {
	if !present {
		return false, nil
	}
	hours, months, err := cycleOf(ctx, database, sub)
	if err != nil {
		return false, err
	}
	cover, known := providerCover(ProviderNMI, &RemoteSnapshot{Subscriptions: snap.Subscriptions, Transactions: paid}, hours, months)
	if !known || cover.none {
		return false, nil
	}
	start, end := cover.start, cover.end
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
	changed, err := recoverEndReason(ctx, database.Gen(ctx), sub, models.CancelTypeExpired, nil, recoveredFromProvider)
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

// cycleHours is the subscription's billing cycle, by its price: a period's
// width is no cycle (an import's runway spans many). A calendar cycle is
// the months before its period's end, else now.
func cycleHours(ctx context.Context, database *db.DB, sub *models.Subscription) (int, error) {
	hours, months, err := cycleOf(ctx, database, sub)
	if err != nil || months <= 0 {
		return hours, err
	}
	end := sub.KnownFrom().UTC().AddDate(0, months, 0)
	switch {
	case sub.CurrentPeriodEndsAt != nil:
		end = sub.CurrentPeriodEndsAt.UTC()
	case sub.EndedAt != nil:
		end = sub.EndedAt.UTC()
	}
	return collection.CycleHoursBetween(end.AddDate(0, -months, 0), end), nil
}

// recordEndContradicted tells the merchant the source was wrong.
func recordEndContradicted(ctx context.Context, q *gen.Queries, sub *models.Subscription, claim gen.ListDueEndClaimsRow, paid []RemoteTransaction, revived, present bool) error {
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
	switch {
	case revived:
		action += "it is live again with the period those charges paid. Correct the source."
	case !present:
		action += "its schedule is deleted at the provider, so it stays ended: restore the period those charges paid, or refund them. Correct the source."
	default:
		action += "it stays ended. Correct the source."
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
