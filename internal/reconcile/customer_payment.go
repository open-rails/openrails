package reconcile

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// customerPaymentSource is an approved charge a history read places on no
// subscription: its customer's payment.
const customerPaymentSource = "import_payment"

// recordCustomerPayment records an approved charge as its customer's
// payment, with no subscription and no access, in one transaction. of is the
// subscription it belongs to when no cycle of it can hold it, kept as
// evidence.
// RecordCustomerPayment records an approved charge as its customer's
// payment (no subscription).
func RecordCustomerPayment(ctx context.Context, database *db.DB, merchantID, psp, customer uuid.UUID, transactionID string, sale *RemoteTransaction, of *uuid.UUID, now time.Time) error {
	return recordCustomerPayment(ctx, database, merchantID, psp, customer, transactionID, sale, of, now)
}

func recordCustomerPayment(ctx context.Context, database *db.DB, merchantID, psp, customer uuid.UUID, transactionID string, sale *RemoteTransaction, of *uuid.UUID, now time.Time) error {
	currency := moneyutil.NormalizeCurrency(sale.Currency)
	amount, err := sale.nativeIn(currency)
	if err != nil {
		return err
	}
	at := sale.OccurredAt.UTC()
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customer}); err != nil {
			return err
		}
		if err := q.LockProviderBillIdentity(ctx, gen.LockProviderBillIdentityParams{MerchantID: merchantID.String(), PspID: psp.String(), SourceKind: customerPaymentSource, SourceKey: transactionID}); err != nil {
			return err
		}
		rail := string(models.RailNMI)
		if existing, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: merchantID, PspID: &psp, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: transactionID}); err == nil {
			if !at.Before(now.Add(-retention.PaymentAttempts)) {
				return recordCustomerPaymentAttempt(ctx, q, merchantID, psp, customer, transactionID, sale, amount, currency, at, existing.InvoiceID, &existing.ID, existing.PaymentMethodID)
			}
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var metadata map[string]any
		if of != nil {
			metadata = map[string]any{"subscription_id": billing.SubscriptionID(*of).String(), "unplaced": "no accepted schedule of the subscription holds it"}
		}
		meta, err := models.ToJSONB(metadata)
		if err != nil {
			return err
		}
		payment := &gen.BillingPayment{
			CustomerID:    customer,
			Channel:       string(models.ChannelRail),
			Rail:          new(string(models.RailNMI)),
			TransactionID: transactionID,
			Amount:        amount,
			Currency:      currency,
			OccurredAt:    at,
			CreatedAt:     at,
			Metadata:      meta,
		}
		stampPaymentCard(payment, sale.Answer)
		if sale.CustomerRef != "" {
			cards, err := q.ListCustomerCardsByRailCustomerRef(ctx, gen.ListCustomerCardsByRailCustomerRefParams{
				MerchantID: merchantID, PspID: psp, CustomerID: customer, RailCustomerRef: sale.CustomerRef,
			})
			if err != nil {
				return err
			}
			if len(cards) == 1 {
				payment.PaymentMethodID = &cards[0]
				if err := fillPaymentCardFromMethod(ctx, q, merchantID, payment); err != nil {
					return err
				}
			}
		}
		billAt := at
		if billAt.IsZero() {
			billAt = now
		}
		res, err := observed.Record(ctx, d, observed.Bill{
			PSPID: psp, CustomerID: customer, Owner: observed.OwnerProvider, Kind: "purchase",
			SourceKind: customerPaymentSource, SourceKey: transactionID, ProviderReference: transactionID,
			Currency: currency, Total: amount, DueAt: billAt,
			Lines:   []observed.Line{{Description: "Historical payment", Source: customerPaymentSource, UnitAmount: amount, Amount: amount}},
			Payment: payment,
			Settled: true, SettlementSource: "cash",
		}, billAt)
		if err != nil {
			return err
		}
		if !at.Before(now.Add(-retention.PaymentAttempts)) {
			var payID, pmID *uuid.UUID
			if res.Payment != nil {
				payID, pmID = &res.Payment.ID, res.Payment.PaymentMethodID
			}
			return recordCustomerPaymentAttempt(ctx, q, merchantID, psp, customer, transactionID, sale, amount, currency, at, &res.Invoice.ID, payID, pmID)
		}
		return nil
	})
}

// RecordCustomerDeclineAttempt records a declined provider-observed standalone
// charge attempt attributed to customer (no subscription) as kind='initial'
// so Checkout Friction and Payments analytics reflect real Day-0 declines.
func RecordCustomerDeclineAttempt(ctx context.Context, q *gen.Queries, merchantID, psp, customer uuid.UUID, transactionID string, sale *RemoteTransaction) error {
	if sale == nil || transactionID == "" || sale.OccurredAt.IsZero() {
		return nil
	}
	currency := moneyutil.NormalizeCurrency(sale.Currency)
	var amount int64
	if currency != "" {
		if n, err := sale.nativeIn(currency); err == nil && n >= 0 {
			amount = n
		} else {
			currency = ""
		}
	}
	return payments.RecordAttempt(ctx, q, payments.Attempt{
		MerchantID:       merchantID,
		CustomerID:       customer,
		PSPID:            psp,
		Rail:             string(models.RailNMI),
		Kind:             payments.AttemptKindInitial,
		Owner:            payments.OwnerNone,
		NewCard:          true,
		ProviderSchedule: true,
		ObservedVia:      payments.ObservedFrom(ctx, "pull"),
		Approved:         false,
		Answer:           sale.Evidence(string(models.RailNMI)),
		TransactionID:    transactionID,
		Amount:           amount,
		Currency:         currency,
		At:               sale.OccurredAt.UTC(),
	})
}

func recordCustomerPaymentAttempt(ctx context.Context, q *gen.Queries, merchantID, psp, customer uuid.UUID, transactionID string, sale *RemoteTransaction, amount int64, currency string, at time.Time, invoiceID, paymentID, paymentMethodID *uuid.UUID) error {
	if transactionID == "" || at.IsZero() {
		return nil
	}
	if amount < 0 {
		amount = 0
	}
	return payments.RecordAttempt(ctx, q, payments.Attempt{
		MerchantID:       merchantID,
		CustomerID:       customer,
		PSPID:            psp,
		Rail:             string(models.RailNMI),
		Kind:             payments.AttemptKindInitial,
		Owner:            payments.OwnerNone,
		NewCard:          true,
		ProviderSchedule: true,
		ObservedVia:      payments.ObservedFrom(ctx, "pull"),
		Approved:         true,
		Answer:           sale.Evidence(string(models.RailNMI)),
		TransactionID:    transactionID,
		Amount:           amount,
		Currency:         currency,
		At:               at,
		InvoiceID:        invoiceID,
		PaymentID:        paymentID,
		PaymentMethodID:  paymentMethodID,
	})
}
