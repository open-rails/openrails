package notificationinbox

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Resolve records that the customer's notices are resolved at at: one
// notice_resolved fact each, whose job withdraws it. A notice never published
// is resolved all the same, as a tombstone in the inbox, so callers resolve
// only when the state that drives a notice clears.
func Resolve(ctx context.Context, q *gen.Queries, customer uuid.UUID, at time.Time, refs ...notice.Ref) error {
	if len(refs) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	refs = slices.Clone(refs)
	slices.SortFunc(refs, func(a, b notice.Ref) int { return strings.Compare(a.Key(), b.Key()) })
	refs = slices.CompactFunc(refs, func(a, b notice.Ref) bool { return a.Key() == b.Key() })
	if at.IsZero() {
		at = db.BusinessTimeOf(q, time.Now())
	}
	at = at.UTC()
	for _, ref := range refs {
		data, err := json.Marshal(ref.Data())
		if err != nil {
			return err
		}
		if _, err := billingfact.Record(ctx, q, billingfact.Fact{
			ID:         uuidutil.NewV7(),
			MerchantID: mid.UUID(), CustomerID: customer, EventType: notice.Resolved, Data: data, CreatedAt: at,
		}); err != nil {
			return err
		}
	}
	return nil
}

// Update records an ongoing notice's content at at: a notice_updated fact of
// the notice's kind with data, whose job publishes it over the notice, unread
// again. Its case's email is not sent again. Like Resolve, it is recorded in
// the transaction that changes the state, so it is never recorded twice.
func Update(ctx context.Context, q *gen.Queries, customer uuid.UUID, kind string, data billing.NotificationData, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	data.NoticeKind = kind
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if at.IsZero() {
		at = db.BusinessTimeOf(q, time.Now())
	}
	at = at.UTC()
	_, err = billingfact.Record(ctx, q, billingfact.Fact{
		ID:         uuidutil.NewV7(),
		MerchantID: mid.UUID(), CustomerID: customer, EventType: notice.Updated, Data: raw, CreatedAt: at,
	})
	return err
}

// The kinds an invoice's notices take: its collection's, and a renewal's
// authentication.
var collectionKinds = []string{notice.PaymentFailed, notice.UpdateMethod, notice.CollectionStopped}

// ResolveInvoice resolves the payment notices of an invoice that settled,
// closed or was voided, of only the kinds its state could have published;
// before is the invoice as it stood before that change. A failed collection
// leaves its count; a renewal awaiting authentication, its status until an
// attempt starts again, and the attempt that awaited after.
func ResolveInvoice(ctx context.Context, d *db.DB, before gen.BillingInvoice) error {
	var refs []notice.Ref
	if before.CollectionFailedAt != nil || before.CollectionFailureCount != nil && *before.CollectionFailureCount > 0 {
		for _, kind := range collectionKinds {
			refs = append(refs, notice.Invoice(before.ID, kind))
		}
	}
	q := d.Gen(ctx)
	awaited := before.PaymentStatus == string(billing.PaymentIntentRequiresAction)
	if !awaited && before.Origin == string(billing.InvoiceOriginSubscription) {
		var err error
		if awaited, err = q.InvoiceAwaitedCustomer(ctx, gen.InvoiceAwaitedCustomerParams{MerchantID: before.MerchantID, InvoiceID: before.ID}); err != nil {
			return err
		}
	}
	if awaited {
		refs = append(refs, notice.Invoice(before.ID, notice.AuthenticationNeeded))
	}
	return Resolve(ctx, q, before.CustomerID, db.BusinessTimeOf(q, time.Now()), refs...)
}
