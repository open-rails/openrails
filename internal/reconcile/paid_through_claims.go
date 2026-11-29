package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// A paid-through its source claimed with no recorded payment behind it is
// settled by the verifier's read of the provider before the row is decided:
// a payment of the claimed cycle confirms it; otherwise the row is paid
// through what the provider's payments cover, and a finding says so.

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

// providerPaidThrough is what the provider's read says the row is paid
// through: on NMI, whose next charge date is no proof of payment, its latest
// approved charge's cycle (to its next charge date when that charge paid the
// cycle ending there), or the read's start when none was approved and its
// declines or the schedule's end show none was paid; elsewhere the
// provider's own paid-through. known is false when the read cannot tell.
func providerPaidThrough(provider Provider, snap *RemoteSnapshot, hours, months int, since time.Time) (paid time.Time, known bool) {
	var remote *RemoteSubscription
	if len(snap.Subscriptions) == 1 {
		remote = &snap.Subscriptions[0]
	}
	if provider != ProviderNMI {
		if remote == nil || remote.NextBillingAt == nil {
			return time.Time{}, false
		}
		return remote.NextBillingAt.UTC(), true
	}
	if hours <= 0 && months <= 0 {
		return time.Time{}, false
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
		if declined || remote == nil {
			return since, true
		}
		return time.Time{}, false
	}
	through := addCycle(latest.OccurredAt.UTC(), hours, months)
	if remote != nil && remote.NextBillingAt != nil {
		next := remote.NextBillingAt.UTC()
		if next.After(latest.OccurredAt) && !next.After(through.Add(claimSlack)) {
			through = next
		}
	}
	return through, true
}

// settlePaidThroughClaims settles the claims of the read rows. A refuted
// claim's row is reloaded as corrected.
func settlePaidThroughClaims(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, provider Provider, subs []*models.Subscription, snaps map[uuid.UUID]*RemoteSnapshot, now time.Time) error {
	q := database.Gen(ctx)
	claims, err := paidThroughClaims(ctx, q, subs)
	if err != nil || len(claims) == 0 {
		return err
	}
	var errs error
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
		paid, known := providerPaidThrough(provider, snap, hours, months, claimReadSince(claim.PaidThrough, cycleSpan(hours, months), now))
		if !known {
			continue
		}
		settled := func() error {
			_, err := q.SettlePaidThroughClaim(ctx, gen.SettlePaidThroughClaimParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
			return err
		}
		if !paid.Before(claim.PaidThrough.Add(-claimSlack)) {
			errs = errors.Join(errs, settled())
			continue
		}
		var start, end *time.Time
		if paid.After(sub.StartedAt) {
			s, e := addCycle(paid, -hours, -months), paid
			if s.Before(sub.StartedAt) {
				s = sub.StartedAt.UTC()
			}
			start, end = &s, &e
		}
		err = database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := database.NewWithPgxTx(tx)
			corrected, err := lc.CorrectClaimedPeriod(ctx, txdb, sub.ID, start, end, now)
			if err != nil || corrected == nil {
				return err
			}
			if err := recordPaidThroughRefuted(ctx, txdb.Gen(ctx), corrected, claim, end); err != nil {
				return err
			}
			if _, err := txdb.Gen(ctx).SettlePaidThroughClaim(ctx, gen.SettlePaidThroughClaimParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID}); err != nil {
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
// its provider's payments cover.
func recordPaidThroughRefuted(ctx context.Context, q *gen.Queries, sub *models.Subscription, claim gen.BillingSubscriptionPaidThroughClaim, paid *time.Time) error {
	covered := any(nil)
	if paid != nil {
		covered = paid.UTC().Format(time.RFC3339)
	}
	evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "psp_id": billing.PSPID(sub.PspID).String(),
		"claimed_paid_through": claim.PaidThrough.UTC().Format(time.RFC3339), "claimed_at": claim.ClaimedAt.UTC().Format(time.RFC3339), "provider_paid_through": covered})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("the import said subscription %s is paid through %s, but its provider's payments cover ", billing.SubscriptionID(sub.ID), claim.PaidThrough.UTC().Format(time.RFC3339))
	if paid != nil {
		action += "only through " + paid.UTC().Format(time.RFC3339)
	} else {
		action += "no recent period"
	}
	action += "; its period and access follow the provider. Correct the source."
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID, PspID: &sub.PspID,
		FindingType: FindingPaidThroughRefuted, SubjectKey: "subscription:" + sub.ID.String(),
		Severity: string(SeverityMedium), Status: string(FindingStatusRequiresReview), RecommendedAction: &action, Evidence: evidence})
	return err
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
