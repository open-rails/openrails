package nmi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// An NMI schedule charges its renewal once, on its day. When the verifier
// reads a schedule whose cycle is past reconcile.NMIRebillDeadline and the read
// recorded no attempt for it, NMI's own records of the cycle decide its miss.

const (
	// missProviderSkipped: NMI's schedule moved past the period without
	// charging it, and OpenRails collects it.
	missProviderSkipped = "provider_skipped"
	// missProviderStalled: NMI holds nothing for the cycle and its schedule
	// has not moved past it.
	missProviderStalled = "provider_stalled"
	// missProviderReversed: NMI charged the cycle and the charge was voided
	// or refunded in full. OpenRails never charges it again.
	missProviderReversed = "provider_reversed"
	// missProviderUnrecorded: NMI holds a transaction in the cycle that no
	// attempt records. OpenRails never charges the cycle.
	missProviderUnrecorded = "provider_unrecorded"
	// missScheduleGone: NMI no longer holds the schedule.
	missScheduleGone = "schedule_gone"
)

// overdueNMICycle reports whether sub is an NMI schedule whose current cycle
// is past reconcile.NMIRebillDeadline at now.
func overdueNMICycle(sub *models.Subscription, now time.Time) bool {
	return sub.CollectionPolicy == models.CollectionPolicyNMISchedule && sub.CurrentPeriodEndsAt != nil &&
		!sub.CurrentPeriodEndsAt.Add(reconcile.NMIRebillDeadline).After(now)
}

// settleNMICycles decides, after the read's converge, each cycle due at a
// read row's period end that no attempt or recorded miss settles: any
// transaction NMI holds for it (voided, refunded, off the schedule's date or
// order) is a miss OpenRails never collects, and with none the read's roster
// entry names it. Every schedule's transactions are read in batches
// (searchSchedules). A miss OpenRails would collect is first read by its
// order references and vault one by one, since NMI searches one of each a
// request: a charge outside the schedule keeps OpenRails from charging the
// cycle again; a readonly merchant collects nothing, so it searches none.
// subs are the rows as the read found them. It answers each row it could
// not settle with why.
func settleNMICycles(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmiint.NMIClient, subs []*models.Subscription, snaps map[uuid.UUID]*reconcile.RemoteSnapshot, now time.Time) (map[uuid.UUID]error, error) {
	ctx = nmiint.Bulk(ctx)
	var due []*models.Subscription
	for _, sub := range subs {
		settled, err := database.Gen(ctx).RenewalSettled(ctx, gen.RenewalSettledParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DueAt: sub.CurrentPeriodEndsAt.UTC()})
		if err != nil {
			return nil, err
		}
		if !settled {
			due = append(due, sub)
		}
	}
	if len(due) == 0 {
		return nil, nil
	}
	vaults, err := vaultsOf(ctx, database, due)
	if err != nil {
		return nil, err
	}
	refs := make([]nmiScheduleRef, len(due))
	since := map[string]time.Time{}
	for i, sub := range due {
		refs[i] = nmiScheduleRef{ID: sub.RailSubscriptionID, Vault: vaults[sub.ID]}
		since[sub.RailSubscriptionID] = cycleWindowStart(sub, now)
	}
	var counts nmiReadCounts
	txns, searched := searchSchedules(ctx, client, refs, func(id string) time.Time { return since[id] }, &counts)
	failed := map[uuid.UUID]error{}
	aborted := ctx.Err() != nil
	if !aborted {
		for _, err := range searched {
			if shouldAbortRead(ctx, err) {
				aborted = true
				break
			}
		}
	}
	if aborted {
		for _, sub := range due {
			if err := searched[sub.RailSubscriptionID]; err != nil {
				failed[sub.ID] = fmt.Errorf("nmi cycle transactions: %w", err)
			} else if ctx.Err() != nil {
				failed[sub.ID] = fmt.Errorf("nmi cycle transactions: %w", ctx.Err())
			}
		}
		return failed, nil
	}
	readonly := (controls.View{DB: database}).Posture(ctx, due[0].MerchantID).ReadOnly()
	for _, sub := range due {
		if ctx.Err() != nil {
			failed[sub.ID] = fmt.Errorf("nmi cycle transactions: %w", ctx.Err())
			return failed, nil
		}
		if err := searched[sub.RailSubscriptionID]; err != nil {
			failed[sub.ID] = fmt.Errorf("nmi cycle transactions: %w", err)
			continue
		}
		windowStart := cycleWindowStart(sub, now)
		var held []nmiint.CycleTransaction
		for _, t := range txns[sub.RailSubscriptionID] {
			if c, ok := nmiint.CycleTransactionOf(t, windowStart); ok {
				held = append(held, c)
			}
		}
		reason := nmiMissReason(sub, snaps[sub.ID], held)
		if reason == missProviderSkipped && !readonly {
			scope := nmiint.CycleScope{OrderIDs: []string{sub.ID.String()}, VaultID: vaults[sub.ID]}
			more, err := client.ReadCycleTransactions(ctx, scope, windowStart)
			if err != nil {
				failed[sub.ID] = fmt.Errorf("nmi cycle transactions: %w", err)
				if shouldAbortRead(ctx, err) {
					return failed, nil
				}
				continue
			}
			for _, txn := range more {
				if c, ok := nmiint.CycleTransactionOf(txn, windowStart); ok {
					held = append(held, c)
				}
			}
			settled, err := settleOffScheduleNMICharge(ctx, database, lc, client, sub, snaps[sub.ID], more, now)
			if err != nil {
				failed[sub.ID] = fmt.Errorf("off-schedule charge: %w", err)
				continue
			}
			if settled {
				continue
			}
			reason = nmiMissReason(sub, snaps[sub.ID], held)
		}
		if err := missCycle(ctx, database, lc, sub, snaps[sub.ID], reason, held, now); err != nil {
			failed[sub.ID] = fmt.Errorf("rebill cycle: %w", err)
		}
	}
	return failed, nil
}

// settleOffScheduleNMICharge applies the same attachment rule as transaction
// history before a vault search can turn a renewal into a missed cycle.
func settleOffScheduleNMICharge(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, client *nmiint.NMIClient, sub *models.Subscription, snap *reconcile.RemoteSnapshot, raw []nmiint.QueryTransaction, now time.Time) (bool, error) {
	charges := map[string]*nmiCharge{}
	var order []string
	for _, txn := range raw {
		id := strings.TrimSpace(txn.TransactionID)
		cycle, ok := nmiint.CycleTransactionOf(txn, cycleWindowStart(sub, now))
		if !ok || !cycle.Approved || cycle.Reversed || id == "" || strings.TrimSpace(txn.SubscriptionID) != "" || qualifyNMITransaction(txn) != nil {
			continue
		}
		txns := normalizeNMITransaction(txn)
		charges[id] = &nmiCharge{raw: txn, txns: txns}
		order = append(order, id)
	}
	if len(order) == 0 {
		return false, nil
	}
	q := database.Gen(ctx)
	if _, _, err := placeNMICharges(ctx, q, client, sub.MerchantID, sub.PspID, charges, order); err != nil {
		return false, err
	}
	var attached []reconcile.RemoteTransaction
	for _, id := range order {
		c := charges[id]
		if c.sub != sub.ID {
			continue
		}
		for _, txn := range c.txns {
			txn.SubscriptionID = sub.RailSubscriptionID
			for _, schedule := range snap.Subscriptions {
				if schedule.RailSubscriptionID == sub.RailSubscriptionID {
					txn.NextBillingAt = schedule.NextBillingAt
					break
				}
			}
			attached = append(attached, txn)
		}
	}
	if len(attached) == 0 {
		return false, nil
	}
	current, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, sub.ID)
	if err != nil {
		return false, err
	}
	evidence := *snap
	evidence.Transactions = append(append([]reconcile.RemoteTransaction(nil), snap.Transactions...), attached...)
	if _, err := reconcile.ConvergeSubscriptionFromSnapshot(ctx, database.Log, database, lc, current, &evidence, now, 0); err != nil {
		return false, err
	}
	return q.RenewalSettled(ctx, gen.RenewalSettledParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DueAt: sub.CurrentPeriodEndsAt.UTC()})
}

// nmiMissReason names why no attempt records the cycle, from what NMI holds
// for it and the read's roster entry for its schedule.
func nmiMissReason(sub *models.Subscription, snap *reconcile.RemoteSnapshot, held []nmiint.CycleTransaction) string {
	for _, txn := range held {
		if txn.Reversed {
			return missProviderReversed
		}
	}
	if len(held) > 0 {
		return missProviderUnrecorded
	}
	var schedule *reconcile.RemoteSubscription
	for i := range snap.Subscriptions {
		if snap.Subscriptions[i].RailSubscriptionID == sub.RailSubscriptionID {
			schedule = &snap.Subscriptions[i]
			break
		}
	}
	if schedule == nil {
		return missScheduleGone
	}
	due := sub.CurrentPeriodEndsAt.UTC()
	if next := schedule.NextBillingAt; next != nil && next.After(due.Add(reconcile.AlignmentSlack(sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt))) {
		return missProviderSkipped
	}
	return missProviderStalled
}

// cycleFallbackLookback bounds cycle queries when a subscription's period
// start is missing or invalid so query.php never scans unbounded history.
const cycleFallbackLookback = 90 * 24 * time.Hour

// cycleWindowStart is the earliest a cycle's own transaction can be: half way
// through its period, so neither the charge that opened it nor one off the
// schedule's date by days passes for the other. Missing bounds fall back to
// cycleFallbackLookback before the period end (or now) instead of reading all
// history.
func cycleWindowStart(sub *models.Subscription, now time.Time) time.Time {
	start, end := sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt
	if start != nil && end != nil && end.After(*start) {
		return start.Add(end.Sub(*start) / 2).UTC()
	}
	if end != nil {
		return end.UTC().Add(-cycleFallbackLookback)
	}
	if !now.IsZero() {
		return now.UTC().Add(-cycleFallbackLookback)
	}
	return time.Time{}
}

// missCycle records the renewal as missed, once (a later read never decides
// it again), and raises its finding with what NMI holds for it. A period
// NMI's schedule skipped is handed to OpenRails' collection in the same
// transaction, unless the merchant is readonly; one skipped while OpenRails
// was not collecting (older than its dunning window) resumes collection on
// the schedule's current renewal (reconcile.ResumeDecision).
func missCycle(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, snap *reconcile.RemoteSnapshot, reason string, held []nmiint.CycleTransaction, now time.Time) error {
	due := sub.CurrentPeriodEndsAt.UTC()
	collect := reason == missProviderSkipped && !(controls.View{DB: database}).Posture(ctx, sub.MerchantID).ReadOnly()
	var resume *reconcile.Decision
	if collect {
		window, err := reconcile.DunningWindowOf(ctx, database, sub)
		if err != nil {
			return err
		}
		if now.Sub(due) > window {
			state, err := reconcile.StateOf(ctx, database, sub)
			if err != nil {
				return err
			}
			d, ok := reconcile.ResumeDecision(state, snap, now)
			if ok {
				d = reconcile.GateCancelCertainty(d, reconcile.EvidenceBundle{Snapshot: snap, EvidenceFloor: reconcile.EvidenceFloorFor(ctx, database, sub.MerchantID)})
				d.DecidedPeriodEnd = sub.CurrentPeriodEndsAt
				resume = &d
			}
			collect = ok
		}
	}
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		decided, err := subscriptionlog.RenewalMissed(ctx, q, sub.MerchantID, sub.ID, due, reason, now, subscriptionlog.By(ctx, ""))
		if err != nil || !decided {
			return err
		}
		renewal := billing.NewRenewalID(billing.SubscriptionID(sub.ID), due)
		evidence, _ := json.Marshal(map[string]any{"subscription_id": sub.ID, "renewal_id": renewal, "period_end": due, "owner": sub.CollectionPolicy, "reason": reason, "collected": collect, "nmi_transactions": held})
		action := fmt.Sprintf("subscription %s was due to rebill at %s and no attempt happened (%s). Check the provider's schedule; the member keeps access until the rebill is resolved.", sub.ID, due.Format(time.RFC3339), reason)
		switch {
		case resume != nil:
			action = fmt.Sprintf("NMI's schedule passed subscription %s's rebill due at %s without charging it while OpenRails was not collecting. OpenRails resumes collection on the schedule's current renewal (%s); check the schedule at NMI.", sub.ID, due.Format(time.RFC3339), resume.Kind)
		case collect:
			action = fmt.Sprintf("NMI's schedule passed subscription %s's rebill due at %s without charging it. OpenRails charges the period now and duns a decline on the merchant's schedule; check the schedule at NMI.", sub.ID, due.Format(time.RFC3339))
		case len(held) > 0:
			action = fmt.Sprintf("NMI holds %d transaction(s) for subscription %s's rebill due at %s that no attempt records (%s; ids in the evidence). OpenRails will not charge this period. Review them at NMI and settle the period there; the member keeps access until then.", len(held), sub.ID, due.Format(time.RFC3339), reason)
		}
		if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: sub.MerchantID, Type: reconcile.FindingRebillMissed, Subject: incidents.RenewalMissed,
			Action: action, Evidence: evidence}, incidents.Item{Key: renewal.String(), Body: evidence}); err != nil || !collect {
			return err
		}
		if resume != nil {
			_, err = reconcile.ApplyDecision(ctx, txdb, lc, sub, *resume, now)
			return err
		}
		_, err = lc.CollectSkippedRenewal(ctx, txdb, sub)
		return err
	})
}
