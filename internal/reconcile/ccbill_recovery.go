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

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// What an import did not know of a CCBill subscription, CCBill's own records
// state, and nothing else does. A charge or a signup states the terms it
// billed: the one provider price of the subscription's product on its PSP
// billing them is its price. A status read states its signup, and its cancel
// where CCBill's record says whose it was. Every fact fills only what is
// unknown, never a recorded one; none ends a subscription or its access.
// What no record states stays unknown, its finding saying why.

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
	if t.CycleDays > 0 && *price.BillingIntervalHours != t.CycleDays*24 {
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
	if price != nil {
		if reason, err = FillSubscriptionUnknowns(ctx, d, sub.ID, price, nil, nil, now, nil); err != nil {
			return false, err
		}
	}
	if price == nil || reason != "" {
		return false, upsertUnknownFinding(ctx, q, sub, FindingPriceUnknown, map[string]any{"product_id": billing.ProductID(sub.ProductID).String(), "provider": reason, "record": t},
			"Its source did not record this subscription's price, and CCBill's record did not name one ("+reason+"): it adds no MRR and is not decided until the price is known.")
	}
	fields := map[string]any{"subscription_id": billing.SubscriptionID(sub.ID).String(), "psp_id": billing.PSPID(sub.PspID).String(),
		"rail": string(sub.Rail), "rail_subscription_id": sub.RailSubscriptionID, "price_id": price.PublicID.String(), "record": t}
	evidence, err := json.Marshal(fields)
	if err != nil {
		return false, err
	}
	action := "CCBill's record named the price: " + price.PublicID.String() + "."
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: sub.MerchantID,
		FindingType: FindingPriceUnknown, SubjectKey: unknownSubject(sub.ID), Severity: string(SeverityMedium), Status: string(FindingStatusAutoFixed),
		RecommendedAction: &action, Evidence: evidence})
	return err == nil, err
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
// renewal bills that price at its cycle. CCBill states the days; neither the
// book nor the paid-through shapes them. A canceled one takes it too: the
// renewal is then recorded on it and its cancel decides what it grants.
func acceptCCBillRenewalSchedule(ctx context.Context, d *db.DB, sub *models.Subscription, t CCBillTerms, now time.Time) (bool, error) {
	if sub.PriceID == uuid.Nil || t.Source != CCBillRenewal || t.RenewedOn.IsZero() || t.CycleDays <= 0 || t.TransactionID == "" {
		return false, nil
	}
	q := d.Gen(ctx)
	schedules, err := q.ListProviderSchedules(ctx, gen.ListProviderSchedulesParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, ProviderReference: sub.RailSubscriptionID})
	if err != nil || len(schedules) > 0 {
		return false, err
	}
	row, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
	if err != nil {
		return false, err
	}
	price, err := models.PriceFromGen(row)
	if err != nil || !price.ProviderOwned || !t.billsTerms(price) {
		return false, err
	}
	hours := *price.BillingIntervalHours
	bill, err := scheduleBill(ctx, q, sub, row, price.Currency, price.Amount, nil, hours)
	if err != nil {
		return false, err
	}
	if err := observed.DeclareSchedule(ctx, d, CCBillRenewal+":"+t.TransactionID, bill, t.RenewedOn, hours, 0, now); err != nil {
		return false, fmt.Errorf("accept the schedule CCBill's renewal states: %w", err)
	}
	if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: sub.MerchantID, FindingType: FindingScheduleUnresolved, SubjectKey: "subscription:" + sub.ID.String()}); err != nil {
		return false, err
	}
	return true, nil
}

// CCBillStatusReader reads one PSP's CCBill subscription status.
type CCBillStatusReader func(ctx context.Context, psp uuid.UUID) (*ccbill.DataLinkClient, error)

// RecoverCCBillUnknowns reads the CCBill status of each named subscription
// its source left with an unknown start, end or end reason, merchant-scoped,
// and fills in what the read states (applyCCBillStatus). A read takes no
// DataLink slot. It answers the PSPs whose subscriptions still wait for their
// price or start, for the history backfill. A failed read is returned for a
// retry; one CCBill answered with no record is passed.
func RecoverCCBillUnknowns(ctx context.Context, database *db.DB, merchantID uuid.UUID, ids []uuid.UUID, reader CCBillStatusReader, now time.Time) ([]uuid.UUID, error) {
	rows, err := database.Gen(ctx).ListCCBillUnknowns(ctx, gen.ListCCBillUnknownsParams{MerchantID: merchantID, Ids: ids})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	clients := map[uuid.UUID]*ccbill.DataLinkClient{}
	unarmed := map[uuid.UUID]bool{}
	waiting := map[uuid.UUID]bool{}
	var psps []uuid.UUID
	var errs error
	for _, r := range rows {
		client, ok := clients[r.PspID]
		if !ok && !unarmed[r.PspID] {
			client, err = reader(ctx, r.PspID)
			switch {
			case errors.Is(err, ErrCCBillUnarmed):
				unarmed[r.PspID] = true // its findings say what stays unknown
			case err != nil:
				errs = errors.Join(errs, err)
				continue
			default:
				clients[r.PspID] = client
			}
		}
		if unarmed[r.PspID] {
			continue
		}
		if (r.PriceID == nil || r.StartedAt == nil) && !waiting[r.PspID] {
			waiting[r.PspID] = true
			psps = append(psps, r.PspID)
		}
		if r.StartedAt != nil && r.LastSeenAt == nil && !(r.Status == string(models.StatusCanceled) && models.DerefStr(r.CancelType) == string(models.CancelTypeUnknown)) {
			continue // only the price is unknown: no status read states it
		}
		status, err := client.ViewSubscriptionStatus(ctx, *r.RailSubscriptionID)
		if errors.Is(err, ccbill.ErrStatusUnanswered) {
			continue
		}
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("ccbill status of %s: %w", *r.RailSubscriptionID, err))
			continue
		}
		err = database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return applyCCBillStatus(ctx, database.NewWithPgxTx(tx), r, status, now)
		})
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("recover %s: %w", billing.SubscriptionID(r.ID), err))
		}
	}
	return psps, errs
}

// applyCCBillStatus fills what one status read states.
func applyCCBillStatus(ctx context.Context, d *db.DB, r gen.ListCCBillUnknownsRow, status ccbill.SubscriptionStatusResult, now time.Time) error {
	var start, end *time.Time
	if at, ok := status.SignedUpAt(); ok && r.StartedAt == nil {
		start = &at
	}
	if day, ok := status.ExpiresOn(); ok && r.LastSeenAt != nil && status.RawStatus == "0" {
		if at := ccbill.DayEnd(day); !at.After(now) {
			end = &at
		}
	}
	if start != nil || end != nil {
		if _, err := FillSubscriptionUnknowns(ctx, d, r.ID, nil, start, end, now, nil); err != nil {
			return err
		}
	}
	if r.Status != string(models.StatusCanceled) || models.DerefStr(r.CancelType) != string(models.CancelTypeUnknown) {
		return nil
	}
	kind, canceledOn, note, ok := ccbillStatusReason(status)
	if !ok {
		return nil
	}
	return recoverCCBillEndReason(ctx, d.Gen(ctx), r.ID, kind, canceledOn, note)
}

// ccbillStatusReason is the end reason a status read states: the member's
// cancel as ccbillStatusMemberCancel reads it. Its chargeback count dates no
// chargeback, so it states none: DataLink's dated row may. Anything else
// states no reason.
func ccbillStatusReason(status ccbill.SubscriptionStatusResult) (models.CancelType, *time.Time, string, bool) {
	on, member := ccbillStatusMemberCancel(status)
	if !member {
		return "", nil, "", false
	}
	note := "CCBill's status read records the member's cancel"
	if on != nil {
		note += " on " + on.Format(time.DateOnly)
	}
	return models.CancelTypeUser, on, note, true
}

// recoverCCBillEndReason gives an end of unknown reason the one CCBill's
// record states: the subscription, its cancellation and the MRR its end
// wrote; canceledOn dates the decision when the record does.
func recoverCCBillEndReason(ctx context.Context, q *gen.Queries, id uuid.UUID, kind models.CancelType, canceledOn *time.Time, note string) error {
	m, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	mid := m.UUID()
	n, err := q.RecoverCCBillEndReason(ctx, gen.RecoverCCBillEndReasonParams{CancelType: string(kind), CanceledAt: canceledOn, Note: note, MerchantID: mid, ID: id})
	if err != nil || n == 0 {
		return err
	}
	if err := q.RecoverCancellationReason(ctx, gen.RecoverCancellationReasonParams{CancelType: string(kind), MerchantID: mid, SubscriptionID: id}); err != nil {
		return err
	}
	return q.RecoverMRRCause(ctx, gen.RecoverMRRCauseParams{Cause: mrrCancelCause(kind), MerchantID: mid, SubscriptionID: id})
}

// CCBillHistoryTypes are the DataLink rows the history backfill reads: one
// request a day whichever are asked.
var CCBillHistoryTypes = []ccbill.DataLinkTxnType{ccbill.DataLinkTxnNew, ccbill.DataLinkTxnRebill, ccbill.DataLinkTxnCancellation, ccbill.DataLinkTxnExpire, ccbill.DataLinkTxnChargeback}

// ApplyCCBillHistory fills in what one day of DataLink's history states of
// the PSP's subscriptions whose source left a fact unknown: a signup its start
// and, by its terms, its price; a rebill, by its amount, its price; a
// chargeback dated within its last paid period, or a cancel dated before its
// expiry, its end's reason.
func ApplyCCBillHistory(ctx context.Context, database *db.DB, merchantID, psp uuid.UUID, rows []ccbill.DataLinkExportRow, now time.Time) error {
	byKey := map[string][]ccbill.DataLinkExportRow{}
	var keys []string
	for _, row := range rows {
		key := rails.SubscriptionKey(string(models.RailCCBill), row.SubscriptionID())
		if key == "" {
			continue
		}
		if _, seen := byKey[key]; !seen {
			keys = append(keys, key)
		}
		byKey[key] = append(byKey[key], row)
	}
	if len(keys) == 0 {
		return nil
	}
	subs, err := database.Gen(ctx).ListCCBillUnknownsByKey(ctx, gen.ListCCBillUnknownsByKeyParams{MerchantID: merchantID, PspID: psp, Keys: keys})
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
	return errs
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
			if sub.StartedAt == nil {
				if _, err := FillSubscriptionUnknowns(ctx, d, sub.ID, nil, &at, nil, now, nil); err != nil {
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
	start := end.Add(-claimSlack)
	if sub.CurrentPeriodStartsAt != nil && sub.CurrentPeriodStartsAt.Before(*end) {
		start = *sub.CurrentPeriodStartsAt
	} else if sub.PriceID != uuid.Nil {
		hours, months, err := cycleOf(ctx, d, sub)
		if err != nil {
			return false, err
		}
		if hours > 0 || months > 0 {
			start = addCycle(end.UTC(), -hours, -months)
		}
	}
	return !at.Before(start) && !at.After(end.Add(claimSlack)), nil
}

func endedUnknown(sub *models.Subscription) bool {
	return sub.Status == models.StatusCanceled && sub.CancelType != nil && *sub.CancelType == models.CancelTypeUnknown
}
