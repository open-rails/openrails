package converge

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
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

func (c periodCharge) evidence() map[string]any {
	return map[string]any{"payment_id": billing.PaymentID(c.ID).String(), "amount": strconv.FormatInt(c.Amount, 10), "net": strconv.FormatInt(c.Net, 10),
		"purchased_at": c.PurchasedAt.UTC().Format(time.RFC3339), "transaction_id": c.TransactionID, "rail": c.Rail}
}

// DuplicateChargeSubject is the record of one extra charge of a bill.
func DuplicateChargeSubject(payment uuid.UUID) string {
	return "duplicate_charge:" + billing.PaymentID(payment).String()
}

// duplicateChargeFindings names each charge of a bill past its total,
// oldest first: what earlier charges left unpaid is the bill's, the rest is
// extra and refundable. CCBill refunds are made at CCBill, so its extra
// charge carries no refund.
func duplicateChargeFindings(d *gen.ConDuplicateChargesSamePeriodRow) ([]ConvergeFinding, error) {
	var charges []periodCharge
	if err := json.Unmarshal(d.Charges, &charges); err != nil {
		return nil, fmt.Errorf("con: duplicate charges of %s: %w", d.PeriodKey, err)
	}
	if len(charges) == 0 {
		return nil, nil
	}
	subID := billing.SubscriptionID{}
	if d.SubscriptionID != nil {
		subID = billing.SubscriptionID(*d.SubscriptionID)
	}
	productID := ""
	if d.ProductID != nil {
		productID = billing.ProductID(*d.ProductID).String()
	}
	psp := d.PspID
	var out []ConvergeFinding
	paid := int64(0)
	for _, c := range charges {
		due := max(d.Total-paid, 0)
		paid += c.Net
		extra := c.Net - due
		if extra <= 0 {
			continue
		}
		pay := billing.PaymentID(c.ID)
		refundable := models.DerefStr(c.Rail) != string(models.RailCCBill)
		ev := map[string]any{
			"customer_id": d.UserID, "subscription_id": subID.String(), "invoice_id": d.PeriodKey, "product_id": productID, "product_key": d.ProductKey,
			"currency": d.Currency, "bill_total": strconv.FormatInt(d.Total, 10), "charge_count": len(charges),
			"kept": charges[0].evidence(), "charge": c.evidence(), "refund_amount": strconv.FormatInt(extra, 10), "refundable": refundable,
		}
		action := fmt.Sprintf("Payment %s charged bill %s of subscription %s (%q) again: %s of it is past the bill's %s. Refund the extra charge, or dismiss this record.",
			pay, d.PeriodKey, subID, d.ProductKey, moneyutil.FormatAmount(extra, d.Currency), moneyutil.FormatAmount(d.Total, d.Currency))
		if refundable {
			rec := recommend.CancelAndRefundRec(billing.SubscriptionID{}, pay)
			if extra < c.Net {
				rec.Params["amount"] = strconv.FormatInt(extra, 10)
			}
			ev[recommend.EvidenceKey] = rec.Map()
		} else {
			action = fmt.Sprintf("Payment %s charged bill %s of subscription %s (%q) again: %s of it is past the bill's %s. CCBill refunds are made at CCBill: refund it there, then dismiss this record.",
				pay, d.PeriodKey, subID, d.ProductKey, moneyutil.FormatAmount(extra, d.Currency), moneyutil.FormatAmount(d.Total, d.Currency))
		}
		out = append(out, ConvergeFinding{
			Type: findingDuplicateCharge, Shape: ShapeExcess, Class: ClassAdmin, Severity: "critical",
			SubjectKey: DuplicateChargeSubject(c.ID), Provider: "self", PSPID: &psp, Evidence: ev, RecommendedAction: action,
		})
	}
	return out, nil
}
