package notificationinbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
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

// Update records an ongoing notice's content at at when it changed: a
// notice_updated fact of the notice's kind with data, whose job publishes it
// over the notice, unread again. The same content again, or one naming no
// subscription or invoice, records nothing, so a repeated call never marks the
// notice unread. Its case's email is not sent again.
func Update(ctx context.Context, q *gen.Queries, customer uuid.UUID, kind string, data models.NotificationData, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ref, ok := refOf(data, kind)
	if !ok {
		return nil
	}
	last, shown, found, err := latest(ctx, q, mid.UUID(), customer, ref)
	if err != nil {
		return err
	}
	if found && !last.Withdrawn && sameContent(shown, data) {
		return nil
	}
	data.NoticeKind = kind
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if at.IsZero() {
		at = db.BusinessTimeOf(q, time.Now())
	}
	_, err = billingfact.Record(ctx, q, billingfact.Fact{
		ID:         uuidutil.NewV7(),
		MerchantID: mid.UUID(), CustomerID: customer, EventType: notice.Updated, Data: raw, CreatedAt: at.UTC(),
	})
	return err
}

// AccessRenewal is an access-renewal notice, or its reminder, open for a
// customer: its content and when that was told.
type AccessRenewal struct {
	Ref    notice.Ref
	Data   models.NotificationData
	ToldAt time.Time
}

// OpenAccessRenewals are the access-renewal notices and reminders open for
// customer on products.
func OpenAccessRenewals(ctx context.Context, q *gen.Queries, customer uuid.UUID, products ...uuid.UUID) ([]AccessRenewal, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var open []AccessRenewal
	for _, product := range products {
		for _, kind := range []string{notice.AccessRenewalRequired, notice.AccessRenewalReminder} {
			rows, err := q.ListNoticeChanges(ctx, gen.ListNoticeChangesParams{MerchantID: mid.UUID(), CustomerID: customer, Kind: kind, Subject: billing.ProductID(product).String()})
			if err != nil {
				return nil, err
			}
			seen := map[string]bool{}
			for _, row := range rows {
				var data models.NotificationData
				if err := json.Unmarshal(row.Data, &data); err != nil {
					return nil, fmt.Errorf("notice history %s: %w", row.ID, err)
				}
				c, ok := notice.Of(row.EventType, data, row.ID)
				if !ok || !c.Ongoing() || seen[c.Key] {
					continue
				}
				seen[c.Key] = true
				if !c.Withdrawn {
					open = append(open, AccessRenewal{Ref: notice.AccessRenewal(product, kind, *data.EndedAt, strings.TrimPrefix(row.ID, "ntf_")), Data: data, ToldAt: row.OccurredAt})
				}
			}
		}
	}
	return open, nil
}

// Shows reports whether the notice already shows data.
func (a AccessRenewal) Shows(data models.NotificationData) bool { return sameContent(a.Data, data) }

// ResolveAccessRenewal resolves the access-renewal notices and reminders open
// for customer on products.
func ResolveAccessRenewal(ctx context.Context, q *gen.Queries, customer uuid.UUID, at time.Time, products ...uuid.UUID) error {
	open, err := OpenAccessRenewals(ctx, q, customer, products...)
	if err != nil {
		return err
	}
	refs := make([]notice.Ref, len(open))
	for i, a := range open {
		refs[i] = a.Ref
	}
	return Resolve(ctx, q, customer, at, refs...)
}

// Open reports whether the customer's notice is shown: the latest fact that
// changed it published it.
func Open(ctx context.Context, q *gen.Queries, customer uuid.UUID, ref notice.Ref) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	last, _, found, err := latest(ctx, q, mid.UUID(), customer, ref)
	return found && !last.Withdrawn, err
}

// latest is the notice's latest change on the log, with the content it
// carries; found is false when the log holds none.
func latest(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, ref notice.Ref) (notice.Change, models.NotificationData, bool, error) {
	subject := billing.InvoiceID(ref.Invoice).String()
	switch {
	case ref.Subscription != uuid.Nil:
		subject = billing.SubscriptionID(ref.Subscription).String()
	case ref.Product != uuid.Nil:
		subject = billing.ProductID(ref.Product).String()
	}
	rows, err := q.ListNoticeChanges(ctx, gen.ListNoticeChangesParams{MerchantID: merchantID, CustomerID: customer, Kind: ref.Kind, Subject: subject})
	if err != nil {
		return notice.Change{}, models.NotificationData{}, false, err
	}
	for _, row := range rows {
		var data models.NotificationData
		if err := json.Unmarshal(row.Data, &data); err != nil {
			return notice.Change{}, models.NotificationData{}, false, fmt.Errorf("notice history %s: %w", row.ID, err)
		}
		if c, ok := notice.Of(row.EventType, data, row.ID); ok && c.Key == ref.Key() {
			return c, data, true, nil
		}
	}
	return notice.Change{}, models.NotificationData{}, false, nil
}

func refOf(data models.NotificationData, kind string) (notice.Ref, bool) {
	switch {
	case !data.SubscriptionID.IsZero():
		return notice.Subscription(data.SubscriptionID.UUID(), kind), true
	case !data.InvoiceID.IsZero():
		return notice.Invoice(data.InvoiceID.UUID(), kind), true
	}
	return notice.Ref{}, false
}

// sameContent reports whether two notices show the same thing.
func sameContent(a, b models.NotificationData) bool {
	a.NoticeKind, b.NoticeKind = "", ""
	a.NoticeID, b.NoticeID = "", ""
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// The kinds an invoice's notices take: its collection's, and a renewal's
// authentication.
var collectionKinds = []string{notice.PaymentFailed, notice.UpdateMethod, notice.CollectionStopped}

// ResolveInvoice resolves the payment notices of an invoice that settled,
// closed or was voided, of only the kinds its state could have published;
// before is the invoice as it stood before that change. A failed collection
// leaves its count. A renewal's failed collection is told on its
// subscription's notices, which the subscription resolves as it leaves
// dunning: the invoice has none of its own. An authentication the invoice
// awaited is resolved while the log shows its notice open, the one evidence a
// retried attempt no longer holds.
func ResolveInvoice(ctx context.Context, d *db.DB, before gen.BillingInvoice) error {
	var refs []notice.Ref
	renewal := before.Origin == string(billing.InvoiceOriginSubscription)
	if !renewal && (before.DunningDeclinedAt != nil || before.DunningDeclines != nil && *before.DunningDeclines > 0 || before.DunningWait != nil) {
		for _, kind := range collectionKinds {
			refs = append(refs, notice.Invoice(before.ID, kind))
		}
	}
	q := d.Gen(ctx)
	auth := notice.Invoice(before.ID, notice.AuthenticationNeeded)
	open, err := Open(ctx, q, before.CustomerID, auth)
	if err != nil {
		return err
	}
	if open {
		refs = append(refs, auth)
	}
	return Resolve(ctx, q, before.CustomerID, db.BusinessTimeOf(q, time.Now()), refs...)
}
