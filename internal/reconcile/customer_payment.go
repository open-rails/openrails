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
		if _, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: merchantID, PspID: &psp, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: transactionID}); err == nil {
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
		_, err = observed.Record(ctx, d, observed.Bill{
			PSPID: psp, CustomerID: customer, Owner: observed.OwnerProvider, Kind: "purchase",
			SourceKind: customerPaymentSource, SourceKey: transactionID, ProviderReference: transactionID,
			Currency: currency, Total: amount, DueAt: at,
			Lines: []observed.Line{{Description: "Historical payment", Source: customerPaymentSource, UnitAmount: amount, Amount: amount}},
			Payment: &gen.BillingPayment{CustomerID: customer, Channel: string(models.ChannelRail), Rail: new(string(models.RailNMI)),
				TransactionID: transactionID, Amount: amount, Currency: currency, OccurredAt: at, CreatedAt: at, Metadata: meta},
			Settled: true, SettlementSource: "cash",
		}, now)
		return err
	})
}
