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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// historyLookback leaves the provider's history unbounded: every receipt a
// read names is in scope.
const historyLookback = 200 * 365 * 24 * time.Hour

// FindingScheduleUnresolved is a live provider schedule whose accepted terms
// the provider's own recurring record does not prove.
const FindingScheduleUnresolved = "life.schedule.unresolved"

// scheduleCauses gathers, through one pass over a PSP's unresolved
// schedules, the subscriptions each cause leaves unresolved.
type scheduleCauses map[string][]uuid.UUID

func (c scheduleCauses) add(sub *models.Subscription, reason string) error {
	c[reason] = append(c[reason], sub.ID)
	return nil
}

// syncScheduleCauses records each schedule the pass left unresolved on its
// cause's finding, keyed by the PSP and the cause, and clears the PSP's
// schedules the pass no longer found: a cause with none left closes.
func syncScheduleCauses(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, causes scheduleCauses) error {
	seen := map[string]bool{}
	for reason, subs := range causes {
		action := fmt.Sprintf("Live schedules of PSP %s: %s. Until the provider's recurring record states terms their price bills, their receipts stay unresolved and no renewal is inferred.", billing.PSPID(psp), reason)
		for _, id := range subs {
			subject := subscriptionRecord(id)
			seen[subject] = true
			evidence, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(id).String(), "reason": reason})
			if err != nil {
				return err
			}
			if _, err := findings.Raise(ctx, q, findings.Observation{MerchantID: merchantID, FindingType: FindingScheduleUnresolved, PspID: &psp,
				CauseKey: causeKey(reason), SubjectKey: subject, Status: string(FindingStatusRequiresReview), RecommendedAction: &action,
				Evidence: evidence}); err != nil {
				return err
			}
		}
	}
	open, err := q.ListOpenFindingSubjectsOnPSP(ctx, gen.ListOpenFindingSubjectsOnPSPParams{MerchantID: merchantID, FindingType: FindingScheduleUnresolved, PspID: psp})
	if err != nil {
		return err
	}
	var gone []string
	for _, subject := range open {
		if !seen[subject] {
			gone = append(gone, subject)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	_, err = findings.ClearMany(ctx, q, merchantID, FindingScheduleUnresolved, gone)
	return err
}

// scheduleBill is the accepted recurring bill of a provider schedule on the
// subscription's price. Its line names what was bought, as an accepted
// purchase line does.
func scheduleBill(ctx context.Context, q *gen.Queries, sub *models.Subscription, price gen.BillingPrice, currency string, amount int64, quantity *int, intervalHours int) (observed.Bill, error) {
	seats := 1
	if quantity != nil {
		seats = *quantity
	}
	var interval *int
	if intervalHours > 0 {
		interval = &intervalHours
	}
	description := "Subscription"
	if product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: price.ProductID}); err == nil && strings.TrimSpace(product.DisplayName) != "" {
		description = product.DisplayName
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return observed.Bill{}, fmt.Errorf("load product %s: %w", price.ProductID, err)
	}
	return observed.Bill{PSPID: sub.PspID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID,
		Owner: string(sub.CollectionPolicy), ProviderReference: sub.RailSubscriptionID, Currency: moneyutil.NormalizeCurrency(currency), Total: amount,
		Lines: []observed.Line{{PriceID: &price.ID, ProductID: &price.ProductID, Description: description,
			Quantity: quantity, UnitAmount: amount / int64(seats), Amount: amount,
			BillingIntervalHours: interval, AccessDurationHours: models.DerefIntPtr(price.AccessDurationHours), ProviderAccessDefault: price.ProviderAccessDefault}}}, nil
}

// A live provider schedule without accepted terms (one an import or an
// adoption landed, or an open life.schedule.unresolved finding) takes them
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

// providerScheduleSource is the source reference of a schedule accepted from
// the provider's recurring record.
func providerScheduleSource(rail models.Rail, railSubscriptionID string) string {
	return string(rail) + "_subscription:" + railSubscriptionID
}

type acceptedSchedule struct {
	sub     *models.Subscription
	finding uuid.UUID
	entry   *RemoteSubscription
	source  string
}

// AcceptProviderSchedules evaluates the PSP's subscriptions with an
// unresolved imported schedule against this read of the provider's roster.
// exhaustive says the roster proves absence. reader reads receipts by id; nil
// leaves accepted subscriptions' receipts for a later pass.
func (w *PGLocalWriter) AcceptProviderSchedules(ctx context.Context, psp uuid.UUID, snap *RemoteSnapshot, exhaustive bool, reader *NMIFetcher) (ProviderScheduleResult, error) {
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
	now := w.now()
	failed := failures.New("schedules")
	for after := ""; ; {
		page, err := q.ListUnresolvedScheduleSubscriptions(ctx, gen.ListUnresolvedScheduleSubscriptionsParams{MerchantID: mid.UUID(), After: after, PspID: psp, RowLimit: unresolvedSchedulePage})
		if err != nil {
			return res, fmt.Errorf("list unresolved schedules: %w", err)
		}
		var accepted []acceptedSchedule
		for _, row := range page {
			after = row.SubjectKey
			sub, err := repo.GetByID(ctx, row.SubscriptionID)
			if err != nil {
				return res, fmt.Errorf("load %s: %w", billing.SubscriptionID(row.SubscriptionID), err)
			}
			if !sub.Status.Live() || sub.RailSubscriptionID == "" {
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
			source, err := w.acceptProviderSchedule(ctx, sub, entry, exhaustive, prices, causes, now)
			if err != nil {
				failed.Add(billing.SubscriptionID(sub.ID).String(), err)
				continue
			}
			if source == "" {
				res.Unresolved++
				continue
			}
			accepted = append(accepted, acceptedSchedule{sub: sub, finding: row.FindingID, entry: entry, source: source})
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
			if err := syncScheduleCauses(ctx, q, mid.UUID(), psp, causes); err != nil {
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
	if entry == nil || entry.NextBillingAt == nil || sub.PriceID == uuid.Nil || sub.RailSubscriptionID == "" || !sub.Status.Live() ||
		sub.CollectionPolicy == models.CollectionPolicyEngine || sub.Rail != models.RailNMI && sub.Rail != models.RailCCBill {
		return nil
	}
	_, err := w.acceptProviderSchedule(ctx, sub, entry, false, map[uuid.UUID]gen.BillingPrice{}, scheduleCauses{}, w.now())
	return err
}

// acceptProviderSchedule answers the source reference of the subscription's
// latest schedule version, accepting the terms the provider's record states
// as a new one when they are not that version's; "" when it has none and the
// record cannot be accepted (the finding says why).
func (w *PGLocalWriter) acceptProviderSchedule(ctx context.Context, sub *models.Subscription, entry *RemoteSubscription, exhaustive bool, prices map[uuid.UUID]gen.BillingPrice, causes scheduleCauses, now time.Time) (string, error) {
	q := w.DB.Gen(ctx)
	existing, err := q.ListProviderSchedules(ctx, gen.ListProviderSchedulesParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, ProviderReference: sub.RailSubscriptionID})
	if err != nil {
		return "", err
	}
	accepted := ""
	if latest := latestSchedule(existing); latest != nil {
		accepted = latest.SourceReference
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
		if price, err = q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID}); err != nil {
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
	if latest := latestSchedule(existing); latest != nil && terms.of(*latest, price.ID) {
		return accepted, nil
	}
	err = w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := w.DB.NewWithPgxTx(tx)
		locked, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		schedules, err := d.Gen(ctx).ListProviderSchedules(ctx, gen.ListProviderSchedulesParams{MerchantID: locked.MerchantID, SubscriptionID: locked.ID, ProviderReference: locked.RailSubscriptionID})
		if err != nil {
			return err
		}
		// The first version takes the record's own name; a later one its
		// acceptance order.
		accepted = providerScheduleSource(locked.Rail, locked.RailSubscriptionID)
		if latest := latestSchedule(schedules); latest != nil {
			if terms.of(*latest, locked.PriceID) {
				accepted = latest.SourceReference
				return nil
			}
			accepted = fmt.Sprintf("%s#%d", accepted, latest.AcceptedVersion+1)
		}
		bill, err := scheduleBill(ctx, d.Gen(ctx), locked, price, terms.currency, terms.amount, locked.Quantity, terms.hours)
		if err != nil {
			return err
		}
		return observed.DeclareSchedule(ctx, d, accepted, bill, *entry.NextBillingAt, terms.hours, terms.months, now)
	})
	if err != nil {
		return "", err
	}
	return accepted, nil
}

// latestSchedule is the version of schedules accepted last; nil for none.
func latestSchedule(schedules []gen.BillingProviderSchedule) *gen.BillingProviderSchedule {
	var latest *gen.BillingProviderSchedule
	for i := range schedules {
		if latest == nil || schedules[i].AcceptedVersion > latest.AcceptedVersion {
			latest = &schedules[i]
		}
	}
	return latest
}

// recurringTerms are what a provider's recurring record charges each cycle
// for all its seats, over exactly one of hours (whole days) and months.
type recurringTerms struct {
	amount        int64
	currency      string
	hours, months int
}

// of reports whether schedule is a version of these terms billing price.
func (t recurringTerms) of(schedule gen.BillingProviderSchedule, price uuid.UUID) bool {
	var bill observed.Bill
	if json.Unmarshal(schedule.AcceptedBill, &bill) != nil || len(bill.Lines) != 1 || bill.Lines[0].PriceID == nil {
		return false
	}
	return bill.Total == t.amount && bill.Currency == t.currency && int(schedule.CadenceHours) == t.hours && int(schedule.CadenceMonths) == t.months &&
		*bill.Lines[0].PriceID == price
}

// providerTerms are the terms the provider's live recurring record states,
// with a next charge date; a rail whose record names no currency (NMI) bills
// in priceCurrency. A reason says why there are none.
func providerTerms(entry *RemoteSubscription, priceCurrency string) (recurringTerms, string) {
	if entry.Paused {
		return recurringTerms{}, "the provider's schedule is paused"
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

// providerRecord is the provider's recurring record as a finding states it.
type providerRecord struct {
	Source             string     `json:"source"`
	RailSubscriptionID string     `json:"rail_subscription_id"`
	PlanID             string     `json:"plan_id,omitempty"`
	Amount             string     `json:"amount"`
	IntervalDays       int        `json:"interval_days"`
	IntervalMonths     int        `json:"interval_months"`
	NextBillingAt      *time.Time `json:"next_billing_at,omitempty"`
	Paused             bool       `json:"paused"`
}

func providerRecordEvidence(rail models.Rail, entry *RemoteSubscription) *providerRecord {
	return &providerRecord{Source: string(rail) + "_subscription", RailSubscriptionID: entry.RailSubscriptionID, PlanID: entry.PlanID, Amount: entry.Amount,
		IntervalDays: entry.IntervalDays, IntervalMonths: entry.IntervalMonths, NextBillingAt: entry.NextBillingAt, Paused: entry.Paused}
}

// replayUnresolvedReceipts reads the accepted subscriptions' unresolved
// receipts from the provider by id and records each as its schedule places
// it, then resolves each subscription's finding. A receipt the provider does
// not report as a sale or decline stays unresolved, with why. A subscription
// that fails is added to failed; the error is the whole chunk's.
func (w *PGLocalWriter) replayUnresolvedReceipts(ctx context.Context, psp uuid.UUID, accepted []acceptedSchedule, reader *NMIFetcher, now time.Time, failed *failures.Tally) (ProviderScheduleResult, error) {
	var res ProviderScheduleResult
	q := w.DB.Gen(ctx)
	ids := make([]string, len(accepted))
	for i, a := range accepted {
		ids[i] = billing.SubscriptionID(a.sub.ID).String()
	}
	rows, err := q.ListUnresolvedReceiptFindings(ctx, gen.ListUnresolvedReceiptFindingsParams{MerchantID: accepted[0].sub.MerchantID, PspID: psp, SubscriptionIds: ids, RowLimit: unresolvedReceiptLimit})
	if err != nil {
		return res, fmt.Errorf("list unresolved receipts: %w", err)
	}
	if len(rows) == unresolvedReceiptLimit {
		return res, fmt.Errorf("more than %d unresolved receipts across %d subscriptions", unresolvedReceiptLimit, len(accepted))
	}
	receipts := map[string][]gen.ListUnresolvedReceiptFindingsRow{}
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
func (w *PGLocalWriter) replaySubscriptionReceipts(ctx context.Context, a acceptedSchedule, rows []gen.ListUnresolvedReceiptFindingsRow, read map[string]RemoteTransaction, now time.Time) (int, error) {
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
	for pending := txns; ; {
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
	placed := 0
	for _, r := range rows {
		if t, ok := read[r.TransactionID]; !ok || t.Type == TransactionTypeVoid || unresolved[r.TransactionID] {
			continue
		}
		if _, err := findings.CloseWith(ctx, q, a.sub.MerchantID, func(q *gen.Queries) ([]uuid.UUID, error) {
			return q.MarkReconciliationFindingVanished(ctx, gen.MarkReconciliationFindingVanishedParams{MerchantID: a.sub.MerchantID, ID: r.ID})
		}); err != nil {
			return placed, err
		}
		placed++
	}
	return placed, nil
}

// resolveScheduleFinding clears an accepted schedule from its cause's
// unresolved-schedule finding.
func resolveScheduleFinding(ctx context.Context, q *gen.Queries, a acceptedSchedule) error {
	_, err := findings.Clear(ctx, q, a.sub.MerchantID, FindingScheduleUnresolved, subscriptionRecord(a.sub.ID))
	return err
}
