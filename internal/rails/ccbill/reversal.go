package ccbill

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

var errCCBillReversalConflict = errors.New("CCBill reversal disagrees with the original charge or recorded receipt")

// The export has no reversal or sale ID. Its scope and exact money and time
// identify the observation, which may still lack an original charge.
type ccbillReversalObservation struct {
	kind, subaccount, subscription, currency string
	dateOnly                                 string
	at                                       time.Time
	amount                                   int64
	minor                                    moneyutil.Cents
}

func (o ccbillReversalObservation) hasDataLinkIdentity() bool {
	return o.subaccount != "" && o.subscription != "" && !o.at.IsZero() && o.currency == ccbillint.DataLinkAccountingCurrency
}

func (o ccbillReversalObservation) receiptID() string {
	stamp := o.dateOnly
	if !o.at.IsZero() {
		stamp = o.at.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("datalink:%s:%s:%s:%s:%d", o.kind, o.subaccount, o.subscription, stamp, o.minor)
}

func (o ccbillReversalObservation) itemKey(psp uuid.UUID) string {
	return "ccbill:" + psp.String() + ":" + o.receiptID()
}

func (o ccbillReversalObservation) keep(ctx context.Context, d *db.DB, psp uuid.UUID, sub *models.Subscription, now time.Time, why error) error {
	repair := incidents.LedgerRepair{
		Provider: "ccbill", Operation: o.kind + "_reversal", TransactionID: o.receiptID(), IdempotencyKey: o.itemKey(psp), Err: why,
		Metadata: map[string]any{"psp_id": psp.String(), "client_subacc": o.subaccount, "rail_subscription_id": o.subscription,
			"occurred_at": o.at, "provider_date": o.dateOnly, "amount": o.amount, "currency": o.currency},
		Action: "Review the CCBill DataLink reversal and identify its original charge. An exact CCBill notice can resolve this item.",
	}
	if sub != nil {
		repair.CustomerID, repair.SubscriptionID = sub.CustomerID.String(), &sub.ID
	}
	return incidents.RecordLedgerRepair(ctx, d, now, repair)
}

func (o ccbillReversalObservation) clear(ctx context.Context, d *db.DB, sub *models.Subscription) error {
	if !o.hasDataLinkIdentity() {
		return nil
	}
	_, err := incidents.Clear(ctx, d.Gen(ctx), sub.MerchantID, incidents.LedgerUnbooked, o.itemKey(sub.PspID))
	return err
}

func (o ccbillReversalObservation) matchesCharge(sub *models.Subscription, p *gen.BillingPayment) bool {
	if !payments.IsCharge(p) || p.Amount <= 0 || p.CustomerID != sub.CustomerID || p.SubscriptionID == nil || *p.SubscriptionID != sub.ID ||
		p.PspID == nil || *p.PspID != sub.PspID || p.Currency != o.currency {
		return false
	}
	subaccount, _ := payments.MetadataOf(p)[ccbillint.SaleSubaccountKey].(string)
	if subaccount == "" {
		subaccount = sub.CCBillSubacc()
	}
	return o.subaccount == "" || subaccount == "" || o.subaccount == subaccount
}

func (o ccbillReversalObservation) receipts(ctx context.Context, d *db.DB, sub *models.Subscription) ([]gen.BillingPayment, error) {
	if !o.hasDataLinkIdentity() {
		return nil, nil
	}
	return d.Gen(ctx).ListCCBillReversalReceipts(ctx, gen.ListCCBillReversalReceiptsParams{
		MerchantID: sub.MerchantID, PspID: sub.PspID, SubscriptionID: sub.ID,
		Kind: o.kind, Currency: o.currency, Amount: o.amount, ReceiptID: o.receiptID(), Subaccount: o.subaccount, OccurredAt: o.at,
	})
}

// Both lanes use the case's exact charge to validate, book and link its debit.
// The caller holds the customer and subscription locks.
func applyCCBillChargeback(ctx context.Context, d *db.DB, clock clockwork.Clock, sub *models.Subscription, c disputes.Case, original *gen.BillingPayment, o ccbillReversalObservation) error {
	if c.PaymentID == nil || *c.PaymentID != original.ID || !o.matchesCharge(sub, original) ||
		c.ProviderRef != ccbillint.TransactionID(original.TransactionID) || o.amount > original.Amount ||
		c.Amount == nil || *c.Amount != o.amount || models.DerefStr(c.Currency) != o.currency {
		return errCCBillReversalConflict
	}
	svc := payments.NewPaymentService(d, clock)
	reversalID := "chargeback:" + c.ProviderRef
	var reversal *gen.BillingPayment
	var err error
	if c.ReversalPaymentID != nil {
		reversal, err = svc.GetByID(ctx, *c.ReversalPaymentID)
		if err != nil {
			return err
		}
	} else {
		reversal, err = svc.GetByPSPTransactionID(ctx, models.RailCCBill, reversalID)
		if err != nil && !db.IsNotFound(err) {
			return err
		}
		// A previously booked export can be linked if this case proves the
		// same original and every field of that observation agrees.
		if reversal == nil {
			receipts, err := o.receipts(ctx, d, sub)
			if err != nil {
				return err
			}
			switch len(receipts) {
			case 0:
			case 1:
				reversal = &receipts[0]
			default:
				return errCCBillReversalConflict
			}
		}
		if reversal == nil {
			at := o.at
			if at.IsZero() {
				at = c.DisputedAt
			}
			reversal, err = svc.RecordObservedRefund(ctx, original.ID, reversalID, o.amount, payments.ReversalChargeback, at, nil)
			if err != nil {
				return err
			}
		}
	}
	if reversal.RefundedPaymentID == nil || *reversal.RefundedPaymentID != original.ID ||
		models.DerefStr(reversal.ReversalKind) != payments.ReversalChargeback || reversal.Currency != o.currency || reversal.Amount != -o.amount ||
		payments.StatusOf(reversal) != payments.PaymentStatusSucceededValue {
		return errCCBillReversalConflict
	}
	if c.ReversalPaymentID == nil {
		if err := disputes.New(d, clock).Link(ctx, d, c, &reversal.ID, nil); err != nil {
			return err
		}
	}
	if !o.hasDataLinkIdentity() {
		return nil
	}
	matched, _, err := ccbillHistoryCase(ctx, d.Gen(ctx), sub, o)
	if err != nil || matched.BillingDispute.ID != c.BillingDispute.ID {
		return err
	}
	return o.clear(ctx, d, sub)
}

// ccbillHistoryCase uses a notice that already identified the transaction.
// An anonymous export cannot create a provider case on its own.
func ccbillHistoryCase(ctx context.Context, q *gen.Queries, sub *models.Subscription, o ccbillReversalObservation) (disputes.Case, *gen.BillingPayment, error) {
	cases, err := q.ListCCBillChargebackCases(ctx, gen.ListCCBillChargebackCasesParams{
		MerchantID: sub.MerchantID, PspID: sub.PspID, SubscriptionID: sub.ID, DisputedAt: o.at,
		Amount: o.amount, Currency: o.currency, Subaccount: o.subaccount,
	})
	if err != nil || len(cases) != 1 {
		return disputes.Case{}, nil, err
	}
	c := cases[0]
	original, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: sub.MerchantID, ID: *c.PaymentID})
	if err != nil {
		return disputes.Case{}, nil, err
	}
	return disputes.Case{BillingDispute: c}, &original, nil
}

func dataLinkReversal(row ccbillint.DataLinkExportRow) (ccbillReversalObservation, bool) {
	var kind string
	switch row.TransactionType {
	case ccbillint.DataLinkTxnChargeback:
		kind = payments.ReversalChargeback
	case ccbillint.DataLinkTxnRefund:
		kind = payments.ReversalRefund
	default:
		return ccbillReversalObservation{}, false
	}
	amount, minor, ok := parseDataLinkUSDAmount(row.Amount())
	return ccbillNoticeReversal(kind, row.Subaccount(), row.SubscriptionID(), row.Timestamp(), ccbillint.DataLinkAccountingCurrency, amount, minor), ok
}

func ccbillNoticeReversal(kind, subaccount, subscription, timestamp, currency string, amount int64, minor moneyutil.Cents) ccbillReversalObservation {
	at, _ := ccbillint.ParseInstant(timestamp)
	var dateOnly string
	if at.IsZero() {
		if date, err := ccbillint.ParseDate(timestamp); err == nil {
			dateOnly = date.Format(time.DateOnly)
		}
	}
	return ccbillReversalObservation{kind: kind, subaccount: strings.TrimSpace(subaccount), subscription: ccbillint.TransactionID(subscription),
		at: at.Truncate(time.Microsecond), dateOnly: dateOnly, currency: currency, amount: amount, minor: minor}
}
