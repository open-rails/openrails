// Package subscriptionlog is the sole write-gateway for billing.subscriptions.
// Every state-bearing mutation runs under writeLocked (atomic transaction,
// row lock, query, and Changed) so the change log (status, price and card
// changes), pending import end cleanup, verification queueing, stored-card
// checks, MRR facts and cancel decisions (mrrhistory), revenue schedule ends
// (servicelog), host events, and open renewal voiding/repointing stay
// synchronized. Explicitly non-lifecycle metadata and hard-purge methods
// (AcceptTerms, SetRailState, SetCCBillSubacc,
// SetSolanaState, MarkCCBillSignupRead, PurgeMerchant) live here too with
// their side-effect contracts documented; a merchant archive restore copies
// rows as archived and calls none of it.
package subscriptionlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/servicelog"
)

// Attribution is who changed a subscription and the decision that did.
type Attribution struct {
	history.Attribution
	// Decision names the change on its history rows; an insert's is created.
	Decision string
	// ProviderEnd is a cancel its provider decided: a read's or notice's end
	// (subscriptions.WithProviderRead), not OpenRails' dunning or a person's.
	ProviderEnd bool
	// PriceMigrationID is the migration whose move a price change is.
	PriceMigrationID *uuid.UUID
	// CancelReason is a staff member's or the system's reason for a cancel
	// the write decides, kept on its cancel decision.
	CancelReason string
	// Held is the provider cancel notice a write to unverified holds for the
	// provider's read, kept on its status row.
	Held *HeldNotice
	// FromDunningState is the subscription's derived dunning_state before the
	// write, supplied when the caller already mutated or settled the renewal
	// invoice before writing billing.subscriptions.
	FromDunningState string
}

// HeldNotice is what a held provider cancel notice stated: the end reason
// it would have decided and its detail.
type HeldNotice struct{ EndReason, Reason string }

// By is the context's attribution with decision.
func By(ctx context.Context, decision string) Attribution {
	by := Attribution{Attribution: history.FromContext(ctx), Decision: decision}
	if id, ok := ctx.Value(priceMigrationKey{}).(uuid.UUID); ok {
		by.PriceMigrationID = &id
	}
	if held, ok := ctx.Value(heldNoticeKey{}).(HeldNotice); ok {
		by.Held = &held
	}
	return by
}

type heldNoticeKey struct{}

// WithHeldNotice names the provider cancel notice the writes under ctx hold.
func WithHeldNotice(ctx context.Context, held HeldNotice) context.Context {
	return context.WithValue(ctx, heldNoticeKey{}, held)
}

type priceMigrationKey struct{}

// WithPriceMigration names the price migration whose move the writes under
// ctx make: their price changes are its applied moves.
func WithPriceMigration(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, priceMigrationKey{}, id)
}

// UnverifiedChannel prefixes the per-schema channel a subscription becoming
// unverified is announced on, "<merchant>:<psp>".
const UnverifiedChannel = "openrails_unverified:"

// writeLocked locks the rows ids name, runs write (a statement returning the
// rows it wrote, RETURNING *), and records each row's change against its image
// before; a row ids did not name is an insert. All in one transaction.
func writeLocked(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID, by Attribution,
	write func(q *gen.Queries) ([]gen.BillingSubscription, error)) ([]gen.BillingSubscription, error) {
	return writeLockedWithFacts(ctx, q, merchantID, ids, by, write, nil)
}

type factEmitter func(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, occurredAt time.Time, by Attribution) error

func writeLockedWithFacts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID, by Attribution,
	write func(q *gen.Queries) ([]gen.BillingSubscription, error),
	emit factEmitter) (rows []gen.BillingSubscription, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		before := map[uuid.UUID]gen.BillingSubscription{}
		if len(ids) > 0 {
			locked, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: merchantID, Ids: sortedUnique(ids)})
			if err != nil {
				return fmt.Errorf("lock subscriptions: %w", err)
			}
			for _, s := range locked {
				before[s.ID] = s
			}
		}
		if rows, err = write(q); err != nil {
			return err
		}
		loopCtx := ctx
		var flushMRR func(context.Context, *gen.Queries, uuid.UUID) error
		if len(rows) > 1 {
			loopCtx, flushMRR = mrrhistory.WithDeferredRebuild(ctx)
		}
		for i := range rows {
			var old *gen.BillingSubscription
			if s, ok := before[rows[i].ID]; ok {
				old = &s
			}
			if err := changedWithFacts(loopCtx, q, old, &rows[i], by, emit); err != nil {
				return err
			}
		}
		if flushMRR != nil {
			if err := flushMRR(ctx, q, merchantID); err != nil {
				return err
			}
		}
		return nil
	})
	return rows, err
}

// Changed records what one write changed: old is the row before it, nil for
// an insert; s is the row it wrote.
func Changed(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, by Attribution) error {
	return changedWithFacts(ctx, q, old, s, by, nil)
}

func changedWithFacts(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, by Attribution, emit factEmitter) error {
	if old == nil || primaryItemFieldsDiffer(old, s) {
		if err := syncPrimaryItem(ctx, q, s); err != nil {
			return err
		}
	}
	fromDunning, err := preImageDunningState(ctx, q, old, by.FromDunningState)
	if err != nil {
		return err
	}
	toDunning, err := deriveDunningState(ctx, q, s)
	if err != nil {
		return err
	}
	occurredAt := s.UpdatedAt.UTC().Truncate(time.Microsecond)
	if old != nil {
		lastAt, err := q.LatestSubscriptionChangeTime(ctx, gen.LatestSubscriptionChangeTimeParams{
			MerchantID:     s.MerchantID,
			SubscriptionID: s.ID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read latest change time of %s: %w", s.ID, err)
		}
		if err == nil && occurredAt.Before(lastAt.UTC().Truncate(time.Microsecond)) {
			occurredAt = lastAt.UTC().Truncate(time.Microsecond)
		}
	}
	if err := statusTransition(ctx, q, old, s, fromDunning, toDunning, occurredAt, by); err != nil {
		return err
	}
	if err := billingChanges(ctx, q, old, s, occurredAt, by); err != nil {
		return err
	}
	if !shouldSkipFactDualEmit(ctx) {
		if emit != nil {
			if err := emit(ctx, q, old, s, occurredAt, by); err != nil {
				return err
			}
		} else if old == nil {
			if err := emitOpeningFacts(ctx, q, s, by, "checkout"); err != nil {
				return err
			}
		}
	}
	if err := clearUnverifiedRiskIfOpen(ctx, q, old, s, occurredAt, by); err != nil {
		return err
	}
	if err := dropPendingImportEnd(ctx, q, old, s, by); err != nil {
		return err
	}
	if old == nil || old.Status != s.Status || old.CancelAtPeriodEnd != s.CancelAtPeriodEnd ||
		!sameTime(old.CurrentPeriodEndsAt, s.CurrentPeriodEndsAt) || !sameTime(old.DeletedAt, s.DeletedAt) {
		if err := verification(ctx, q, old, s, by); err != nil {
			return err
		}
	}
	if err := storedCardCheck(ctx, q, old, s); err != nil {
		return err
	}
	if old == nil {
		if err := landed(ctx, q, s); err != nil {
			return err
		}
	}
	if old == nil || mrrFactsDiffer(old, s) {
		if err := mrrhistory.RebuildCustomerMRR(ctx, q, s.MerchantID, s.CustomerID); err != nil {
			return err
		}
	}
	if err := recordHostEvents(ctx, q, old, s, fromDunning, toDunning, by.Decision); err != nil {
		return err
	}
	if err := raiseRenewalAfterRefund(ctx, q, old, s, by.Decision); err != nil {
		return err
	}
	if old == nil {
		return nil
	}
	if !sameTime(old.EndedAt, s.EndedAt) || !sameText(old.EndReason, s.EndReason) {
		if err := servicelog.EndSubscription(ctx, q, *s); err != nil {
			return err
		}
	}
	if old.Status != s.Status || old.CancelAtPeriodEnd != s.CancelAtPeriodEnd || !sameTime(old.DeletedAt, s.DeletedAt) {
		if err := voidEndedRenewals(ctx, q, *s, s.UpdatedAt.UTC()); err != nil {
			return err
		}
	}
	return repointRenewals(ctx, q, *old, *s)
}

// RecordDunningPhaseChange records a pure dunning-phase transition on a
// past_due subscription whose case changed on billing.invoices without a
// billing.subscriptions row write (for example retrying <-> awaiting_method,
// retrying <-> issuer_deferred, or resumed_backlog -> retrying). Call inside
// the same transaction as SaveDunningCase so subscription_changes and
// host_events stay synchronized.
func RecordDunningPhaseChange(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription, fromDunning, toDunning models.DunningState, at time.Time, by Attribution) error {
	if s == nil || s.DeletedAt != nil || s.Status != string(models.StatusPastDue) || fromDunning == toDunning {
		return nil
	}
	if at.IsZero() {
		at = s.UpdatedAt
	}
	p := change(s, "status", by)
	p.OccurredAt = at
	status := s.Status
	p.FromStatus, p.ToStatus = &status, &status
	p.FromDunningState, p.ToDunningState = text(string(fromDunning)), text(string(toDunning))
	p.FromCurrentPeriodEndsAt, p.ToCurrentPeriodEndsAt = s.CurrentPeriodEndsAt, s.CurrentPeriodEndsAt
	if err := q.InsertSubscriptionChange(ctx, p); err != nil {
		return fmt.Errorf("record dunning phase change of %s: %w", s.ID, err)
	}
	dedupeKey := fmt.Sprintf("subscription.updated:%s:%d:dunning:%s:%s:%s", s.ID, s.RowVersion, fromDunning, toDunning, at.UTC().Format(time.RFC3339Nano))
	return record(ctx, q, s, s, text(string(toDunning)), billing.HostEventSubscriptionUpdated, dedupeKey, at.UTC(), s.EndedAt)
}

func preImageDunningState(ctx context.Context, q *gen.Queries, old *gen.BillingSubscription, hint string) (*string, error) {
	if old == nil || old.Status != string(models.StatusPastDue) {
		return nil, nil
	}
	if hint != "" {
		return text(hint), nil
	}
	return deriveDunningState(ctx, q, old)
}

func deriveDunningState(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription) (*string, error) {
	if s == nil || s.Status != string(models.StatusPastDue) {
		return nil, nil
	}
	var c collection.Case
	var hasCase bool
	if s.CurrentPeriodEndsAt != nil && (s.CollectionPolicy == string(models.CollectionPolicyEngine) || s.CollectionPolicy == string(models.CollectionPolicyNMISchedule)) {
		inv, err := q.GetSubscriptionCaseAt(ctx, gen.GetSubscriptionCaseAtParams{
			MerchantID:      s.MerchantID,
			SubscriptionID:  s.ID,
			CollectionOwner: s.CollectionPolicy,
			DueAt:           s.CurrentPeriodEndsAt.UTC(),
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("derive dunning state of %s: %w", s.ID, err)
		}
		if err == nil {
			c, hasCase = collection.CaseOf(inv)
		}
	}
	ds := collection.DeriveDunningState(models.SubscriptionStatus(s.Status), models.CollectionPolicy(s.CollectionPolicy), c, hasCase)
	return text(string(ds)), nil
}

// statusTransition records a status, dunning_state, period-end cancel, end_reason,
// cancel episode decision/amendment/reversal, paid-period change, insert, or
// held provider cancel notice.
func statusTransition(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, fromDunning, toDunning *string, occurredAt time.Time, by Attribution) error {
	cancelAction, cancelEndReason, toCanceledAt, toEndedAt, cancelReason, err := cancelTransition(ctx, q, old, s, by)
	if err != nil {
		return err
	}
	p := change(s, "status", by)
	p.OccurredAt = occurredAt
	p.ToStatus, p.ToDunningState, p.EndReason, p.ToCurrentPeriodEndsAt = &s.Status, toDunning, s.EndReason, s.CurrentPeriodEndsAt
	p.CancelAction, p.ToCanceledAt, p.ToEndedAt = cancelAction, toCanceledAt, toEndedAt
	if cancelAction != nil {
		p.EndReason = cancelEndReason
		if cancelReason != nil {
			p.Reason = cancelReason
		}
	}
	switch {
	case old == nil:
		p.Decision = text("created")
	case old.Status != s.Status || !sameText(fromDunning, toDunning) || old.CancelAtPeriodEnd != s.CancelAtPeriodEnd ||
		!sameText(old.EndReason, s.EndReason) || !sameTime(old.CurrentPeriodEndsAt, s.CurrentPeriodEndsAt) || cancelAction != nil:
		p.FromStatus, p.FromDunningState, p.FromCurrentPeriodEndsAt = &old.Status, fromDunning, old.CurrentPeriodEndsAt
		if by.Held != nil && by.Held.EndReason != "" && cancelAction == nil {
			p.EndReason, p.Reason = text(by.Held.EndReason), text(by.Held.Reason)
		}
	case by.Held != nil && by.Held.EndReason != "":
		p.FromStatus, p.FromDunningState, p.FromCurrentPeriodEndsAt = &old.Status, fromDunning, old.CurrentPeriodEndsAt
		p.EndReason, p.Reason = text(by.Held.EndReason), text(by.Held.Reason)
	default:
		return nil
	}
	if err := q.InsertSubscriptionChange(ctx, p); err != nil {
		return fmt.Errorf("record status transition of %s: %w", s.ID, err)
	}
	return nil
}

func cancelTransition(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, by Attribution) (action, endReason *string, decidedAt, endsAt *time.Time, reason *string, err error) {
	canceled := (s.Status == "ended" || s.CancelAtPeriodEnd) && s.DeletedAt == nil
	wasCanceled := old != nil && (old.Status == "ended" || old.CancelAtPeriodEnd)
	if !canceled && !wasCanceled {
		return nil, nil, nil, nil, nil, nil
	}
	var prev *gen.LatestCancelChangeRow
	if old != nil {
		row, lerr := q.LatestCancelChange(ctx, gen.LatestCancelChangeParams{
			MerchantID:     s.MerchantID,
			SubscriptionID: s.ID,
		})
		if lerr != nil && !errors.Is(lerr, pgx.ErrNoRows) {
			return nil, nil, nil, nil, nil, fmt.Errorf("read latest cancel of %s: %w", s.ID, lerr)
		}
		if lerr == nil {
			prev = &row
		}
	}
	open := prev != nil && prev.CancelAction != nil && *prev.CancelAction != "reversed"
	switch {
	case canceled && !open:
		a := "decided"
		er, dec, end, rsn := cancelDecisionFields(s, s.UpdatedAt, by.CancelReason, nil)
		return &a, er, dec, end, rsn, nil
	case canceled:
		base := s.UpdatedAt
		if prev.ToCanceledAt != nil {
			base = *prev.ToCanceledAt
		}
		er, dec, end, rsn := cancelDecisionFields(s, base, by.CancelReason, prev.Reason)
		if sameText(er, prev.EndReason) && sameTime(dec, prev.ToCanceledAt) && sameTime(end, prev.ToEndedAt) && sameText(rsn, prev.Reason) {
			return nil, nil, nil, nil, nil, nil
		}
		a := "amended"
		return &a, er, dec, end, rsn, nil
	case open && s.DeletedAt == nil:
		a := "reversed"
		return &a, nil, nil, nil, nil, nil
	}
	return nil, nil, nil, nil, nil, nil
}

func cancelDecisionFields(s *gen.BillingSubscription, base time.Time, cancelReason string, prevReason *string) (endReason *string, decidedAt, endsAt *time.Time, reason *string) {
	er := "unknown"
	if s.EndReason != nil {
		er = *s.EndReason
	}
	end := s.EndedAt
	if end == nil && s.CancelAtPeriodEnd {
		end = s.CurrentPeriodEndsAt
	}
	at := base
	if s.CanceledAt != nil {
		at = *s.CanceledAt
	}
	if end != nil && end.Before(at) {
		at = *end
	}
	atTrunc := at.UTC().Truncate(time.Microsecond)
	var endTrunc *time.Time
	if end != nil {
		t := end.UTC().Truncate(time.Microsecond)
		endTrunc = &t
	}
	rsn := text(cancelReason)
	if rsn == nil {
		rsn = prevReason
	}
	return &er, &atTrunc, endTrunc, rsn
}

// clearUnverifiedRiskIfOpen records a risk=NULL row in subscription_changes
// when a conclusive lifecycle write settles an active subscription whose latest
// risk state was 'unverified'.
func clearUnverifiedRiskIfOpen(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, occurredAt time.Time, by Attribution) error {
	if old == nil || s.DeletedAt != nil || s.Status != string(models.StatusActive) || s.CancelAtPeriodEnd {
		return nil
	}
	if old.Status == s.Status && old.CancelAtPeriodEnd == s.CancelAtPeriodEnd && sameTime(old.CurrentPeriodEndsAt, s.CurrentPeriodEndsAt) {
		return nil
	}
	switch by.Decision {
	case "renewal_overdue", "dunning_stale", "notice_disputed", "terminal_held":
		return nil
	}
	latest, err := q.LatestSubscriptionRiskState(ctx, gen.LatestSubscriptionRiskStateParams{
		MerchantID:     s.MerchantID,
		SubscriptionID: s.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read latest risk state of %s: %w", s.ID, err)
	}
	if latest.Kind == "risk" && latest.RiskReason != nil && *latest.RiskReason == "unverified" {
		p := change(s, "risk", by)
		p.OccurredAt = occurredAt
		p.RiskReason = nil
		if err := q.InsertSubscriptionChange(ctx, p); err != nil {
			return fmt.Errorf("clear unverified risk of %s: %w", s.ID, err)
		}
	}
	return nil
}

func mrrFactsDiffer(o, n *gen.BillingSubscription) bool {
	return o.Status != n.Status || o.CancelAtPeriodEnd != n.CancelAtPeriodEnd ||
		!sameID(o.PriceID, n.PriceID) || o.ProductID != n.ProductID || !sameInt(o.Quantity, n.Quantity) ||
		!sameTime(o.StartedAt, n.StartedAt) || !sameTime(o.EndedAt, n.EndedAt) ||
		!sameTime(o.CurrentPeriodStartsAt, n.CurrentPeriodStartsAt) || !sameTime(o.CurrentPeriodEndsAt, n.CurrentPeriodEndsAt) ||
		!sameTime(o.DeletedAt, n.DeletedAt) || !sameText(o.EndReason, n.EndReason) || !sameTime(o.CanceledAt, n.CanceledAt) ||
		(o.ProviderReadAt == nil && n.ProviderReadAt != nil && n.Status == string(models.StatusEnded))
}

// billingChanges records a change of the subscription's price or primary seat
// count, and of its own card.
func billingChanges(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, occurredAt time.Time, by Attribution) error {
	if old == nil {
		return nil
	}
	oldQty, newQty := int32(1), int32(1)
	if old.Quantity != nil && *old.Quantity > 0 {
		oldQty = *old.Quantity
	}
	if s.Quantity != nil && *s.Quantity > 0 {
		newQty = *s.Quantity
	}
	if s.PriceID != nil && (!sameID(old.PriceID, s.PriceID) || oldQty != newQty) {
		p := change(s, "price", by)
		p.OccurredAt = occurredAt
		p.FromPriceID, p.ToPriceID, p.PriceMigrationID = old.PriceID, s.PriceID, by.PriceMigrationID
		if oldQty != newQty || old.Quantity != nil || s.Quantity != nil {
			p.FromQuantity, p.ToQuantity = &oldQty, &newQty
		}
		if err := q.InsertSubscriptionChange(ctx, p); err != nil {
			return fmt.Errorf("record price change of %s: %w", s.ID, err)
		}
	}
	if !sameID(old.PaymentMethodID, s.PaymentMethodID) {
		p := change(s, "card_selection", by)
		p.OccurredAt = occurredAt
		p.FromPaymentMethodID, p.ToPaymentMethodID = old.PaymentMethodID, s.PaymentMethodID
		if err := q.InsertSubscriptionChange(ctx, p); err != nil {
			return fmt.Errorf("record card selection of %s: %w", s.ID, err)
		}
	}
	return nil
}

// change is a change of kind that the write of s made, dated by its writer.
func change(s *gen.BillingSubscription, kind string, by Attribution) gen.InsertSubscriptionChangeParams {
	return gen.InsertSubscriptionChangeParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, Kind: kind, OccurredAt: s.UpdatedAt,
		Decision: text(by.Decision), Origin: text(by.Origin), Actor: text(by.Actor), Executor: text(by.Executor), OperationID: by.OperationID}
}

// dropPendingImportEnd drops the end a book left pending on a subscription
// once a cancel that says why decides it (a chargeback, a refund, a staff or
// member cancel, dunning): the book's end is the weakest evidence. An end that
// shows the book's own reason, read from the pending end, keeps it
// for claimAndAppendPendingImportEnd to record as an import fact.
func dropPendingImportEnd(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, by Attribution) error {
	if old == nil || by.ProviderEnd || (s.Status != "ended" && !s.CancelAtPeriodEnd) || s.EndReason == nil || !models.EndReason(*s.EndReason).Reasoned() {
		return nil
	}
	if old.Status == s.Status && old.CancelAtPeriodEnd == s.CancelAtPeriodEnd && sameText(old.EndReason, s.EndReason) {
		return nil
	}
	ends, err := q.ListPendingImportEnds(ctx, gen.ListPendingImportEndsParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	if err != nil {
		return fmt.Errorf("list pending import ends of %s: %w", s.ID, err)
	}
	for _, raw := range ends {
		var e struct {
			EndReason string `json:"end_reason"`
		}
		if err := json.Unmarshal(raw, &e); err != nil {
			return fmt.Errorf("decode pending import end of %s: %w", s.ID, err)
		}
		if e.EndReason == *s.EndReason {
			return nil
		}
	}
	if err := q.DropPendingImportEnd(ctx, gen.DropPendingImportEndParams{MerchantID: s.MerchantID, SubscriptionID: s.ID}); err != nil {
		return fmt.Errorf("drop the pending import end of %s: %w", s.ID, err)
	}
	return nil
}

// verification queues a verification read when a live unread provider-billed
// subscription lands, and clears queued verification reads once a conclusive
// lifecycle write settles, ends, or soft-deletes the subscription.
func verification(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, by Attribution) error {
	if s.Status == string(models.StatusEnded) || s.DeletedAt != nil {
		return q.ForgetSubscriptionUnverified(ctx, gen.ForgetSubscriptionUnverifiedParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	}
	if old == nil {
		if s.CollectionPolicy != string(models.CollectionPolicyEngine) && s.ProviderReadAt == nil {
			_, err := QueueVerification(ctx, q, s.MerchantID, s.ID, s.PspID, s.UpdatedAt)
			return err
		}
		return nil
	}
	switch by.Decision {
	case "renewal_overdue", "dunning_stale", "notice_disputed", "terminal_held":
		return nil
	}
	return q.ForgetSubscriptionUnverified(ctx, gen.ForgetSubscriptionUnverifiedParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
}

// QueueVerification queues a verification read in billing.psp_reads and
// announces a newly queued read on UnverifiedChannel. Reports whether the
// 'unverified' reason was newly added.
func QueueVerification(ctx context.Context, q *gen.Queries, merchantID, subscriptionID, pspID uuid.UUID, at time.Time) (bool, error) {
	n, err := q.TrackSubscriptionUnverified(ctx, gen.TrackSubscriptionUnverifiedParams{
		MerchantID:     merchantID,
		SubscriptionID: subscriptionID,
		UnverifiedAt:   at,
	})
	if err != nil || n == 0 {
		return false, err
	}
	if err := db.Notify(ctx, q, UnverifiedChannel, merchantID.String()+":"+pspID.String()); err != nil {
		return false, err
	}
	return true, nil
}

// storedCardCheck makes the card a live subscription renews on due for a
// check when its renewal, status, card or deletion changed.
func storedCardCheck(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription) error {
	if s.DeletedAt != nil || s.CurrentPeriodEndsAt == nil || s.CancelAtPeriodEnd || (s.Status != "active" && s.Status != "past_due") {
		return nil
	}
	if old != nil && sameTime(old.CurrentPeriodEndsAt, s.CurrentPeriodEndsAt) && old.Status == s.Status &&
		old.CancelAtPeriodEnd == s.CancelAtPeriodEnd &&
		sameID(old.PaymentMethodID, s.PaymentMethodID) && sameTime(old.DeletedAt, s.DeletedAt) {
		return nil
	}
	card, err := Card(ctx, q, *s)
	if err != nil || card == nil {
		return err
	}
	return q.MarkStoredCardCheck(ctx, gen.MarkStoredCardCheckParams{MerchantID: s.MerchantID, PaymentMethodID: *card, Custodians: custodians.KindsAskingForUpdates()})
}

// Card is the card a subscription renews on: its own, else, a priced card
// subscription on NMI or Stripe, its customer's default card.
func Card(ctx context.Context, q *gen.Queries, s gen.BillingSubscription) (*uuid.UUID, error) {
	if s.PaymentMethodID != nil {
		return s.PaymentMethodID, nil
	}
	if s.PriceID == nil || (s.Rail != "nmi" && s.Rail != "stripe") || (s.CollectionPolicy != "engine" && s.CollectionPolicy != "nmi_schedule") {
		return nil, nil
	}
	card, err := q.GetSubscriptionDefaultCard(ctx, gen.GetSubscriptionDefaultCardParams{MerchantID: s.MerchantID, CustomerID: s.CustomerID})
	if db.IsNotFound(err) {
		return nil, nil
	}
	return card, err
}

// landed places a provider subscription that landed: its orphan records
// clear and the events kept for it apply (blocks.Landed).
func landed(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription) error {
	if s.RailSubscriptionKey == nil || s.DeletedAt != nil {
		return nil
	}
	return blocks.Landed(ctx, q, s.MerchantID, s.PspID, *s.RailSubscriptionKey)
}

func text(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func sameText(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameInt(a, b *int32) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func primaryItemFieldsDiffer(o, n *gen.BillingSubscription) bool {
	return o.ProductID != n.ProductID ||
		!sameID(o.PriceID, n.PriceID) ||
		!sameText(o.TierGroup, n.TierGroup) ||
		!sameInt(o.Quantity, n.Quantity) ||
		!sameInt(o.AccessDurationHoursSnapshot, n.AccessDurationHoursSnapshot) ||
		o.ProviderAccessDefaultSnapshot != n.ProviderAccessDefaultSnapshot ||
		!sameID(o.PendingPriceID, n.PendingPriceID) ||
		!sameInt(o.PendingQuantity, n.PendingQuantity) ||
		!sameTime(o.PendingEffectiveAt, n.PendingEffectiveAt) ||
		!sameTime(o.PendingAt, n.PendingAt)
}

func syncPrimaryItem(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription) error {
	if _, err := q.UpsertPrimarySubscriptionItem(ctx, gen.UpsertPrimarySubscriptionItemParams{
		MerchantID:                    s.MerchantID,
		SubscriptionID:                s.ID,
		CustomerID:                    s.CustomerID,
		ProductID:                     s.ProductID,
		PriceID:                       s.PriceID,
		TierGroup:                     s.TierGroup,
		Quantity:                      s.Quantity,
		AccessDurationHoursSnapshot:   s.AccessDurationHoursSnapshot,
		ProviderAccessDefaultSnapshot: s.ProviderAccessDefaultSnapshot,
		PendingPriceID:                s.PendingPriceID,
		PendingQuantity:               s.PendingQuantity,
		PendingEffectiveAt:            s.PendingEffectiveAt,
		PendingAt:                     s.PendingAt,
		CreatedAt:                     s.CreatedAt,
		UpdatedAt:                     s.UpdatedAt,
	}); err != nil {
		return fmt.Errorf("sync primary subscription item for %s: %w", s.ID, err)
	}
	return nil
}

func sortedUnique(ids []uuid.UUID) []uuid.UUID {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(out)
}

// AccessShortened records that a read of its provider ended access a book
// supplied the subscription earlier: from the book's end (nil: open-ended)
// to the read's, at at.
func AccessShortened(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, from *time.Time, to, at time.Time, by Attribution) error {
	if err := q.InsertSubscriptionChange(ctx, gen.InsertSubscriptionChangeParams{MerchantID: merchantID, SubscriptionID: subscriptionID, Kind: "access",
		OccurredAt: at, Decision: text(by.Decision), FromGraceEndsAt: from, ToGraceEndsAt: &to,
		Origin: text(by.Origin), Actor: text(by.Actor), Executor: text(by.Executor), OperationID: by.OperationID}); err != nil {
		return fmt.Errorf("record access shortened of %s: %w", subscriptionID, err)
	}
	return nil
}

// Reactivated records that the subscription's provider reactivated it while
// OpenRails held it live, at at: no status changes, but a provider notice
// dated before it is held for the provider's read.
func Reactivated(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, at time.Time, by Attribution) error {
	if err := q.InsertSubscriptionChange(ctx, gen.InsertSubscriptionChangeParams{MerchantID: merchantID, SubscriptionID: subscriptionID, Kind: "reactivation",
		OccurredAt: at, Decision: text(by.Decision), Origin: text(by.Origin), Actor: text(by.Actor), Executor: text(by.Executor), OperationID: by.OperationID}); err != nil {
		return fmt.Errorf("record reactivation of %s: %w", subscriptionID, err)
	}
	return nil
}

// RenewalMissed records that the subscription's renewal due at due was
// missed, for reason, at at. The first decision stands: decided is false when
// one is already recorded.
func RenewalMissed(ctx context.Context, q *gen.Queries, merchantID, subscriptionID uuid.UUID, due time.Time, reason string, at time.Time, by Attribution) (decided bool, err error) {
	n, err := q.InsertRenewalMissed(ctx, gen.InsertRenewalMissedParams{MerchantID: merchantID, SubscriptionID: subscriptionID, OccurredAt: at, Reason: reason, DueAt: due,
		Origin: text(by.Origin), Actor: text(by.Actor), Executor: text(by.Executor), OperationID: by.OperationID})
	if err != nil {
		return false, fmt.Errorf("record renewal missed of %s: %w", subscriptionID, err)
	}
	if n == 1 {
		if err := AppendFact(ctx, q, FactParams{
			MerchantID:     merchantID,
			SubscriptionID: subscriptionID,
			FactType:       FactRenewalMissed,
			EffectiveAt:    at.UTC(),
			ObservedAt:     at.UTC(),
			DedupeKey:      "renewal_missed:" + due.UTC().Format(time.RFC3339),
			Source:         NormalizeFactSource(by.Origin, "system"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			Reason:         reason,
			Payload: map[string]any{
				"period_start": due.UTC(),
				"reason":       reason,
			},
		}); err != nil {
			return false, fmt.Errorf("append renewal_missed fact of %s: %w", subscriptionID, err)
		}
	}
	return n == 1, nil
}

// DefaultCardChanged records a customer's default card moving from one card
// to another as a change of every live subscription following it, and makes
// the new default due for a check.
func DefaultCardChanged(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, from, to *uuid.UUID, by Attribution) error {
	if sameID(from, to) {
		return nil
	}
	if err := q.RecordDefaultCardChanges(ctx, gen.RecordDefaultCardChangesParams{MerchantID: merchantID, CustomerID: customerID,
		FromPaymentMethodID: from, ToPaymentMethodID: to, Origin: text(by.Origin), Actor: text(by.Actor), Executor: text(by.Executor), OperationID: by.OperationID}); err != nil {
		return fmt.Errorf("record default card change: %w", err)
	}
	if to == nil {
		return nil
	}
	return q.MarkStoredCardCheck(ctx, gen.MarkStoredCardCheckParams{MerchantID: merchantID, PaymentMethodID: *to, Custodians: custodians.KindsAskingForUpdates()})
}

// ReleaseInactiveDefault clears the card as its customer's default once it is
// no longer active. Every writer that moves a card out of active calls it in
// the same transaction.
func ReleaseInactiveDefault(ctx context.Context, q *gen.Queries, merchantID, methodID uuid.UUID) error {
	released, err := q.ReleaseInactiveDefaults(ctx, gen.ReleaseInactiveDefaultsParams{MerchantID: merchantID, PaymentMethodID: methodID})
	if err != nil {
		return fmt.Errorf("release inactive default card %s: %w", methodID, err)
	}
	for _, customer := range released {
		if err := DefaultCardChanged(ctx, q, merchantID, customer, &methodID, nil, Attribution{}); err != nil {
			return err
		}
	}
	return nil
}
