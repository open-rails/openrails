package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// What an import did not know of a CCBill subscription, CCBill's own records
// state, and nothing else does. A charge or a signup states the terms it
// billed: the one provider price of the subscription's product on its PSP
// billing them is its price. DataLink's rows state its signup, and its
// cancel where CCBill's record says whose it was. Every fact fills only what
// is unknown, never a recorded one; none ends a subscription or its access.
// What no record states stays unknown.

// The CCBill records terms are read from.
const (
	CCBillRenewal = "ccbill_renewal"         // a RenewalSuccess webhook
	CCBillRebill  = "ccbill_datalink_rebill" // a DataLink REBILL row
	CCBillSignup  = "ccbill_datalink_signup" // a DataLink NEW row
)

// CCBillTerms is what one CCBill record states of the terms its subscription
// bills. Amounts are decimals in major units as CCBill writes them; what the
// record does not state is empty.
type CCBillTerms struct {
	Source        string    `json:"source"`
	TransactionID string    `json:"transaction_id,omitempty"`
	At            time.Time `json:"at"`
	Amount        string    `json:"amount"`
	Currency      string    `json:"currency,omitempty"`
	// Accounting: the amounts are DataLink's accounting amounts, in USD
	// whatever the member was billed in.
	Accounting bool `json:"accounting,omitempty"`
	CycleDays  int  `json:"cycle_days,omitempty"`
	// InitialAmount and InitialDays are a signup's first billing.
	InitialAmount string `json:"initial_amount,omitempty"`
	InitialDays   int    `json:"initial_days,omitempty"`
	// RenewedOn and NextOn are a renewal's billing day and the next one.
	RenewedOn time.Time `json:"renewed_on,omitzero"`
	NextOn    time.Time `json:"next_on,omitzero"`
	// DayInferred: RenewedOn is the charge's UTC day, not a date CCBill
	// stated, so CycleDays may be a day off the cycle.
	DayInferred bool `json:"day_inferred,omitempty"`
}

func (t CCBillTerms) currency() string {
	if t.Accounting {
		return ccbill.DataLinkAccountingCurrency
	}
	return moneyutil.NormalizeCurrency(t.Currency)
}

func (t CCBillTerms) String() string {
	s := t.Amount
	if c := t.currency(); c != "" {
		s += " " + c
	}
	if t.CycleDays > 0 {
		s += fmt.Sprintf(" every %d days", t.CycleDays)
	}
	if t.InitialAmount != "" {
		s += fmt.Sprintf(" after %s for %d days", t.InitialAmount, t.InitialDays)
	}
	return s
}

// billsTerms reports whether price bills what t states: its recurring
// amount, and its currency, cycle and first billing where t names them.
func (t CCBillTerms) billsTerms(price *models.Price) bool {
	if price.BillingIntervalHours == nil || price.BillingIntervalMonths != nil || price.Quantity != nil {
		return false // CCBill bills one seat every so many days
	}
	if c := t.currency(); c != "" && !strings.EqualFold(c, price.Currency) {
		return false
	}
	if !decimalIs(price.Currency, t.Amount, price.Amount) {
		return false
	}
	if off := *price.BillingIntervalHours - t.CycleDays*24; t.CycleDays > 0 && off != 0 && !(t.DayInferred && (off == 24 || off == -24)) {
		return false
	}
	if t.InitialAmount == "" {
		return true
	}
	first, hours := price.Amount, *price.BillingIntervalHours
	if price.TrialUnitAmount != nil && price.TrialDurationHours != nil {
		first, hours = *price.TrialUnitAmount, *price.TrialDurationHours
	}
	return decimalIs(price.Currency, t.InitialAmount, first) && t.InitialDays*24 == hours
}

// decimalIs reports a decimal that is exactly native in currency.
func decimalIs(currency, decimal string, native int64) bool {
	minor, err := moneyutil.DecimalToRailMinor(currency, decimal)
	if err != nil {
		return false
	}
	n, err := moneyutil.RailMinorToNative(currency, minor)
	return err == nil && n == native
}

// matchCCBillPrice is the one candidate billing what t states; reason says
// why none is. DataLink's accounting amounts are USD whatever was billed, so
// beside a price in another currency they name none.
func matchCCBillPrice(candidates []gen.ListCCBillProductPricesRow, t CCBillTerms) (*models.Price, string, error) {
	if strings.TrimSpace(t.Amount) == "" {
		return nil, "CCBill's record states no amount", nil
	}
	var matched []*models.Price
	for _, c := range candidates {
		price, err := models.PriceFromGen(c.BillingPrice)
		if err != nil {
			return nil, "", err
		}
		if t.Accounting && !strings.EqualFold(price.Currency, ccbill.DataLinkAccountingCurrency) {
			return nil, fmt.Sprintf("CCBill's DataLink states its amounts in USD, and price %s is in %s", price.PublicID, price.Currency), nil
		}
		if t.billsTerms(price) {
			matched = append(matched, price)
		}
	}
	switch len(matched) {
	case 1:
		return matched[0], "", nil
	case 0:
		return nil, fmt.Sprintf("CCBill bills %s, and no price of the product on this PSP does: declare the billing option", t), nil
	}
	ids := make([]string, len(matched))
	for i, p := range matched {
		ids[i] = p.PublicID.String()
	}
	return nil, fmt.Sprintf("CCBill bills %s, as prices %s all do: name the price in a later import", t, strings.Join(ids, ", ")), nil
}

// BindCCBillPrice gives a CCBill subscription of unknown price the one
// provider price of its product on its PSP that bills what t states, in d's
// transaction; otherwise its price stays unknown and its finding says why.
// The record is the price's evidence, on the resolved finding.
func BindCCBillPrice(ctx context.Context, d *db.DB, sub *models.Subscription, t CCBillTerms, now time.Time) (bool, error) {
	if sub.PriceID != uuid.Nil || sub.Rail != models.RailCCBill {
		return false, nil
	}
	q := d.Gen(ctx)
	candidates, err := q.ListCCBillProductPrices(ctx, gen.ListCCBillProductPricesParams{MerchantID: sub.MerchantID, PspID: sub.PspID, ProductID: sub.ProductID})
	if err != nil {
		return false, err
	}
	price, reason, err := matchCCBillPrice(candidates, t)
	if err != nil {
		return false, err
	}
	if price == nil || reason != "" {
		// Terms CCBill states that name no one price: an operator picks it,
		// once for every subscription billed on them.
		if reason != "" && strings.TrimSpace(t.Amount) != "" {
			return false, importUnreadable(ctx, q, sub.MerchantID, sub.ID, "terms:"+fmt.Sprint(t), reason)
		}
		return false, nil
	}
	if reason, err = FillSubscriptionUnknowns(ctx, d, sub.ID, price, nil, now, nil); err != nil || reason != "" {
		return false, err
	}
	return true, nil
}

// ApplyCCBillRenewal is what a CCBill renewal states of its subscription,
// applied, in d's transaction, before the renewal is billed: the price, when
// unknown, and for a subscription with no accepted schedule the schedule its
// price and CCBill's billing days state, so the renewal and the next ones
// bill that price. It reports whether sub changed; the caller
// reloads it.
func ApplyCCBillRenewal(ctx context.Context, d *db.DB, sub *models.Subscription, t CCBillTerms, now time.Time) (bool, error) {
	bound, err := BindCCBillPrice(ctx, d, sub, t, now)
	if err != nil {
		return false, err
	}
	if bound {
		if sub, err = subscriptions.NewSubscriptionRepo(d).GetByID(ctx, sub.ID); err != nil {
			return false, err
		}
	}
	accepted, err := acceptCCBillRenewalSchedule(ctx, d, sub, t, now)
	return bound || accepted, err
}

// acceptCCBillRenewalSchedule declares the schedule a CCBill subscription
// with none bills by: its price, from the renewal's billing day, when the
// renewal bills that price (at its cycle, when it states one: a renewal
// callback does, a DataLink REBILL row does not). Neither the book nor the
// paid-through shapes it. A canceled one takes it too: the renewal is then
// recorded on it and its cancel decides what it grants.
func acceptCCBillRenewalSchedule(ctx context.Context, d *db.DB, sub *models.Subscription, t CCBillTerms, now time.Time) (bool, error) {
	if sub.PriceID == uuid.Nil || t.RenewedOn.IsZero() || t.TransactionID == "" ||
		!(t.Source == CCBillRenewal && t.CycleDays > 0 || t.Source == CCBillRebill) {
		return false, nil
	}
	if sub.ProviderTerms != nil {
		return false, nil
	}
	q := d.Gen(ctx)
	row, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
	if err != nil {
		return false, err
	}
	price, err := models.PriceFromGen(row)
	if err != nil || !price.ProviderOwned || !t.billsTerms(price) {
		return false, err
	}
	// The first due is CCBill's own billing day (a cycle before the next one
	// it names, when that is earlier than the day inferred for it), never
	// after the charge's UTC day: the charge renews it.
	cycle := time.Duration(*price.BillingIntervalHours) * time.Hour
	from := t.RenewedOn
	if !t.NextOn.IsZero() && t.NextOn.Add(-cycle).Before(from) {
		from = t.NextOn.Add(-cycle)
	}
	if day := t.At.UTC().Truncate(24 * time.Hour); !t.At.IsZero() && day.Before(from) {
		from = day
	}
	if err := observed.AcceptTerms(ctx, d, t.Source+":"+t.TransactionID, observed.Terms{SubscriptionID: sub.ID, PriceID: price.ID, Amount: price.Amount,
		Currency: price.Currency, FromDue: from, Hours: *price.BillingIntervalHours}, now); err != nil {
		return false, fmt.Errorf("accept the schedule CCBill's renewal states: %w", err)
	}
	if _, err := findings.Clear(ctx, q, sub.MerchantID, FindingScheduleUnresolved, "subscription:"+sub.ID.String()); err != nil {
		return false, err
	}
	return true, nil
}

// acceptCCBillRebillSchedule accepts, for a priced CCBill subscription with
// no schedule, the one its price states from the earliest rebill the read
// lists that bills that price: the read's rebills then pay its cycles.
func (w *PGLocalWriter) acceptCCBillRebillSchedule(ctx context.Context, sub *models.Subscription, snap *RemoteSnapshot, now time.Time) error {
	var first *RemoteTransaction
	for i := range snap.Transactions {
		t := &snap.Transactions[i]
		if t.Type != TransactionTypeSale || !t.Success || t.TransactionID == "" || t.OccurredAt.IsZero() || t.Amount == "" ||
			!rails.SameSubscription(string(models.RailCCBill), t.SubscriptionID, sub.RailSubscriptionID) {
			continue
		}
		if first == nil || t.OccurredAt.Before(first.OccurredAt) {
			first = t
		}
	}
	if first == nil || sub.PriceID == uuid.Nil {
		return nil
	}
	terms := CCBillTerms{Source: CCBillRebill, TransactionID: first.TransactionID, At: first.OccurredAt, RenewedOn: first.OccurredAt.UTC(), Amount: first.Amount, Accounting: true}
	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := w.DB.NewWithPgxTx(tx)
		locked, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		_, err = acceptCCBillRenewalSchedule(ctx, d, locked, terms, now)
		return err
	})
}

// recoverCCBillEndReason gives an end of unknown reason the one CCBill's
// record states: the subscription, and so its cancel decision (amended, note
// naming the record); canceledOn dates the decision when the record does.
func recoverCCBillEndReason(ctx context.Context, q *gen.Queries, id uuid.UUID, kind models.CancelType, canceledOn *time.Time, note string) error {
	m, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	mid := m.UUID()
	by := subscriptionlog.By(ctx, "")
	by.CancelReason = note
	_, err = subscriptionlog.Write(ctx, q, mid, []uuid.UUID{id}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RecoverCCBillEndReason(ctx, gen.RecoverCCBillEndReasonParams{CancelType: string(kind), CanceledAt: canceledOn, MerchantID: mid, ID: id})
	})
	return err
}

// CCBillHistoryTypes are the DataLink rows the history backfill reads: one
// request a day whichever are asked.
var CCBillHistoryTypes = []ccbill.DataLinkTxnType{ccbill.DataLinkTxnNew, ccbill.DataLinkTxnRebill, ccbill.DataLinkTxnCancellation, ccbill.DataLinkTxnExpire, ccbill.DataLinkTxnChargeback}

// ApplyCCBillHistory fills in what one day of DataLink's history states of
// the PSP's subscriptions whose source left a fact unknown: a signup its start
// and, by its terms, its price; a rebill, by its amount, its price; a
// chargeback dated within its last paid period, or a cancel dated before its
// expiry, its end's reason. The paid-through its rows date settles the access
// a book supplied (settleCCBillBookAccess).
func ApplyCCBillHistory(ctx context.Context, database *db.DB, merchantID, psp uuid.UUID, rows []ccbill.DataLinkExportRow, now time.Time) error {
	byKey := map[string][]ccbill.DataLinkExportRow{}
	var keys, signed []string
	for _, row := range rows {
		key := rails.SubscriptionKey(string(models.RailCCBill), row.SubscriptionID())
		if key == "" {
			continue
		}
		if _, seen := byKey[key]; !seen {
			keys = append(keys, key)
		}
		byKey[key] = append(byKey[key], row)
		if row.TransactionType == ccbill.DataLinkTxnNew {
			signed = append(signed, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	subs, err := database.Gen(ctx).ListCCBillUnknownsByKey(ctx, gen.ListCCBillUnknownsByKeyParams{MerchantID: merchantID, PspID: psp, Keys: keys, Signed: signed})
	if err != nil {
		return err
	}
	var errs error
	for _, s := range subs {
		key := models.DerefStr(s.RailSubscriptionKey)
		err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return applyCCBillRows(ctx, database.NewWithPgxTx(tx), s.ID, byKey[key], now)
		})
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("recover %s from DataLink: %w", billing.SubscriptionID(s.ID), err))
		}
	}
	return errors.Join(errs, settleCCBillBookAccess(ctx, database, merchantID, psp, rows, now))
}

// settleCCBillBookAccess settles the access books supplied the PSP's
// subscriptions DataLink's rows date: a rebill is a charge, and a
// cancellation or an expiry states when the time paid for ends.
func settleCCBillBookAccess(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, rows []ccbill.DataLinkExportRow, now time.Time) error {
	evidence := map[string]paidEvidence{}
	for _, row := range rows {
		key := rails.SubscriptionKey(string(models.RailCCBill), row.SubscriptionID())
		var at *time.Time
		switch row.TransactionType {
		case ccbill.DataLinkTxnRebill:
			at = ccbillDayThrough(row.Timestamp())
		case ccbill.DataLinkTxnCancellation, ccbill.DataLinkTxnExpire:
			at = ccbillDayThrough(row.ExpireDate())
		}
		if key == "" || at == nil {
			continue
		}
		ev := evidence[key]
		if row.TransactionType == ccbill.DataLinkTxnRebill {
			ev.charged = laterTime(ev.charged, at)
		} else {
			ev.stated = laterTime(ev.stated, at)
		}
		evidence[key] = ev
	}
	if len(evidence) == 0 {
		return nil
	}
	keys := make([]string, 0, len(evidence))
	for key := range evidence {
		keys = append(keys, key)
	}
	held, err := d.Gen(ctx).ListCCBillBookAccessHolders(ctx, gen.ListCCBillBookAccessHoldersParams{MerchantID: merchantID, PspID: psp, Keys: keys})
	if err != nil || len(held) == 0 {
		return err
	}
	ids := make([]uuid.UUID, 0, len(held))
	byID := make(map[uuid.UUID]paidEvidence, len(held))
	for _, h := range held {
		ids = append(ids, h.ID)
		byID[h.ID] = evidence[models.DerefStr(h.RailSubscriptionKey)]
	}
	_, err = settleBookAccess(ctx, d, merchantID, psp, ids, byID, now)
	return err
}

// ccbillDayThrough is the last instant a CCBill date names (its day's end,
// so no paid time is cut short), or the instant it states; nil unparsed.
func ccbillDayThrough(s string) *time.Time {
	if day, err := ccbill.ParseDate(s); err == nil {
		end := ccbill.DayEnd(day)
		return &end
	}
	if at, err := ccbill.ParseInstant(s); err == nil {
		return &at
	}
	return nil
}

func laterTime(a, b *time.Time) *time.Time {
	if a == nil || b != nil && b.After(*a) {
		return b
	}
	return a
}

// applyCCBillRows applies one subscription's rows, each to what it still
// does not know, read under its lock.
func applyCCBillRows(ctx context.Context, d *db.DB, id uuid.UUID, rows []ccbill.DataLinkExportRow, now time.Time) error {
	repo := subscriptions.NewSubscriptionRepo(d)
	for _, row := range rows {
		sub, err := repo.GetByIDForUpdate(ctx, id)
		if err != nil {
			return err
		}
		switch row.TransactionType {
		case ccbill.DataLinkTxnNew:
			at, err := ccbill.ParseTime(row.Timestamp())
			if err != nil {
				continue
			}
			// A signup dates a start none recorded, or the evidence put later.
			if sub.StartedAt == nil || at.Before(*sub.StartedAt) {
				if _, err := FillSubscriptionUnknowns(ctx, d, sub.ID, nil, &at, now, nil); err != nil {
					return err
				}
			}
			signup, _ := row.Signup()
			if signup.RecurringAmount == "" || signup.RecurringDays <= 0 {
				continue
			}
			terms := CCBillTerms{Source: CCBillSignup, At: at, Amount: signup.RecurringAmount, Accounting: true, CycleDays: signup.RecurringDays,
				InitialAmount: signup.InitialAmount, InitialDays: signup.InitialDays}
			if _, err := BindCCBillPrice(ctx, d, sub, terms, now); err != nil {
				return err
			}
		case ccbill.DataLinkTxnRebill:
			at, err := ccbill.ParseTime(row.Timestamp())
			if err != nil || row.Amount() == "" {
				continue
			}
			terms := CCBillTerms{Source: CCBillRebill, TransactionID: row.TransactionID(), At: at, Amount: row.Amount(), Accounting: true}
			if _, err := BindCCBillPrice(ctx, d, sub, terms, now); err != nil {
				return err
			}
		case ccbill.DataLinkTxnChargeback:
			// A chargeback ended it only when dated within its last paid
			// period: an earlier one's member renewed after it.
			at, err := ccbill.ParseTime(row.Timestamp())
			if err != nil || !endedUnknown(sub) {
				continue
			}
			if within, err := inLastPaidPeriod(ctx, d, sub, at); err != nil {
				return err
			} else if !within {
				continue
			}
			if err := recoverCCBillEndReason(ctx, d.Gen(ctx), sub.ID, models.CancelTypeChargeback, &at, "CCBill's DataLink lists a chargeback on "+at.Format(time.DateOnly)); err != nil {
				return err
			}
		case ccbill.DataLinkTxnCancellation, ccbill.DataLinkTxnExpire:
			canceled, member := ccbillRowMemberCancel(row)
			if !endedUnknown(sub) || !member {
				continue
			}
			note := "CCBill's DataLink lists the member's cancel on " + canceled.Format(time.DateOnly)
			if err := recoverCCBillEndReason(ctx, d.Gen(ctx), sub.ID, models.CancelTypeUser, &canceled, note); err != nil {
				return err
			}
		}
	}
	return nil
}

// inLastPaidPeriod reports whether at falls within the subscription's last
// paid period, to a day past its end: from its recorded period start, else a
// cycle of its price before the end, else the day before the end (within any
// period). Without an end it is not.
func inLastPaidPeriod(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) (bool, error) {
	end := sub.EndedAt
	if end == nil {
		end = sub.CurrentPeriodEndsAt
	}
	if end == nil {
		return false, nil
	}
	start := end.Add(-boundarySlack)
	if sub.CurrentPeriodStartsAt != nil && sub.CurrentPeriodStartsAt.Before(*end) {
		start = *sub.CurrentPeriodStartsAt
	} else if sub.PriceID != uuid.Nil {
		hours, months, err := cycleOf(ctx, d, sub)
		if err != nil {
			return false, err
		}
		if hours > 0 || months > 0 {
			start = addCycle(end.UTC(), -1, hours, months)
		}
	}
	return !at.Before(start) && !at.After(end.Add(boundarySlack)), nil
}

func endedUnknown(sub *models.Subscription) bool {
	return sub.Status == models.StatusCanceled && sub.CancelType != nil && *sub.CancelType == models.CancelTypeUnknown
}
