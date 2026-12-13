package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// historyLookback leaves the provider's history unbounded: every receipt a
// read names is in scope.
// HistoryLookback leaves the provider's history unbounded: every receipt a
// provider reports is recorded.
const HistoryLookback = 200 * 365 * 24 * time.Hour

const historyLookback = HistoryLookback

// ScheduleUnproven is the subscription.terms subjects of live provider
// schedules whose accepted terms the provider's own recurring record does
// not prove, one per cause.
const ScheduleUnproven = "unproven:"

// scheduleCauses gathers, through one pass over a PSP's unresolved
// schedules, the subscriptions each cause leaves unresolved.
type scheduleCauses map[string][]uuid.UUID

func (c scheduleCauses) add(sub *models.Subscription, reason string) error {
	c[reason] = append(c[reason], sub.ID)
	return nil
}

// syncScheduleCauses records each schedule the pass left unresolved as an
// item of its cause's incident on the PSP, and clears the PSP's schedules the
// pass no longer found under a cause: a cause with none left resolves. When
// exhaustive is false, only subscriptions present in evaluated (checked by
// this partial pass) are eligible to clear so earlier batches' unproven
// findings are preserved.
func syncScheduleCauses(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, causes scheduleCauses, exhaustive bool, evaluated map[string]bool) error {
	seen := map[string]bool{}
	for reason, subs := range causes {
		action := fmt.Sprintf("Live schedules of PSP %s: %s. Until the provider's recurring record states terms their price bills, their receipts stay unresolved and no renewal is inferred.", billing.PSPID(psp), reason)
		cause := ScheduleUnproven + causeKey(reason)
		for _, id := range subs {
			key := subscriptionRecord(id)
			seen[cause+"\x1f"+key] = true
			evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(id).String(), "reason": reason})
			if err != nil {
				return err
			}
			if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: merchantID, Type: incidents.SubscriptionTerms, PSP: &psp, Subject: cause,
				Action: action, Evidence: evidence}, incidents.Item{Key: key, Body: evidence}); err != nil {
				return err
			}
		}
	}
	open, err := q.ListOpenItemsOnPSP(ctx, gen.ListOpenItemsOnPSPParams{MerchantID: merchantID, Type: incidents.SubscriptionTerms, PspID: psp, Prefix: ScheduleUnproven})
	if err != nil {
		return err
	}
	var gone []gen.BillingIncidentItem
	for _, r := range open {
		if !exhaustive && !evaluated[r.BillingIncidentItem.Key] {
			continue
		}
		if !seen[r.Subject+"\x1f"+r.BillingIncidentItem.Key] {
			gone = append(gone, r.BillingIncidentItem)
		}
	}
	_, err = incidents.ClearItems(ctx, q, merchantID, gone)
	return err
}

// A live provider schedule without accepted terms (one an import or an
// adoption landed, or an open unproven subscription.terms incident) takes them
// from the provider's own recurring record the next time a pull reads it: the
// record's amount and cycle, anchored on its next charge date. They are what
// the provider charges, accepted whatever its price states:
// life.subscription.price_mismatch tells an operator when they differ. A read
// whose record states other terms than the latest version accepts them as a
// new version from its next charge. The subscription's unresolved receipts
// are then read again from the provider by id and placed as the accepted
// schedule places them: settled history before its first cycle, or the cycle
// they pay. A paused record, one with no next charge, or none keeps the
// finding open with the provider's evidence. Host and legacy rows never shape
// the schedule. Only NMI's record states recurring terms; a CCBill schedule
// takes its price's from the earliest DataLink rebill billing that price.

// ProviderScheduleResult counts one pull's schedule acceptances.
type ProviderScheduleResult struct{ Accepted, Unresolved, Replayed int }

const (
	unresolvedSchedulePage = 500
	// receiptReplayChunk subscriptions share one read of their unresolved
	// receipts, at most unresolvedReceiptLimit of them.
	receiptReplayChunk     = 100
	unresolvedReceiptLimit = 10_000
)

// providerScheduleSource is the deterministic, content-addressed source
// reference of recurring terms accepted from a provider's schedule record so
// invoice source_key values never depend on acceptance arrival order.
func providerScheduleSource(rail models.Rail, railSubscriptionID string, fromDue time.Time, terms recurringTerms) string {
	cadence := fmt.Sprintf("%dh", terms.hours)
	if terms.months > 0 {
		cadence = fmt.Sprintf("%dm", terms.months)
	}
	return fmt.Sprintf("%s_subscription:%s:%s:%d:%s:%s",
		rail,
		railSubscriptionID,
		fromDue.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
		terms.amount,
		moneyutil.NormalizeCurrency(terms.currency),
		cadence,
	)
}

type acceptedSchedule struct {
	sub      *models.Subscription
	incident uuid.UUID
	entry    *RemoteSubscription
	source   string
}

// AcceptProviderSchedules evaluates the PSP's subscriptions with an
// unresolved imported schedule against this read of the provider's roster.
// exhaustive says the roster proves absence. reader reads receipts by id; nil
// leaves accepted subscriptions' receipts for a later pass.
func (w *PGLocalWriter) AcceptProviderSchedules(ctx context.Context, psp uuid.UUID, snap *RemoteSnapshot, exhaustive bool, reader TransactionByIDReader) (ProviderScheduleResult, error) {
	var res ProviderScheduleResult
	mid, err := merchant.Require(ctx)
	if err != nil {
		return res, err
	}
	roster := make(map[string]*RemoteSubscription, len(snap.Subscriptions))
	for i := range snap.Subscriptions {
		roster[snap.Subscriptions[i].RailSubscriptionID] = &snap.Subscriptions[i]
	}
	q := w.DB.Gen(ctx)
	repo := subscriptions.NewSubscriptionRepo(w.DB)
	prices := map[uuid.UUID]gen.BillingPrice{}
	causes := scheduleCauses{}
	evaluated := map[string]bool{}
	now := w.now()
	failed := apperr.NewTally("schedules")
	for after := uuid.Nil; ; {
		page, err := q.ListUnresolvedScheduleSubscriptions(ctx, gen.ListUnresolvedScheduleSubscriptionsParams{MerchantID: mid.UUID(), AfterID: after, PspID: psp, RowLimit: unresolvedSchedulePage})
		if err != nil {
			return res, fmt.Errorf("list unresolved schedules: %w", err)
		}
		var accepted []acceptedSchedule
		for _, row := range page {
			after = row.SubscriptionID
			sub, err := repo.GetByID(ctx, row.SubscriptionID)
			if err != nil {
				return res, fmt.Errorf("load %s: %w", billing.SubscriptionID(row.SubscriptionID), err)
			}
			if !sub.Status.Live() || sub.CancelAtPeriodEnd || sub.RailSubscriptionID == "" {
				continue
			}
			if sub.Rail == models.RailCCBill {
				// CCBill's roster states no terms: its rebills date them.
				if err := w.acceptCCBillRebillSchedule(ctx, sub, snap, now); err != nil {
					failed.Add(billing.SubscriptionID(sub.ID).String(), err)
					continue
				}
			}
			entry := roster[sub.RailSubscriptionID]
			if entry != nil {
				evaluated[subscriptionRecord(sub.ID)] = true
			}
			source, err := w.acceptProviderSchedule(ctx, sub, entry, exhaustive, prices, causes, now)
			if err != nil {
				failed.Add(billing.SubscriptionID(sub.ID).String(), err)
				continue
			}
			if source == "" {
				res.Unresolved++
				continue
			}
			accepted = append(accepted, acceptedSchedule{sub: sub, incident: row.IncidentID, entry: entry, source: source})
		}
		for len(accepted) > 0 {
			n := min(len(accepted), receiptReplayChunk)
			replayed, err := w.replayUnresolvedReceipts(ctx, psp, accepted[:n], reader, now, failed)
			res.Accepted, res.Replayed = res.Accepted+replayed.Accepted, res.Replayed+replayed.Replayed
			if err != nil {
				for _, a := range accepted[:n] {
					failed.Add(billing.SubscriptionID(a.sub.ID).String(), err)
				}
			}
			accepted = accepted[n:]
		}
		if len(page) < unresolvedSchedulePage {
			if err := syncScheduleCauses(ctx, q, mid.UUID(), psp, causes, exhaustive, evaluated); err != nil {
				failed.Add("findings", err)
			}
			return res, failed.Err()
		}
	}
}

// AcceptReadSchedule accepts, before a read of the subscription is decided,
// the recurring terms its provider's live record states as its provider
// schedule, as AcceptProviderSchedules does: its charges then land in their
// cycles. It is the read's one writer of the subscription's terms.
func (w *PGLocalWriter) AcceptReadSchedule(ctx context.Context, sub *models.Subscription, entry *RemoteSubscription) error {
	if sub == nil || sub.RailSubscriptionID == "" || !sub.Status.Live() ||
		sub.CollectionPolicy == models.CollectionPolicyEngine || (sub.Rail != models.RailNMI && sub.Rail != models.RailCCBill) {
		return nil
	}
	now := w.now()
	if entry != nil && entry.NextBillingAt != nil && sub.PriceID != uuid.Nil {
		source, err := w.acceptProviderSchedule(ctx, sub, entry, false, map[uuid.UUID]gen.BillingPrice{}, scheduleCauses{}, now)
		if err != nil {
			return err
		}
		if source != "" {
			if _, err = incidents.ClearPrefix(ctx, w.DB.Gen(ctx), sub.MerchantID, incidents.SubscriptionTerms, ScheduleUnproven, subscriptionRecord(sub.ID)); err != nil {
				return err
			}
		}
	}
	if sub.CurrentPeriodStartsAt == nil && sub.CurrentPeriodEndsAt != nil && (sub.Status == models.StatusActive || sub.Status == models.StatusPastDue) {
		if err := w.hydrateMissingPeriodStart(ctx, sub, entry, now); err != nil {
			return err
		}
	}
	return nil
}

// hydrateMissingPeriodStart deterministically backfills current_period_starts_at
// on a live (active or past_due) provider subscription whose current_period_ends_at
// is set and current_period_starts_at is NULL:
//  1. latest paid invoice matching current_period_ends_at;
//  2. else latest approved payment < current_period_ends_at (within 1 cycle + slack);
//  3. else current_period_ends_at - known_cycle clamped to [started_at, now].
//
// Never fabricates now when neither invoices, payments, nor cadence are known.
func (w *PGLocalWriter) hydrateMissingPeriodStart(ctx context.Context, sub *models.Subscription, entry *RemoteSubscription, now time.Time) error {
	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := w.DB.NewWithPgxTx(tx)
		locked, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		if locked.CurrentPeriodStartsAt != nil || locked.CurrentPeriodEndsAt == nil ||
			(locked.Status != models.StatusActive && locked.Status != models.StatusPastDue) {
			return nil
		}
		start, err := deriveHydratedPeriodStart(ctx, txdb, locked, entry, now)
		if err != nil || start == nil {
			return err
		}
		q := txdb.Gen(ctx)
		rows, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), q, locked.MerchantID, []uuid.UUID{locked.ID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			tag, err := txdb.Qx(ctx).Exec(ctx,
				`UPDATE billing.subscriptions
				 SET current_period_starts_at = $1::timestamptz,
				     row_version = row_version + 1,
				     updated_at = GREATEST(updated_at, $2::timestamptz)
				 WHERE merchant_id = $3::uuid
				   AND id = $4::uuid
				   AND current_period_starts_at IS NULL
				   AND current_period_ends_at IS NOT NULL
				   AND $1::timestamptz < current_period_ends_at
				   AND status IN ('active', 'past_due')`,
				start.UTC(), now.UTC(), locked.MerchantID, locked.ID,
			)
			if err != nil || tag.RowsAffected() == 0 {
				return nil, err
			}
			row, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: locked.MerchantID, ID: locked.ID})
			if err != nil {
				return nil, err
			}
			return []gen.BillingSubscription{row}, nil
		})
		if err != nil {
			return err
		}
		if len(rows) == 1 && rows[0].CurrentPeriodStartsAt != nil {
			s := rows[0].CurrentPeriodStartsAt.UTC()
			sub.CurrentPeriodStartsAt = &s
			sub.RowVersion = rows[0].RowVersion
			sub.UpdatedAt = rows[0].UpdatedAt
			sub.ProviderTerms = locked.ProviderTerms
			sub.RememberLifecycle()
		}
		return nil
	})
}

func deriveHydratedPeriodStart(ctx context.Context, d *db.DB, sub *models.Subscription, entry *RemoteSubscription, now time.Time) (*time.Time, error) {
	if sub == nil || sub.CurrentPeriodEndsAt == nil {
		return nil, nil
	}
	end := sub.CurrentPeriodEndsAt.UTC()
	q := d.Gen(ctx)

	var hours, months int
	if entry != nil {
		if entry.IntervalMonths > 0 && entry.IntervalDays == 0 {
			months = entry.IntervalMonths
		} else if entry.IntervalDays > 0 && entry.IntervalMonths == 0 {
			hours = entry.IntervalDays * 24
		}
	}
	if hours == 0 && months == 0 && sub.ProviderTerms != nil {
		if sub.ProviderTerms.Months > 0 {
			months = sub.ProviderTerms.Months
		} else if sub.ProviderTerms.Hours > 0 {
			hours = sub.ProviderTerms.Hours
		}
	}
	if hours == 0 && months == 0 && sub.PriceID != uuid.Nil {
		var err error
		hours, months, err = cycleOf(ctx, d, sub)
		if err != nil {
			return nil, err
		}
	}
	hasCycle := hours > 0 || months > 0
	var cycleStart time.Time
	if hasCycle {
		cycleStart = addCycle(end, -1, hours, months).UTC()
	}

	// 1. Latest paid invoice matching current_period_ends_at.
	paidStatus := "paid"
	invs, err := q.ListInvoicesPage(ctx, gen.ListInvoicesPageParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: &sub.ID,
		Status:         &paidStatus,
		RowLimit:       10,
	})
	if err != nil {
		return nil, fmt.Errorf("hydrate period start: list paid invoices: %w", err)
	}
	var slackInvStart *time.Time
	for i := range invs {
		inv := &invs[i]
		if inv.PeriodStartsAt == nil || inv.PeriodEndsAt == nil {
			continue
		}
		invStart := inv.PeriodStartsAt.UTC()
		invEnd := inv.PeriodEndsAt.UTC()
		if !invStart.Before(end) {
			continue
		}
		if invEnd.Equal(end) {
			return &invStart, nil
		}
		if slackInvStart == nil && invEnd.Sub(end).Abs() <= boundarySlack {
			cand := invStart
			slackInvStart = &cand
		}
	}
	if slackInvStart != nil {
		return slackInvStart, nil
	}

	// 2. Latest approved payment < current_period_ends_at (within 1 cycle + slack).
	chargeKind := "charge"
	pays, err := q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: &sub.ID,
		Kind:           &chargeKind,
		RowLimit:       10,
	})
	if err != nil {
		return nil, fmt.Errorf("hydrate period start: list payments: %w", err)
	}
	for i := range pays {
		p := &pays[i]
		if p.ReversalKind != nil || p.Amount <= 0 {
			continue
		}
		at := p.OccurredAt.UTC()
		if !at.Before(end) {
			continue
		}
		if hasCycle {
			if !at.Before(cycleStart.Add(-boundarySlack)) {
				return &at, nil
			}
			break
		}
		if (now.IsZero() || !at.After(now.UTC())) && end.Sub(at) <= 366*24*time.Hour {
			return &at, nil
		}
		break
	}

	// 3. current_period_ends_at - known_cycle clamped to [started_at, now].
	// Never fabricate now when cadence is unknown.
	if !hasCycle {
		return nil, nil
	}
	cand := cycleStart
	if sub.StartedAt != nil && !sub.StartedAt.IsZero() && sub.StartedAt.UTC().After(cand) && sub.StartedAt.UTC().Before(end) {
		cand = sub.StartedAt.UTC()
	}
	if !now.IsZero() && cand.After(now.UTC()) {
		cand = now.UTC()
	}
	if !cand.Before(end) {
		return nil, nil
	}
	return &cand, nil
}

// acceptProviderSchedule answers the source of the subscription's terms,
// accepting the terms the provider's record states when they differ; "" when
// it has none and the record cannot be accepted (the finding says why).
func (w *PGLocalWriter) acceptProviderSchedule(ctx context.Context, sub *models.Subscription, entry *RemoteSubscription, exhaustive bool, prices map[uuid.UUID]gen.BillingPrice, causes scheduleCauses, now time.Time) (string, error) {
	accepted := ""
	if sub.ProviderTerms != nil {
		accepted = sub.ProviderTerms.Source
	}
	if entry == nil {
		if accepted != "" || !exhaustive {
			return accepted, nil
		}
		return "", causes.add(sub, "the provider holds no recurring record of these schedules")
	}
	if entry.Amount == "" && entry.AmountCents == 0 && entry.IntervalDays == 0 && entry.IntervalMonths == 0 {
		return accepted, nil // this rail's read states no recurring terms
	}
	price, ok := prices[sub.PriceID]
	if !ok {
		var err error
		if price, err = w.DB.Gen(ctx).GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID}); err != nil {
			return "", fmt.Errorf("load price: %w", err)
		}
		prices[sub.PriceID] = price
	}
	terms, reason := providerTerms(entry, models.DerefStr(price.Currency))
	if reason != "" {
		if accepted != "" {
			return accepted, nil
		}
		return "", causes.add(sub, reason)
	}
	if terms.of(sub.ProviderTerms, price.ID) {
		return accepted, nil
	}
	err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := w.DB.NewWithPgxTx(tx)
		locked, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		if latest := locked.ProviderTerms; latest != nil && terms.of(latest, locked.PriceID) {
			accepted = latest.Source
			return nil
		}
		accepted = providerScheduleSource(locked.Rail, locked.RailSubscriptionID, *entry.NextBillingAt, terms)
		return observed.AcceptTerms(ctx, d, accepted, observed.Terms{SubscriptionID: locked.ID, PriceID: price.ID, Amount: terms.amount, Currency: terms.currency,
			FromDue: *entry.NextBillingAt, Hours: terms.hours, Months: terms.months}, now)
	})
	if err != nil {
		return "", err
	}
	return accepted, nil
}

// recurringTerms are what a provider's recurring record charges each cycle
// for all its seats, over exactly one of hours (whole days) and months.
type recurringTerms struct {
	amount        int64
	currency      string
	hours, months int
}

// of reports whether p are these terms billing price.
func (t recurringTerms) of(p *models.ProviderTerms, price uuid.UUID) bool {
	return p != nil && p.Amount == t.amount && p.Currency == t.currency && p.Hours == t.hours && p.Months == t.months && p.PriceID == price
}

// providerTerms are the terms the provider's live recurring record states,
// with a next charge date; a rail whose record names no currency (NMI) bills
// in priceCurrency. A reason says why there are none.
func providerTerms(entry *RemoteSubscription, priceCurrency string) (recurringTerms, string) {
	if entry.Paused {
		return recurringTerms{}, observed.ReasonSchedulePaused
	}
	if !remoteLive(entry.Status) || entry.NextBillingAt == nil {
		return recurringTerms{}, "the provider's schedule states no next charge date"
	}
	if t, ok := statedTerms(*entry, priceCurrency); ok {
		return t, ""
	}
	return recurringTerms{}, "the provider's schedule states no recurring charge and one cycle"
}

// statedTerms are the recurring terms r states: a positive charge and exactly
// one cycle, of whole days or of at most 1200 calendar months.
func statedTerms(r RemoteSubscription, priceCurrency string) (recurringTerms, bool) {
	if (r.IntervalMonths > 0) == (r.IntervalDays > 0) || r.IntervalMonths < 0 || r.IntervalDays < 0 || r.IntervalMonths > 1200 || r.IntervalDays > math.MaxInt32/24 {
		return recurringTerms{}, false
	}
	var (
		currency string
		minor    moneyutil.Cents
		err      error
	)
	switch {
	case r.Currency != "" && r.AmountCents > 0:
		currency, minor = moneyutil.NormalizeCurrency(r.Currency), moneyutil.Cents(r.AmountCents)
	case strings.TrimSpace(r.Amount) != "" && priceCurrency != "":
		currency = moneyutil.NormalizeCurrency(priceCurrency)
		if minor, err = moneyutil.DecimalToRailMinor(currency, strings.TrimSpace(r.Amount)); err != nil {
			return recurringTerms{}, false
		}
	default:
		return recurringTerms{}, false
	}
	amount, err := moneyutil.RailMinorToNative(currency, minor)
	if err != nil || amount <= 0 {
		return recurringTerms{}, false
	}
	return recurringTerms{amount: amount, currency: currency, hours: r.IntervalDays * 24, months: r.IntervalMonths}, true
}

// replayUnresolvedReceipts reads the accepted subscriptions' unresolved
// receipts from the provider by id and records each as its schedule places
// it, then resolves each subscription's finding. A receipt the provider does
// not report as a sale or decline stays unresolved, with why. A subscription
// that fails is added to failed; the error is the whole chunk's.
func (w *PGLocalWriter) replayUnresolvedReceipts(ctx context.Context, psp uuid.UUID, accepted []acceptedSchedule, reader TransactionByIDReader, now time.Time, failed *apperr.Tally) (ProviderScheduleResult, error) {
	var res ProviderScheduleResult
	q := w.DB.Gen(ctx)
	ids := make([]string, len(accepted))
	for i, a := range accepted {
		ids[i] = billing.SubscriptionID(a.sub.ID).String()
	}
	rows, err := q.ListUnresolvedReceipts(ctx, gen.ListUnresolvedReceiptsParams{MerchantID: accepted[0].sub.MerchantID, PspID: psp, SubscriptionIds: ids, RowLimit: unresolvedReceiptLimit})
	if err != nil {
		return res, fmt.Errorf("list unresolved receipts: %w", err)
	}
	if len(rows) == unresolvedReceiptLimit {
		return res, fmt.Errorf("more than %d unresolved receipts across %d subscriptions", unresolvedReceiptLimit, len(accepted))
	}
	receipts := map[string][]gen.ListUnresolvedReceiptsRow{}
	txnIDs := make([]string, 0, len(rows))
	for _, r := range rows {
		receipts[r.SubscriptionID] = append(receipts[r.SubscriptionID], r)
		txnIDs = append(txnIDs, r.TransactionID)
	}
	read := map[string]RemoteTransaction{}
	if len(txnIDs) > 0 {
		if reader == nil {
			return res, errors.New("this provider's transactions cannot be read by id")
		}
		if read, err = reader.TransactionsByID(ctx, txnIDs); err != nil {
			return res, fmt.Errorf("read unresolved receipts: %w", err)
		}
	}
	for _, a := range accepted {
		n, err := w.replaySubscriptionReceipts(ctx, a, receipts[billing.SubscriptionID(a.sub.ID).String()], read, now)
		if err == nil {
			err = resolveScheduleFinding(ctx, q, a)
		}
		if err != nil {
			failed.Add(billing.SubscriptionID(a.sub.ID).String(), err)
			continue
		}
		res.Accepted++
		res.Replayed += n
	}
	return res, nil
}

// replaySubscriptionReceipts places one subscription's receipts oldest first;
// one no accepted bill holds stays a finding and the rest land.
func (w *PGLocalWriter) replaySubscriptionReceipts(ctx context.Context, a acceptedSchedule, rows []gen.ListUnresolvedReceiptsRow, read map[string]RemoteTransaction, now time.Time) (int, error) {
	q := w.DB.Gen(ctx)
	var txns []RemoteTransaction
	for _, r := range rows {
		t, ok := read[r.TransactionID]
		reason := ""
		switch {
		case !ok:
			reason = "the provider reports no readable transaction with this id"
		case t.Type == TransactionTypeVoid:
			reason = "the provider voided this sale"
		}
		if reason != "" {
			if err := recordUnresolvedReceipt(ctx, q, a.sub, &UnresolvedReceiptError{TransactionID: r.TransactionID, Err: errors.New(reason)}); err != nil {
				return 0, err
			}
			continue
		}
		t.SubscriptionID = a.sub.RailSubscriptionID
		if a.entry != nil {
			t.NextBillingAt = a.entry.NextBillingAt
		}
		txns = append(txns, t)
	}
	unresolved := map[string]bool{}
	pending := txns
	for {
		_, err := backfillSubscriptionPayments(ctx, w.DB, a.sub, pending, now, historyLookback)
		var unplaced *UnresolvedReceiptError
		if !errors.As(err, &unplaced) {
			if err != nil {
				return 0, err
			}
			break
		}
		// backfill kept it as a finding; place the rest.
		unresolved[unplaced.TransactionID] = true
		kept := pending[:0:0]
		for _, t := range pending {
			if t.TransactionID != unplaced.TransactionID {
				kept = append(kept, t)
			}
		}
		if len(kept) == len(pending) {
			return 0, err
		}
		pending = kept
	}
	current, err := subscriptions.NewSubscriptionRepo(w.DB).GetByID(ctx, a.sub.ID)
	if err != nil {
		return 0, err
	}
	if err := recordScheduleAttempts(payments.ObservedVia(ctx, "pull"), q, current, pending); err != nil {
		return 0, fmt.Errorf("record attempts: %w", err)
	}
	placed := 0
	for _, r := range rows {
		if t, ok := read[r.TransactionID]; !ok || t.Type == TransactionTypeVoid || unresolved[r.TransactionID] {
			continue
		}
		if _, err := incidents.Close(ctx, q, a.sub.MerchantID, r.ID, incidents.StateResolved, "", ""); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return placed, err
		}
		placed++
	}
	return placed, nil
}

// resolveScheduleFinding clears an accepted schedule from its cause's
// unproven-schedule incident.
func resolveScheduleFinding(ctx context.Context, q *gen.Queries, a acceptedSchedule) error {
	_, err := incidents.ClearPrefix(ctx, q, a.sub.MerchantID, incidents.SubscriptionTerms, ScheduleUnproven, subscriptionRecord(a.sub.ID))
	return err
}
