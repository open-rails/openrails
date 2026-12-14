package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// A verified webhook is only a wake-up signal: the coalesced fetch job probes
// provider truth for one subscription and converges it through the same
// snapshot -> mirror/backfill -> ReprojectAndSync pipeline the Verifier uses.

// SubscriptionConvergence reports one converge pass.
type SubscriptionConvergence struct {
	Outcome    subscriptions.ReprojectOutcome
	Status     models.SubscriptionStatus
	Applied    bool
	Conclusive bool
	Backfilled int
}

// ConvergeSubscriptionFromSnapshot converges one local subscription to fetched
// provider truth: mirror the provider schedule observation, backfill the
// provider's charges (idempotent by transaction id), materialize the provider
// customer id, then project lifecycle state via lc.ReprojectAndSync.
// Repeat calls against the same truth are no-ops. Must run merchant-scoped.
func ConvergeSubscriptionFromSnapshot(ctx context.Context, logger *slog.Logger, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, snap *RemoteSnapshot, now time.Time, dunningWindow time.Duration) (SubscriptionConvergence, error) {
	var floor time.Time
	if database != nil && sub != nil {
		floor = EvidenceFloorFor(ctx, database, sub.MerchantID)
	}
	return convergeSubscriptionFromSnapshotLookback(ctx, logger, database, lc, sub, snap, now, dunningWindow, defaultBackfillLookback, floor)
}

// convergeSubscriptionFromSnapshotLookback is the core with a backfill
// lookback and explicit evidence staleness floor.
func convergeSubscriptionFromSnapshotLookback(ctx context.Context, _ *slog.Logger, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, snap *RemoteSnapshot, now time.Time, _ time.Duration, lookback time.Duration, floor time.Time) (SubscriptionConvergence, error) {
	out := SubscriptionConvergence{}
	if database == nil || lc == nil || sub == nil || snap == nil {
		return out, fmt.Errorf("converge subscription: db, lifecycle, subscription and snapshot are required")
	}

	beforeStatus := sub.Status
	remoteSub := matchingRemoteSubscription(sub, snap)
	obsAt := snap.FetchedAt.UTC()
	if obsAt.IsZero() {
		obsAt = now.UTC()
	}

	// 1. Mirror provider schedule observations into billing.provider_schedules
	// and billing.provider_schedule_observations before derivation.
	if err := mirrorSnapshotForSubscription(ctx, database, sub, snap, remoteSub, obsAt); err != nil {
		return out, fmt.Errorf("converge subscription %s: mirror schedule: %w", sub.ID, err)
	}

	// 2. Mirror money truth unconditionally: every fetched charge event for
	// this subscription is imported idempotently (by transaction id), with
	// HistoryOnly set when the provider schedule is confirmed dead or paused.
	txns := snapshotChargesFor(sub, snap)
	remoteDead := (remoteSub != nil && (remoteSub.Status == SubscriptionStatusCanceled || remoteSub.Status == SubscriptionStatusExpired)) ||
		(remoteSub == nil && snap.Coverage.SubscriptionsExhaustive)
	if remoteDead || snapshotSchedulePaused(sub, snap) {
		for i := range txns {
			txns[i].HistoryOnly = true
		}
	}
	backfilled, err := backfillSubscriptionPayments(ctx, database, sub, txns, now, lookback)
	var unplaced *UnresolvedReceiptError
	if err != nil && !errors.As(err, &unplaced) {
		return out, fmt.Errorf("converge subscription %s: backfill: %w", sub.ID, err)
	}
	out.Backfilled = backfilled
	if err := recordScheduleAttempts(ctx, database.Gen(ctx), sub, txns); err != nil {
		return out, fmt.Errorf("converge subscription %s: record schedule attempts: %w", sub.ID, err)
	}
	if remoteSub != nil && remoteSub.CustomerID != "" && rails.HasRemoteCustomer(sub.Rail) {
		if err := payments.LinkPSPCustomer(ctx, database, sub.CustomerID, sub.PspID, remoteSub.CustomerID, now); err != nil {
			return out, fmt.Errorf("converge subscription %s: materialize rail_customer: %w", sub.ID, err)
		}
	}

	// 3. Project lifecycle state, dunning, outbound intents, notices, and
	// incidents in a single canonical ReprojectAndSync pass.
	opts := subscriptions.ReprojectOptions{
		CheckAccess:    true,
		IgnorePSPStale: !snap.FetchedAt.IsZero(),
	}
	if !snap.FetchedAt.IsZero() {
		pr := &subscriptionderive.ProviderReadPayload{
			ReadAt:                 snap.FetchedAt.UTC(),
			HasTransactionCoverage: snap.Capabilities.Transactions,
			TransactionWindowSince: utcTimePtr(snap.Coverage.TransactionWindowSince),
		}
		if remoteSub != nil && remoteSub.StartedAt != nil && !remoteSub.StartedAt.IsZero() && !remoteSub.StartedAt.After(now) {
			s := remoteSub.StartedAt.UTC()
			pr.StartedAt = &s
		}
		opts.ProviderRead = pr
	}
	if !floor.IsZero() {
		mc, mcErr := subscriptionderive.LoadMerchantContext(ctx, database.Gen(ctx), sub.MerchantID, now)
		if mcErr != nil {
			return out, fmt.Errorf("converge subscription %s: load merchant context: %w", sub.ID, mcErr)
		}
		mc.Policy = subscriptionderive.LoadDunningPolicy(ctx, database)
		mc.Controls.EvidenceFloor = floor.UTC()
		opts.MerchantContext = mc
	}

	res, err := lc.ReprojectAndSync(ctx, database, sub.ID, now, opts)
	if err != nil {
		return out, fmt.Errorf("converge subscription %s: %w", sub.ID, err)
	}
	if res.After != nil {
		*sub = *res.After
	}
	out.Outcome = res
	out.Status = sub.Status
	out.Applied = res.Changed
	out.Conclusive = res.Conclusive

	// 4. Post-projection operational actions driven by derived state.
	scheduleActive := snapshotScheduleActive(sub, snap)
	if err := refundChargesAfterCancel(ctx, database, sub, txns, now, scheduleActive); err != nil {
		return out, fmt.Errorf("converge subscription %s: charges after cancel: %w", sub.ID, err)
	}
	if beforeStatus == models.StatusEnded && sub.Status == models.StatusEnded && snapshotSchedulePaused(sub, snap) {
		if _, err := StagePausedEndedNMICancel(ctx, database, sub, now); err != nil {
			return out, fmt.Errorf("converge subscription %s: stage paused ended cancel: %w", sub.ID, err)
		}
	}
	return out, nil
}

func matchingRemoteSubscription(sub *models.Subscription, snap *RemoteSnapshot) *RemoteSubscription {
	if sub == nil || snap == nil || sub.RailSubscriptionID == "" {
		return nil
	}
	for i := range snap.Subscriptions {
		if rails.SameSubscription(string(sub.Rail), snap.Subscriptions[i].RailSubscriptionID, sub.RailSubscriptionID) {
			return &snap.Subscriptions[i]
		}
	}
	return nil
}

func mirrorSnapshotForSubscription(ctx context.Context, database *db.DB, sub *models.Subscription, snap *RemoteSnapshot, remoteSub *RemoteSubscription, obsAt time.Time) error {
	if !IsMirrorableSubscription(sub) || sub.PspID == uuid.Nil {
		return nil
	}
	q := database.Gen(ctx)
	if remoteSub != nil {
		return MirrorProviderSchedule(ctx, q, sub.MerchantID, sub.PspID, snap.Provider, *remoteSub, obsAt, ObservationSourceProbe, nil)
	}
	if !snap.Coverage.SubscriptionsExhaustive {
		return nil
	}
	switch sub.Rail {
	case models.RailNMI:
		return MarkProviderScheduleCanceled(ctx, q, sub.MerchantID, sub.PspID, sub.Rail, sub.RailSubscriptionID, "deleted", nil, nil, obsAt, ObservationSourceProbe)
	case models.RailStripe, models.RailCCBill:
		if err := MarkProviderScheduleAbsent(ctx, q, sub.MerchantID, sub.PspID, sub.Rail, sub.RailSubscriptionID, obsAt, ObservationSourceProbe); err != nil {
			return err
		}
		return subscriptionlog.RecordScheduleObservation(ctx, q, subscriptionlog.ScheduleObservationParams{
			MerchantID:         sub.MerchantID,
			PspID:              sub.PspID,
			Rail:               string(sub.Rail),
			RailSubscriptionID: sub.RailSubscriptionID,
			Status:             string(ProviderScheduleAbsent),
			ObservedAt:         obsAt.UTC(),
			ObservationSource:  string(ObservationSourceRoster),
			ExhaustiveRoster:   true,
		})
	default:
		return nil
	}
}

// defaultBackfillLookback bounds how old a provider charge may be and still be
// imported.
const defaultBackfillLookback = 3 * 365 * 24 * time.Hour

// snapshotChargesFor returns ALL of the snapshot's charge events for one
// subscription (successes and declines) — the money-truth mirror set.
func snapshotChargesFor(sub *models.Subscription, snap *RemoteSnapshot) []RemoteTransaction {
	if sub.RailSubscriptionID == "" {
		return nil
	}
	var txns []RemoteTransaction
	for i := range snap.Transactions {
		if rails.SameSubscription(string(sub.Rail), snap.Transactions[i].SubscriptionID, sub.RailSubscriptionID) {
			txns = append(txns, snap.Transactions[i])
		}
	}
	return txns
}

// snapshotScheduleActive reports whether snap states that sub's provider
// schedule is still billing (true) or stopped (false); nil when snap states no
// status for it.
func snapshotScheduleActive(sub *models.Subscription, snap *RemoteSnapshot) *bool {
	if sub == nil || snap == nil || sub.RailSubscriptionID == "" {
		return nil
	}
	for i := range snap.Subscriptions {
		rs := snap.Subscriptions[i]
		if !rails.SameSubscription(string(sub.Rail), rs.RailSubscriptionID, sub.RailSubscriptionID) {
			continue
		}
		if rs.Paused {
			return nil
		}
		switch rs.Status {
		case SubscriptionStatusActive, SubscriptionStatusPastDue:
			active := true
			return &active
		case SubscriptionStatusCanceled, SubscriptionStatusExpired:
			active := false
			return &active
		}
	}
	return nil
}

// snapshotSchedulePaused reports whether snap's record for sub states that the
// provider holds its recurring schedule paused.
func snapshotSchedulePaused(sub *models.Subscription, snap *RemoteSnapshot) bool {
	if sub == nil || snap == nil || sub.RailSubscriptionID == "" {
		return false
	}
	for i := range snap.Subscriptions {
		if rails.SameSubscription(string(sub.Rail), snap.Subscriptions[i].RailSubscriptionID, sub.RailSubscriptionID) {
			return snap.Subscriptions[i].Paused
		}
	}
	return false
}

// refundChargesAfterCancel raises the refund of each mirrored provider
// charge that landed after sub was canceled for good (a provider stop that
// has not taken effect, or a member's cancel the provider ignored), and
// makes sure a member's schedule is stopped. Nothing is refunded
// automatically: a person decides each (refund_charge). Idempotent per charge.
func refundChargesAfterCancel(ctx context.Context, database *db.DB, sub *models.Subscription, txns []RemoteTransaction, now time.Time, scheduleActive *bool) error {
	endReason := ""
	if sub.EndReason != nil {
		endReason = string(*sub.EndReason)
	}
	charged := false
	for _, t := range txns {
		if !t.Success || !chargeAttempt(t.Type) || t.TransactionID == "" || !chargedAfterCancel(string(sub.Status), sub.CancelAtPeriodEnd, endReason, sub.StartedAt, sub.CanceledAt, sub.EndedAt, t.OccurredAt, now) {
			continue
		}
		if err := raiseRefundAfterCancel(ctx, database, sub, t.TransactionID, now, scheduleActive); err != nil {
			return err
		}
		charged = true
	}
	if sub.Status == models.StatusEnded || sub.CancelAtPeriodEnd {
		if err := RaiseRefundsAfterCancel(ctx, database, sub, now, scheduleActive); err != nil {
			return err
		}
	}
	if !charged {
		return nil
	}
	return StopMemberCanceled(ctx, database, sub, now)
}
