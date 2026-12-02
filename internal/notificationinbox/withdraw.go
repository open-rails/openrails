// Package notificationinbox publishes and withdraws billing notices in the
// customer's account inbox. A notice is current state under a deterministic
// key: it is published when the state that drives it changes and withdrawn
// when that state clears, and the inbox's channel orders each key's versions.
// OpenRails never reads the inbox and remembers nothing it published.
package notificationinbox

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/user-intelligence/notify"
)

// PaymentIssueKinds returns the deliberately selected actionable billing kinds.
func PaymentIssueKinds() []string {
	return []string{"payment_method_failed", "payment_method_update_required", "payment_authentication_required", "invoice_collection_stopped"}
}

func IsPaymentIssue(kind string) bool { return slices.Contains(PaymentIssueKinds(), kind) }

// IssueKey is the exact inbox notice of one subject and kind.
func IssueKey(subject string, id uuid.UUID, kind string) string {
	return subject + ":" + id.String() + ":" + kind
}

func Recipient(ctx context.Context, d *db.DB, customer uuid.UUID) (*config.NotificationChannel, notify.Recipient, error) {
	channel := d.Notifications()
	if channel == nil {
		return nil, notify.Recipient{}, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, notify.Recipient{}, err
	}
	row, err := d.Gen(ctx).GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: customer})
	if err != nil {
		return nil, notify.Recipient{}, err
	}
	issuer := ""
	if row.Issuer != nil {
		issuer = *row.Issuer
	}
	id, deliver, err := channel.Recipient(ctx, config.NotificationRecipient{MerchantID: mid, CustomerID: billing.CustomerID(customer), Issuer: issuer})
	if err != nil || !deliver {
		return nil, notify.Recipient{}, err
	}
	r, err := notify.ValidateRecipient(notify.User(id))
	if err != nil {
		return nil, notify.Recipient{}, err
	}
	return channel, r, nil
}

// Withdraw withdraws the customer's notices under keys in d's transaction. A
// key never published is withdrawn all the same: the inbox keeps it as a
// tombstone, so callers withdraw only when the state that drives it clears.
func Withdraw(ctx context.Context, d *db.DB, customerID uuid.UUID, keys []string) error {
	if d.Notifications() == nil || len(keys) == 0 {
		return nil
	}
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	return d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		channel, recipient, err := Recipient(ctx, d.NewWithPgxTx(tx), customerID)
		if err != nil || channel == nil {
			return err
		}
		for batch := range slices.Chunk(keys, notify.MaxMutations) {
			withdrawals := make([]notify.Withdrawal, len(batch))
			for i, key := range batch {
				withdrawals[i] = notify.Withdrawal{RecipientID: recipient.ID, ID: key}
			}
			if err := channel.Sink.Withdraw(ctx, withdrawals, tx); err != nil {
				return err
			}
		}
		return nil
	})
}

// HadPaymentIssue reports an invoice, as it stood before its change, whose
// collection failed or awaited the customer: only such an invoice shows
// payment notices.
func HadPaymentIssue(invoice gen.BillingInvoice) bool {
	return len(invoice.LastPaymentError) > 0 || invoice.PaymentStatus == string(billing.InvoicePaymentRequiresAction) ||
		invoice.CollectionFailedAt != nil || invoice.CollectionFailureCount != nil && *invoice.CollectionFailureCount > 0
}

// WithdrawInvoice withdraws the payment notices of an invoice that settled,
// closed or was voided; before is the invoice as it stood before that change.
func WithdrawInvoice(ctx context.Context, d *db.DB, before gen.BillingInvoice) error {
	if !HadPaymentIssue(before) {
		return nil
	}
	keys := make([]string, 0, len(PaymentIssueKinds()))
	for _, kind := range PaymentIssueKinds() {
		keys = append(keys, IssueKey("invoice", before.ID, kind))
	}
	return Withdraw(ctx, d, before.CustomerID, keys)
}
