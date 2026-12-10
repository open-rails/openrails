package service

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchant"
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

func (d *stubPendingContactsDirectory) SearchCustomers(_ context.Context, _ billing.MerchantID, _ string, _ int) ([]identity.Contact, error) {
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
