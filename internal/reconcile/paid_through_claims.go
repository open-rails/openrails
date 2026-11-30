package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// A paid-through its source claimed with no recorded payment behind it is
// settled by the verifier's read of the provider before the row is decided:
// a payment of the claimed cycle confirms it; an earlier approved charge
// corrects it to that charge's cycle, through the pass's cancel gate, and a
// finding says so. A read with no approved charge is read back to the
// schedule's start: its floor is no paid-through. A read that shows nothing,
// or a schedule whose whole record holds no approved charge, leaves the claim
// standing.

// FindingPaidThroughRefuted is a subscription whose source claimed a
// paid-through its provider's payments do not cover.
const FindingPaidThroughRefuted = "life.import.paid_through_refuted"

// claimSlack is how far short of a claimed paid-through a provider's
// boundary may fall and still confirm it (provider day boundaries).
const claimSlack = 24 * time.Hour

func paidThroughClaims(ctx context.Context, q *gen.Queries, subs []*models.Subscription) (map[uuid.UUID]gen.BillingSubscriptionPaidThroughClaim, error) {
	out := map[uuid.UUID]gen.BillingSubscriptionPaidThroughClaim{}
	if len(subs) == 0 {
		return out, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(subs))
	for _, s := range subs {
		if s.Status == models.StatusUnverified {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.ListPaidThroughClaims(ctx, gen.ListPaidThroughClaimsParams{MerchantID: mid.UUID(), SubscriptionIds: ids})
	for _, r := range rows {
		out[r.SubscriptionID] = r
	}
	return out, err
}

// claimReadSince is where a read of a claimed row's charges starts: the
// claimed cycle, and the last two cycles when the claim is still ahead.
func claimReadSince(claim time.Time, cycle time.Duration, now time.Time) time.Time {
	from := claim.Add(-cycle)
	if alt := now.Add(-2 * cycle); alt.Before(from) {
		from = alt
	}
	return from.Add(-claimSlack)
}

// cycleOf is the subscription's billing cycle and whether it is calendar
// months.
func cycleOf(ctx context.Context, database *db.DB, sub *models.Subscription) (hours, months int, err error) {
	price, err := database.Gen(ctx).GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	if price.BillingIntervalMonths != nil && *price.BillingIntervalMonths > 0 {
		return 0, int(*price.BillingIntervalMonths), nil
	}
	if price.BillingIntervalHours != nil {
		return int(*price.BillingIntervalHours), 0, nil
	}
	return 0, 0, nil
}

func cycleSpan(hours, months int) time.Duration {
	if months > 0 {
		return time.Duration(months) * 31 * 24 * time.Hour
	}
	return time.Duration(hours) * time.Hour
}

func addCycle(t time.Time, hours, months int) time.Time {
	if months > 0 {
		return t.AddDate(0, months, 0)
	}
	return t.Add(time.Duration(hours) * time.Hour)
}

// paidCover is what a provider's read says its payments cover: through end,
// paid by the approved charge at start (zero when the provider states no
// start). none is a read that holds no approved charge since its floor while
// the schedule's declines, or its deletion record, show it billed: what paid
// it is earlier, and the floor is no paid-through.
type paidCover struct {
	start, end time.Time
	none       bool
}

// startPtr is the cover's start, nil when unknown.
func (c paidCover) startPtr() *time.Time {
	if c.start.IsZero() {
		return nil
	}
	at := c.start.UTC()
	return &at
}

// providerCover is what the provider's read says the row is paid through,
// from positive evidence only: on NMI, whose next charge date is no proof of
// payment, its latest approved charge's cycle from that charge (to its next
// charge date when that charge paid the cycle ending there); elsewhere the
// provider's own paid-through and period start. known is false when the read
// cannot tell: a schedule NMI says it never held under this key is no
// evidence.
func providerCover(provider Provider, snap *RemoteSnapshot, hours, months int) (cover paidCover, known bool) {
	var remote *RemoteSubscription
	if len(snap.Subscriptions) == 1 {
		remote = &snap.Subscriptions[0]
	}
	if provider != ProviderNMI {
		if remote == nil || remote.NextBillingAt == nil {
			return paidCover{}, false
		}
		cover.end = remote.NextBillingAt.UTC()
		if s := remote.PeriodStart; s != nil && s.Before(cover.end) {
			cover.start = s.UTC()
		}
		return cover, true
	}
	if hours <= 0 && months <= 0 {
		return paidCover{}, false
	}
	var latest *RemoteTransaction
	declined := false
	for i := range snap.Transactions {
		t := &snap.Transactions[i]
		if !chargeAttempt(t.Type) {
			continue
		}
		if !t.Success {
			declined = true
			continue
		}
		if latest == nil || t.OccurredAt.After(latest.OccurredAt) {
			latest = t
		}
	}
	if latest == nil {
		if declined || remote == nil && snap.Capabilities.Subscriptions {
			return paidCover{none: true}, true
		}
		return paidCover{}, false
	}
	cover.start = latest.OccurredAt.UTC()
	cover.end = addCycle(cover.start, hours, months)
	if remote != nil && remote.NextBillingAt != nil {
		next := remote.NextBillingAt.UTC()
		if next.After(latest.OccurredAt) && !next.After(cover.end.Add(claimSlack)) {
			cover.end = next
		}
	}
	return cover, true
}

// historyFloor is where a read of a schedule's whole record starts: the
// earliest date NMI's Query API documentation names (its sample query's
// start_date=20060913), which states no earlier bound.
var historyFloor = time.Date(2006, time.September, 13, 0, 0, 0, 0, time.UTC)

// readBack reads again each schedule whose read held no approved charge, from
// its known start or, when its start is unknown, over its whole record: the
// latest approved charge pays its period, wherever it falls. A nil snapshot is
// a schedule this read could not reach.
func readBack(ctx context.Context, database *db.DB, client *nmi.NMIClient, subs []*models.Subscription, now time.Time) (map[uuid.UUID]*RemoteSnapshot, time.Time, error) {
	from := now
	for _, s := range subs {
		if s.StartedAt == nil {
			from = historyFloor
			break
		}
		from = minTime(from, s.StartedAt.UTC().Add(-claimSlack))
	}
	out := make(map[uuid.UUID]*RemoteSnapshot, len(subs))
	var errs error
	for len(subs) > 0 {
		n := min(len(subs), nmi.MaxQueryIDs)
		snaps, err := readNMISchedules(ctx, database, client, subs[:n], from, now)
		errs = errors.Join(errs, err)
		maps.Copy(out, snaps)
		subs = subs[n:]
	}
	return out, from, errs
}

// refutedClaim is a claim the provider's read refutes, and the paid period
// that read covers.
type refutedClaim struct {
	sub    *models.Subscription
	claim  gen.BillingSubscriptionPaidThroughClaim
	cover  paidCover
	readAt time.Time
}

// planPaidThroughClaims settles the claims the read rows' provider confirms
// and returns those it refutes, uncorrected. A read with no approved charge
// reads its schedules back (nmi): a claim NMI's whole record holds no
// approved charge of stands, its finding saying so.
func planPaidThroughClaims(ctx context.Context, database *db.DB, provider Provider, subs []*models.Subscription, snaps map[uuid.UUID]*RemoteSnapshot, now time.Time, client *nmi.NMIClient) ([]refutedClaim, error) {
	q := database.Gen(ctx)
	claims, err := paidThroughClaims(ctx, q, subs)
	if err != nil || len(claims) == 0 {
		return nil, err
	}
	var refuted []refutedClaim
	var errs error
	plan := func(sub *models.Subscription, claim gen.BillingSubscriptionPaidThroughClaim, cover paidCover, readAt time.Time) {
		if !cover.end.Before(claim.PaidThrough.Add(-claimSlack)) {
			_, err := q.SettlePaidThroughClaim(ctx, gen.SettlePaidThroughClaimParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
			errs = errors.Join(errs, err)
			return
		}
		if sub.StartedAt != nil && !cover.end.After(*sub.StartedAt) {
			// No covered period to place: the claim stands for a later read.
			return
		}
		if sub.StartedAt != nil && !cover.start.IsZero() && cover.start.Before(*sub.StartedAt) {
			cover.start = sub.StartedAt.UTC()
		}
		refuted = append(refuted, refutedClaim{sub: sub, claim: claim, cover: cover, readAt: readAt})
	}
	var back []*models.Subscription
	cycles := map[uuid.UUID][2]int{}
	for _, sub := range subs {
		claim, ok := claims[sub.ID]
		snap := snaps[sub.ID]
		if !ok || snap == nil {
			continue
		}
		hours, months, err := cycleOf(ctx, database, sub)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		cycles[sub.ID] = [2]int{hours, months}
		cover, known := providerCover(provider, snap, hours, months)
		switch {
		case !known:
		case cover.none && client != nil:
			back = append(back, sub)
		case cover.none:
		default:
			plan(sub, claim, cover, snap.FetchedAt)
		}
	}
	if len(back) == 0 {
		return refuted, errs
	}
	older, floor, err := readBack(ctx, database, client, back, now)
	errs = errors.Join(errs, err)
	for _, sub := range back {
		snap := older[sub.ID]
		if snap == nil {
			continue
		}
		claim, cycle := claims[sub.ID], cycles[sub.ID]
		cover, known := providerCover(provider, snap, cycle[0], cycle[1])
		switch {
		case !known:
		case cover.none:
			errs = errors.Join(errs, recordPaidThroughUnpaid(ctx, q, sub, claim, floor))
		default:
			plan(sub, claim, cover, snap.FetchedAt)
		}
	}
	return refuted, errs
}

// correctRefutedClaims corrects each refuted claim's period to what its
// provider's payments cover, access beyond it ending, unless the pass's
// cancel gate holds it: the claim then stands, access kept, and its finding
// says so. A corrected row is reloaded.
func correctRefutedClaims(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, refuted []refutedClaim, now time.Time) error {
	var errs error
	for _, r := range refuted {
		sub, claim := r.sub, r.claim
		end := r.cover.end
		read := subscriptions.WithProviderRead(ctx, sub.PspID, r.readAt)
		held, err := cancelHeld(read, database, sub, Decision{Kind: TransitionCancel, Reason: "paid_through_refuted"}, now)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if held {
			errs = errors.Join(errs, recordPaidThroughRefuted(ctx, database.Gen(ctx), sub, claim, &end, true))
			continue
		}
		err = database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := database.NewWithPgxTx(tx)
			// Only a row still unverified on its claim is corrected.
			cur, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, sub.ID)
			if err != nil || cur.Status != models.StatusUnverified {
				return err
			}
			corrected, err := lc.CorrectPaidThrough(ctx, txdb, sub.ID, r.cover.startPtr(), end, now)
			if err != nil || corrected == nil {
				return err
			}
			if err := recordPaidThroughRefuted(ctx, txdb.Gen(ctx), corrected, claim, &end, false); err != nil {
				return err
			}
			*sub = *corrected
			return nil
		})
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("paid-through claim of %s: %w", billing.SubscriptionID(sub.ID), err))
		}
	}
	return errs
}

// recordPaidThroughRefuted tells the merchant the source claimed more than
// its provider's payments cover; held: the correction waits for the cancel
// gate, the claim and its access standing meanwhile.
func recordPaidThroughRefuted(ctx context.Context, q *gen.Queries, sub *models.Subscription, claim gen.BillingSubscriptionPaidThroughClaim, paid *time.Time, held bool) error {
	covered := paid.UTC().Format(time.RFC3339)
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "psp_id": billing.PSPID(sub.PspID).String(),
		"claimed_paid_through": claim.PaidThrough.UTC().Format(time.RFC3339), "claimed_at": claim.ClaimedAt.UTC().Format(time.RFC3339), "provider_paid_through": covered, "held": held})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("the import said subscription %s is paid through %s, but its provider's payments cover only through %s; its period and access follow the provider. Correct the source.",
		billing.SubscriptionID(sub.ID), claim.PaidThrough.UTC().Format(time.RFC3339), covered)
	if held {
		action = fmt.Sprintf("the import said subscription %s is paid through %s, but its provider's payments cover only through %s. The correction, which ends access beyond it, is held by the cancel gate (the merchant's destructive posture or the pass's budget): the claim and its access stand until a later pass may apply it.",
			billing.SubscriptionID(sub.ID), claim.PaidThrough.UTC().Format(time.RFC3339), covered)
	}
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID,
		FindingType: FindingPaidThroughRefuted, SubjectKey: "subscription:" + sub.ID.String(),
		Severity: string(SeverityMedium), Status: string(FindingStatusRequiresReview), RecommendedAction: &action, Evidence: evidence})
	return err
}

// recordPaidThroughUnpaid tells the merchant its provider records no
// approved charge of the schedule since from (its start, or ever): what paid
// the claimed period is unknown, so nothing is corrected.
func recordPaidThroughUnpaid(ctx context.Context, q *gen.Queries, sub *models.Subscription, claim gen.BillingSubscriptionPaidThroughClaim, from time.Time) error {
	ev := map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "psp_id": billing.PSPID(sub.PspID).String(),
		"claimed_paid_through": claim.PaidThrough.UTC().Format(time.RFC3339), "claimed_at": claim.ClaimedAt.UTC().Format(time.RFC3339), "provider_paid_through": nil, "held": false}
	since := "in its whole record (since " + historyFloor.Format(time.DateOnly) + ")"
	if !from.Equal(historyFloor) {
		ev["no_approved_charge_since"] = from.UTC().Format(time.RFC3339)
		since = "since " + from.UTC().Format(time.RFC3339)
	}
	evidence, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	action := fmt.Sprintf("the import said subscription %s is paid through %s, but its provider records no approved charge of its schedule %s. What paid its period is unknown, so nothing is corrected: the claim and its access stand until a read shows what paid it, or a later import corrects the source.",
		billing.SubscriptionID(sub.ID), claim.PaidThrough.UTC().Format(time.RFC3339), since)
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID,
		FindingType: FindingPaidThroughRefuted, SubjectKey: "subscription:" + sub.ID.String(),
		Severity: string(SeverityMedium), Status: string(FindingStatusRequiresReview), RecommendedAction: &action, Evidence: evidence})
	return err
}

// FindingProviderRecordAbsent is a subscription whose provider answers that
// it holds no such record under the PSP's credentials: no evidence of its
// state, so nothing is decided from the read.
const FindingProviderRecordAbsent = "pull.subscription.provider_absent"

// recordProviderRecordAbsent tells the merchant its provider does not know
// the subscription under this PSP's credentials.
func recordProviderRecordAbsent(ctx context.Context, q *gen.Queries, sub *models.Subscription) error {
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "psp_id": billing.PSPID(sub.PspID).String(),
		"rail": string(sub.Rail), "rail_subscription_id": sub.RailSubscriptionID})
	if err != nil {
		return err
	}
	action := providerAbsentAction(string(sub.Rail), sub.RailSubscriptionID)
	source := string(billing.ProposalSourceVerification)
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID, PspID: &sub.PspID, Source: &source,
		FindingType: FindingProviderRecordAbsent, SubjectKey: "subscription:" + sub.ID.String(),
		Severity: string(SeverityHigh), Status: string(FindingStatusRequiresReview), RecommendedAction: &action, Evidence: evidence})
	return err
}

func providerAbsentAction(rail, id string) string {
	return fmt.Sprintf("the provider answers that it holds no %s subscription %s under this PSP's credentials. That is no evidence it ended: the id may be another account's, or the key may reach another gateway. Nothing is decided from the read; check the PSP's credentials and the subscription's id.", rail, id)
}

// claimedPaidThrough reports whether an unverified row's paid-through is
// still its source's claim, which only a read of its provider settles.
func claimedPaidThrough(ctx context.Context, q *gen.Queries, sub *models.Subscription) (bool, error) {
	if sub.Status != models.StatusUnverified {
		return false, nil
	}
	rows, err := q.ListPaidThroughClaims(ctx, gen.ListPaidThroughClaimsParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}})
	return len(rows) > 0, err
}
