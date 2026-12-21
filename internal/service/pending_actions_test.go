package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
)

type stubPendingContactsDirectory struct {
	contacts map[uuid.UUID]identity.Contact
	calls    int
	seenIDs  []uuid.UUID
}

func (d *stubPendingContactsDirectory) Contacts(_ context.Context, _ billing.MerchantID, ids []uuid.UUID) (map[uuid.UUID]identity.Contact, error) {
	d.calls++
	d.seenIDs = append([]uuid.UUID(nil), ids...)
	out := make(map[uuid.UUID]identity.Contact, len(ids))
	for _, id := range ids {
		if c, ok := d.contacts[id]; ok {
			out[id] = c
		}
	}
	return out, nil
}

func (d *stubPendingContactsDirectory) Search(_ context.Context, _ billing.MerchantID, _ string, _ int) ([]identity.Contact, error) {
	return nil, nil
}

func (d *stubPendingContactsDirectory) SearchCustomers(_ context.Context, _ billing.MerchantID, _ string, _ int, _ identity.CustomerFilter) ([]identity.Contact, error) {
	return nil, nil
}

func TestPopulatePendingActionContactsBatchesLookup(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	c1 := billing.CustomerID(uuid.New())
	c2 := billing.CustomerID(uuid.New())
	cUnknown := billing.CustomerID(uuid.New())

	dir := &stubPendingContactsDirectory{
		contacts: map[uuid.UUID]identity.Contact{
			c1.UUID(): {CustomerID: c1.UUID(), Username: "alice", Email: "alice@example.com"},
			c2.UUID(): {CustomerID: c2.UUID(), Email: "bob@example.com"},
		},
	}
	svc := &Service{rt: &app.Runtime{Contacts: dir}}
	ctx := merchant.WithID(context.Background(), mid)

	items := []billing.PendingActionItem{
		{ID: "pop_1", CustomerID: &c1},
		{ID: "pop_2", CustomerID: &c1},
		{ID: "pop_3", CustomerID: &c2},
		{ID: "pop_4", CustomerID: &cUnknown},
		{ID: "pop_5", CustomerID: nil},
	}

	svc.populatePendingActionContacts(ctx, items)

	require.Equal(t, 1, dir.calls, "contacts must be batch-loaded in one lookup")
	require.Len(t, dir.seenIDs, 3, "duplicate and nil customer IDs must be deduplicated")

	require.NotNil(t, items[0].CustomerContact)
	require.Equal(t, "alice", *items[0].CustomerContact.Username)
	require.Equal(t, "alice@example.com", *items[0].CustomerContact.Email)
	require.NotNil(t, items[1].CustomerContact)
	require.Equal(t, "alice", *items[1].CustomerContact.Username)

	require.NotNil(t, items[2].CustomerContact)
	require.Nil(t, items[2].CustomerContact.Username)
	require.Equal(t, "bob@example.com", *items[2].CustomerContact.Email)

	require.Nil(t, items[3].CustomerContact)
	require.Nil(t, items[4].CustomerContact)
}

func TestPendingActionsPaginationLimitAndCursor(t *testing.T) {
	limit, err := PendingActionsPageSize.Limit(billing.PageRequest{})
	require.NoError(t, err)
	require.Equal(t, billing.PendingActionsDefaultLimit, limit)

	limit, err = PendingActionsPageSize.Limit(billing.PageRequest{Limit: billing.PendingActionsMaxLimit})
	require.NoError(t, err)
	require.Equal(t, billing.PendingActionsMaxLimit, limit)

	_, err = PendingActionsPageSize.Limit(billing.PageRequest{Limit: -1})
	require.ErrorIs(t, err, pagination.ErrInvalidLimit)

	_, err = PendingActionsPageSize.Limit(billing.PageRequest{Limit: billing.PendingActionsMaxLimit + 1})
	require.ErrorIs(t, err, pagination.ErrInvalidLimit)

	at, id, err := pagination.After("")
	require.NoError(t, err)
	require.Nil(t, at)
	require.Nil(t, id)

	_, _, err = pagination.After("not-a-valid-cursor")
	require.ErrorIs(t, err, pagination.ErrInvalidCursor)
}

func TestPendingActionsPaginationTiedNextAttemptAt(t *testing.T) {
	t1 := time.Date(2026, 12, 13, 12, 0, 0, 123456000, time.UTC)
	t2 := t1.Add(time.Minute)

	// Five rows with three tied on t1 and two tied on t2, sorted by (next_attempt_at ASC, id ASC).
	ids := []uuid.UUID{
		uuid.MustParse("00000000-0000-7000-8000-000000000001"),
		uuid.MustParse("00000000-0000-7000-8000-000000000002"),
		uuid.MustParse("00000000-0000-7000-8000-000000000003"),
		uuid.MustParse("00000000-0000-7000-8000-000000000004"),
		uuid.MustParse("00000000-0000-7000-8000-000000000005"),
	}
	all := []gen.ListPendingActionItemsRow{
		{BillingAction: gen.BillingAction{ID: ids[0], NextAttemptAt: t1}},
		{BillingAction: gen.BillingAction{ID: ids[1], NextAttemptAt: t1}},
		{BillingAction: gen.BillingAction{ID: ids[2], NextAttemptAt: t1}},
		{BillingAction: gen.BillingAction{ID: ids[3], NextAttemptAt: t2}},
		{BillingAction: gen.BillingAction{ID: ids[4], NextAttemptAt: t2}},
	}

	queryPage := func(cursor string, limit int) billing.ListPage[gen.ListPendingActionItemsRow] {
		afterAt, afterID, err := pagination.After(cursor)
		require.NoError(t, err)
		var matched []gen.ListPendingActionItemsRow
		for _, r := range all {
			if afterAt != nil {
				if r.BillingAction.NextAttemptAt.Before(*afterAt) {
					continue
				}
				if r.BillingAction.NextAttemptAt.Equal(*afterAt) && r.BillingAction.ID.String() <= afterID.String() {
					continue
				}
			}
			matched = append(matched, r)
			if len(matched) == int(PendingActionsPageSize.Fetch(limit)) {
				break
			}
		}
		return pagination.Cut(matched, limit, func(r gen.ListPendingActionItemsRow) any {
			return pagination.TimeID{At: r.BillingAction.NextAttemptAt.UTC(), ID: r.BillingAction.ID}
		})
	}

	// Walk all rows with limit=2 so a page boundary splits the tied t1 group.
	var seen []uuid.UUID
	cursor := ""
	for pageNum := 0; ; pageNum++ {
		page := queryPage(cursor, 2)
		for _, row := range page.Items {
			seen = append(seen, row.BillingAction.ID)
		}
		if pageNum < 2 {
			require.True(t, page.HasMore)
			require.NotEmpty(t, page.Next)
			cursor = page.Next
		} else {
			require.False(t, page.HasMore)
			require.Empty(t, page.Next)
			break
		}
	}
	require.Equal(t, ids, seen, "tied next_attempt_at rows must paginate strictly without drops or duplicates")
}

func TestPendingActionsTotalsFromSummary(t *testing.T) {
	usd := "USD"
	eur := "EUR"
	totals, err := pendingActionTotalsFromSummary([]gen.CountPendingActionCategoriesRow{
		{Category: string(billing.PendingActionCharge), Currency: &usd, ItemCount: 1200, TotalAmount: 12_500_000_000},
		{Category: string(billing.PendingActionCharge), Currency: &eur, ItemCount: 3, TotalAmount: 9_990_000},
		{Category: string(billing.PendingActionCharge), Currency: nil, ItemCount: 2, TotalAmount: 0},
		{Category: string(billing.PendingActionProviderWrite), Currency: nil, ItemCount: 14, TotalAmount: 0},
	})
	require.NoError(t, err)
	require.Len(t, totals, 4)

	// Priced charges sorted alphabetically by currency, then unpriced categories in display order.
	require.Equal(t, billing.PendingActionCharge, totals[0].Category)
	require.NotNil(t, totals[0].Currency)
	require.Equal(t, catalog.Currency("EUR"), *totals[0].Currency)
	require.Equal(t, 3, totals[0].Count)
	require.NotNil(t, totals[0].Amount)
	require.Equal(t, "9.99", totals[0].Amount.String())

	require.Equal(t, billing.PendingActionCharge, totals[1].Category)
	require.NotNil(t, totals[1].Currency)
	require.Equal(t, catalog.Currency("USD"), *totals[1].Currency)
	require.Equal(t, 1200, totals[1].Count)
	require.NotNil(t, totals[1].Amount)
	require.Equal(t, "12500", totals[1].Amount.String())

	require.Equal(t, billing.PendingActionCharge, totals[2].Category)
	require.Nil(t, totals[2].Currency)
	require.Nil(t, totals[2].Amount)
	require.Equal(t, 2, totals[2].Count)

	require.Equal(t, billing.PendingActionProviderWrite, totals[3].Category)
	require.Nil(t, totals[3].Currency)
	require.Nil(t, totals[3].Amount)
	require.Equal(t, 14, totals[3].Count)
}

func TestPendingActionsMaxPageWireSizeUnderClientCap(t *testing.T) {
	const clientMaxResponseBytes = 1 << 20 // remote.go maxResponseBytes (1 MiB)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cid := billing.CustomerID(uuid.New())
	sid := billing.SubscriptionID(uuid.New())
	iid := billing.InvoiceID(uuid.New())
	pid := billing.PSPID(uuid.New())
	pmid := billing.PaymentMethodID(uuid.New())
	incID := billing.IncidentID(uuid.New())
	rail := billing.RailNMI
	cur := catalog.Currency("USD")
	amt := catalog.Decimal("29.99")
	brand := "visa"
	last4 := "4242"
	name := "Example Customer Name"
	user := "example_customer_user"
	email := "customer.example@merchant-domain.example.com"
	approvedBy := "staff:operator@example.com"
	reason := strings.Repeat("resumed recurring recovery detail ", 6)
	cursor := pagination.Encode(pagination.TimeID{At: now, ID: uuid.New()})

	items := make([]billing.PendingActionItem, billing.PendingActionsMaxLimit)
	for i := range items {
		nextAt := now.Add(time.Duration(i) * time.Second)
		items[i] = billing.PendingActionItem{
			ID:                         billing.ProviderOperationID(uuid.New()).String(),
			Source:                     billing.PendingActionSourceAction,
			Category:                   billing.PendingActionCharge,
			Kind:                       "subscription_collection",
			Status:                     "pending",
			Origin:                     "system",
			Reason:                     reason,
			At:                         nextAt,
			NextAttemptAt:              &nextAt,
			CustomerID:                 &cid,
			CustomerContact:            &billing.CustomerContact{Name: &name, Username: &user, Email: &email},
			SubscriptionID:             &sid,
			InvoiceID:                  &iid,
			PSPID:                      &pid,
			Rail:                       &rail,
			Amount:                     &amt,
			Currency:                   &cur,
			PaymentMethodID:            &pmid,
			PaymentMethod:              &billing.PendingActionPaymentMethod{ID: &pmid, Brand: &brand, Last4: &last4},
			Approved:                   true,
			ApprovedAt:                 &now,
			ApprovedBy:                 &approvedBy,
			BlockedBy:                  &incID,
			Blockers:                   []billing.PendingActionBlocker{billing.BlockerReadonly, billing.BlockerLimited, billing.BlockerDestructiveDisarmed},
			CanApprove:                 true,
			CanDiscard:                 true,
			RequiresDestructiveConfirm: true,
		}
	}

	resp := billing.PendingActions{
		At: now,
		Controls: billing.PendingActionControls{
			Writes:           "readonly",
			DestructiveArmed: false,
			BookArmed:        true,
		},
		Items:      items,
		HasMore:    true,
		NextCursor: &cursor,
		Totals: []billing.PendingActionTotal{
			{Category: billing.PendingActionCharge, Count: 5000, Currency: &cur, Amount: &amt},
		},
	}

	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	require.Less(t, len(raw), clientMaxResponseBytes, "max-limit pending-actions page must stay well under remote client 1 MiB response cap")
}

func TestPendingActionApprovalUsesActualHold(t *testing.T) {
	merchantID, disarmedHold, otherHold, admission := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	row := gen.BillingAction{
		ID: uuid.New(), MerchantID: merchantID, IntentType: intents.TypeMethodDelete,
		Origin: string(intents.OriginAdmin), Status: intents.StatusPending,
		BlockedBy: &otherHold, DestructiveActionID: &admission,
	}
	svc := &Service{}
	current := controls.Controls{Writes: controls.ReadOnly, BookArmed: true}
	item, err := svc.pendingActionFromRow(t.Context(), nil, merchantID, row, false, current, &disarmedHold, nil)
	require.NoError(t, err)
	require.False(t, item.CanApprove)
	require.False(t, item.RequiresDestructiveConfirm)

	row.BlockedBy = &disarmedHold
	item, err = svc.pendingActionFromRow(t.Context(), nil, merchantID, row, false, current, &disarmedHold, nil)
	require.NoError(t, err)
	require.True(t, item.CanApprove)
	require.True(t, item.RequiresDestructiveConfirm)

	approvedAt := time.Now()
	row.ApprovedAt = &approvedAt
	row.BlockedBy = &otherHold
	item, err = svc.pendingActionFromRow(t.Context(), nil, merchantID, row, false, current, &disarmedHold, nil)
	require.NoError(t, err)
	require.True(t, item.Approved)
	require.False(t, item.CanApprove)
	require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly}, item.Blockers)
}
