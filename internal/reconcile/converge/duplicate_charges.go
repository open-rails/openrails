package converge

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// periodCharge is one charge of a bill charged twice, as the scan lists it.
type periodCharge struct {
	ID            uuid.UUID `json:"id"`
	Amount        int64     `json:"amount"`
	Net           int64     `json:"net"`
	PurchasedAt   time.Time `json:"purchased_at"`
	TransactionID *string   `json:"transaction_id"`
	Rail          *string   `json:"rail"`
}

func (c periodCharge) evidence(currency string) map[string]any {
	return map[string]any{"payment_id": billing.PaymentID(c.ID).String(), "amount": string(moneyutil.FormatWire(c.Amount, currency)), "net": string(moneyutil.FormatWire(c.Net, currency)),
		"purchased_at": c.PurchasedAt.UTC().Format(time.RFC3339), "transaction_id": c.TransactionID, "rail": c.Rail}
}

// DuplicateChargeSubject is the record of one extra charge of a bill.
func DuplicateChargeSubject(payment uuid.UUID) string {
	return "duplicate_charge:" + billing.PaymentID(payment).String()
}

// chargedPeriod is one billing period of a subscription and the charges
// that paid it, oldest first: a bill's, or a run of pre-schedule bills the
// first of them covered.
type chargedPeriod struct {
	subscription *uuid.UUID
	bill         string
	customer     string
	psp          uuid.UUID
	product      *uuid.UUID
	productKey   string
	total        int64
	currency     string
	charges      []periodCharge
}

// billPeriod is a bill charged past its total, as its scan lists it.
func billPeriod(d *gen.ConDuplicateChargesSamePeriodRow) (chargedPeriod, error) {
	p := chargedPeriod{subscription: d.SubscriptionID, bill: d.PeriodKey, customer: d.UserID, psp: d.PspID, product: d.ProductID,
		productKey: d.ProductKey, total: d.Total, currency: d.Currency}
	if err := json.Unmarshal(d.Charges, &p.charges); err != nil {
		return p, fmt.Errorf("con: duplicate charges of %s: %w", d.PeriodKey, err)
	}
	return p, nil
}

// historyCharge is a charge no accepted schedule cycle holds, with the bill
// it is: one cadence from it.
type historyCharge struct {
	periodCharge
	InvoiceID    uuid.UUID `json:"invoice_id"`
	Total        int64     `json:"total"`
	Currency     string    `json:"currency"`
	PeriodEndsAt time.Time `json:"period_ends_at"`
}

// historyPeriods walks a subscription's pre-schedule charges, oldest first,
// into the periods they paid: a charge made on a day the open period still
// covers pays it again; the first past it opens the next. Only a period two
// or more charges paid is answered.
func historyPeriods(d *gen.ConOverlappingHistoryChargesRow) ([]chargedPeriod, error) {
	var charges []historyCharge
	if err := json.Unmarshal(d.Charges, &charges); err != nil {
		return nil, fmt.Errorf("con: pre-schedule charges of %v: %w", d.SubscriptionID, err)
	}
	var out []chargedPeriod
	var open *historyCharge
	for i := range charges {
		c := &charges[i]
		if open != nil && c.PurchasedAt.UTC().Truncate(24*time.Hour).Before(open.PeriodEndsAt.UTC().Truncate(24*time.Hour)) {
			out[len(out)-1].charges = append(out[len(out)-1].charges, c.periodCharge)
			continue
		}
		open = c
		out = append(out, chargedPeriod{subscription: d.SubscriptionID, bill: c.InvoiceID.String(), customer: d.UserID, psp: d.PspID, product: &d.ProductID,
			productKey: d.ProductKey, total: c.Total, currency: c.Currency, charges: []periodCharge{c.periodCharge}})
	}
	return slices.DeleteFunc(out, func(p chargedPeriod) bool { return len(p.charges) < 2 }), nil
}

// duplicateChargeFindings names each charge of a period past its total,
// oldest first: what earlier charges left unpaid is the period's, the rest is
// extra and refundable. CCBill refunds are made at CCBill, so its extra
// charge carries no refund.
func duplicateChargeFindings(d chargedPeriod) []ConvergeFinding {
	charges := d.charges
	if len(charges) == 0 {
		return nil
	}
	subID := billing.SubscriptionID{}
	if d.subscription != nil {
		subID = billing.SubscriptionID(*d.subscription)
	}
	productID := ""
	if d.product != nil {
		productID = billing.ProductID(*d.product).String()
	}
	psp := d.psp
	var out []ConvergeFinding
	paid := int64(0)
	for _, c := range charges {
		due := max(d.total-paid, 0)
		paid += c.Net
		extra := c.Net - due
		if extra <= 0 {
			continue
		}
		pay := billing.PaymentID(c.ID)
		refundable := models.DerefStr(c.Rail) != string(models.RailCCBill)
		ev := map[string]any{
			"customer_id": d.customer, "subscription_id": subID.String(), "invoice_id": d.bill, "product_id": productID, "product_key": d.productKey,
			"currency": d.currency, "bill_total": string(moneyutil.FormatWire(d.total, d.currency)), "charge_count": len(charges),
			"kept": charges[0].evidence(d.currency), "charge": c.evidence(d.currency), "refund_amount": string(moneyutil.FormatWire(extra, d.currency)), "refundable": refundable,
		}
		action := fmt.Sprintf("Payment %s charged bill %s of subscription %s (%q) again: %s of it is past the bill's %s. Refund the extra charge, or dismiss this record.",
			pay, d.bill, subID, d.productKey, moneyutil.FormatAmount(extra, d.currency), moneyutil.FormatAmount(d.total, d.currency))
		if refundable {
			var amount catalog.Decimal
			if extra < c.Net {
				amount = moneyutil.FormatWire(extra, d.currency)
			}
			ev[recommend.EvidenceKey] = recommend.RefundChargeRec(pay, amount, billing.RefundDuplicate).Map()
		} else {
			action = fmt.Sprintf("Payment %s charged bill %s of subscription %s (%q) again: %s of it is past the bill's %s. CCBill refunds are made at CCBill: refund it there, then dismiss this record.",
				pay, d.bill, subID, d.productKey, moneyutil.FormatAmount(extra, d.currency), moneyutil.FormatAmount(d.total, d.currency))
		}
		out = append(out, ConvergeFinding{
			Kind: KindDuplicateCharge, Shape: ShapeExcess, Class: ClassAdmin, Severity: "critical",
			SubjectKey: DuplicateChargeSubject(c.ID), Provider: "self", PSPID: &psp, Evidence: ev, RecommendedAction: action,
		})
	}
	return out
}
