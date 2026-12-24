package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// What an import did not know of a CCBill subscription, CCBill's own records
// state, and nothing else does. A charge or a signup states the recurring
// terms it bills: the one provider price of the subscription's product on its
// PSP billing them is its price. A signup's first charge is not one of its
// terms, and may differ from them. Every fact fills only what is unknown,
// never a recorded one; none ends a subscription or its access. What no record
// states stays unknown.

// The CCBill records terms are read from.
const (
	CCBillRenewal = "ccbill_renewal"         // a RenewalSuccess webhook
	CCBillRebill  = "ccbill_datalink_rebill" // a DataLink REBILL row
	CCBillSignup  = "ccbill_datalink_signup" // a DataLink NEW row
)

// CCBillAccountingCurrency is the currency of CCBill DataLink's default export
// accounting amounts.
const CCBillAccountingCurrency = "USD"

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
	// RenewedOn and NextOn are a renewal's billing day and the next one.
	RenewedOn time.Time `json:"renewed_on,omitzero"`
	NextOn    time.Time `json:"next_on,omitzero"`
	// DayInferred: RenewedOn is the charge's UTC day, not a date CCBill
	// stated, so CycleDays may be a day off the cycle.
	DayInferred bool `json:"day_inferred,omitempty"`
}

func (t CCBillTerms) currency() string {
	if t.Accounting {
		return CCBillAccountingCurrency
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
	return s
}

// billsTerms reports whether price bills what t states: its recurring
// amount, and its currency and cycle where t names them.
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
	off := *price.BillingIntervalHours - t.CycleDays*24
	return t.CycleDays <= 0 || off == 0 || t.DayInferred && (off == 24 || off == -24)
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
		if t.Accounting && !strings.EqualFold(price.Currency, CCBillAccountingCurrency) {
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
// bill that price. It reports whether sub changed; the caller reloads it.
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
	if _, err := incidents.ClearPrefix(ctx, q, sub.MerchantID, incidents.SubscriptionTerms, ScheduleUnproven, "subscription:"+sub.ID.String()); err != nil {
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

// RecoverCCBillEndReason gives an ended subscription the cancel reason CCBill's
// record states: an end of no stated reason (unknown or provider_ended) takes
// any recovered reason, and a confirmed chargeback also supersedes a member
// cancel so Cancellation and Chargeback converge regardless of arrival order.
func RecoverCCBillEndReason(ctx context.Context, d *db.DB, id uuid.UUID, reason models.EndReason, canceledOn *time.Time, note string, now time.Time) error {
	m, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	mid := m.UUID()
	by := subscriptionlog.By(ctx, "")
	by.CancelReason = note
	run := func(ctx context.Context, txdb *db.DB) error {
		q := txdb.Gen(ctx)
		cur, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if cur.CustomerID != uuid.Nil {
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
				ID:         cur.CustomerID,
				MerchantID: mid,
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		cur, err = q.GetSubscriptionByIDForUpdate(ctx, gen.GetSubscriptionByIDForUpdateParams{MerchantID: mid, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if cur.Status != string(models.StatusEnded) {
			return nil
		}
		curReason := models.DerefStr(cur.EndReason)
		if reason == models.EndReasonChargeback {
			if curReason != string(models.EndReasonUnknown) && curReason != string(models.EndReasonUser) && curReason != "" {
				return nil
			}
		} else if models.EndReason(curReason).Reasoned() {
			return nil
		}
		var canceledAt *time.Time
		if canceledOn != nil && !canceledOn.IsZero() {
			c := canceledOn.UTC()
			if cur.EndedAt != nil && c.After(cur.EndedAt.UTC()) {
				c = cur.EndedAt.UTC()
			}
			if reason == models.EndReasonChargeback || cur.CanceledAt == nil {
				canceledAt = &c
			}
		}
		factAt := now.UTC()
		if cur.EndedAt != nil && cur.EndedAt.UTC().After(factAt) {
			factAt = cur.EndedAt.UTC()
		}
		if facts, ferr := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
			MerchantID:      mid,
			SubscriptionIds: []uuid.UUID{id},
		}); ferr == nil {
			for i := range facts {
				if facts[i].FactType == subscriptionlog.FactProviderTermsObserved {
					continue
				}
				if !facts[i].EffectiveAt.UTC().Before(factAt) {
					factAt = facts[i].EffectiveAt.UTC().Add(time.Microsecond)
				}
			}
		}
		er := string(reason)
		imm := false
		payload := map[string]any{
			"reason":      er,
			"immediate":   imm,
			"reason_only": true,
		}
		if note != "" {
			payload["cancel_reason"] = note
		}
		if canceledAt != nil {
			payload["canceled_at"] = *canceledAt
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     mid,
			SubscriptionID: id,
			FactType:       subscriptionlog.FactCancelRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      fmt.Sprintf("ccbill_recover_reason:%s:%s", id, er),
			Source:         "provider",
			EndReason:      &er,
			Immediate:      &imm,
			Reason:         note,
			Payload:        payload,
		}); err != nil {
			return err
		}
		reprojNow := now.UTC()
		if factAt.After(reprojNow) {
			reprojNow = factAt
		}
		_, err = subscriptionlog.ReprojectInTx(
			ctx,
			txdb,
			mid,
			[]uuid.UUID{id},
			reprojNow,
			subscriptionlog.WithSkipActions(),
			subscriptionlog.WithSkipVerification(),
			subscriptionlog.WithAttribution(by),
		)
		return err
	}
	if d.Pool() == nil {
		return run(ctx, d)
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return run(ctx, d.NewWithPgxTx(tx))
	})
}

// InLastPaidPeriod reports whether at falls within the subscription's last
// paid period, to a day past its end: from its recorded period start, else a
// cycle of its price before the end, else the day before the end (within any
// period). Without an end it is not.
func InLastPaidPeriod(ctx context.Context, d *db.DB, sub *models.Subscription, at time.Time) (bool, error) {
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

// EndedUnknown reports whether sub is ended with an unknown end reason.
func EndedUnknown(sub *models.Subscription) bool {
	return sub.Status == models.StatusEnded && sub.EndReason != nil && *sub.EndReason == models.EndReasonUnknown
}

// EndedChargebackRecoverable reports whether sub is ended with an end reason
// that a confirmed chargeback in its last paid period supersedes.
func EndedChargebackRecoverable(sub *models.Subscription) bool {
	return sub.Status == models.StatusEnded && sub.EndReason != nil &&
		(*sub.EndReason == models.EndReasonUnknown || *sub.EndReason == models.EndReasonUser)
}
