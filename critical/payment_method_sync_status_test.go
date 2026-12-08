//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

func TestPaymentMethodSyncStatus(t *testing.T) {
	t.Run("OR-J15-S314/imported-and-dirty-payment-methods-re-pull-from-psp-and-transition-to-verified", func(t *testing.T) {
		c := newClaimWorld(t)

		customer := billing.CustomerID(uuid.New())
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1230"})
		start := c.now.Add(-12 * claimDay)
		schedule := c.p.core.AddSchedule(nmimock.Schedule{
			Vault:       vault,
			Plan:        "weekly",
			Amount:      "10.00",
			Days:        7,
			Created:     start,
			NextBilling: c.now.Add(2 * claimDay),
			Order:       "sync-" + vault,
		})
		c.p.core.AddScheduleSale(schedule, start)
		c.p.core.AddScheduleSale(schedule, start.Add(7*claimDay))
		require.NoError(t, c.p.persist(t.Context()))

		held := claimed{customer: customer, vault: vault, schedule: schedule, start: start}
		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{
				SourceID:        "card-imported",
				Customer:        customer,
				Rail:            "nmi",
				RailCustomerRef: vault,
				RailMethodRef:   c.p.core.Vault(vault).BillingID,
			}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(held, "legacy-sync", nil)},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		// Before provider verification runs, the imported stub is unverified.
		before, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), c.a.alpha, "ListPaymentMethods", customer, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, before.Items, 1)
		pmID := before.Items[0].ID
		require.Equal(t, billing.SyncStatusUnverified, before.Items[0].SyncStatus, "imported payment method stub starts unverified")
		require.Nil(t, before.Items[0].Card, "imported stub carries no provider card metadata yet")

		// Run provider verification; the vault read populates card metadata and marks it verified.
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.count(t, "payment_methods", "id = $2 AND sync_status = 'verified' AND sync_checked_at IS NOT NULL", pmID.UUID()) == 1
		}, 3*time.Minute, 100*time.Millisecond, "provider read verifies the imported payment method")

		verified, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), c.a.alpha, "ListPaymentMethods", customer, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, verified.Items, 1)
		require.Equal(t, billing.SyncStatusVerified, verified.Items[0].SyncStatus)
		require.NotNil(t, verified.Items[0].Card)
		require.Equal(t, "4242", *verified.Items[0].Card.Last4)
		require.Equal(t, 12, *verified.Items[0].Card.ExpMonth)
		require.Equal(t, 2030, *verified.Items[0].Card.ExpYear)

		// Simulate provider-side card rotation and mark the stored card dirty (unverified).
		c.p.core.EditVault(vault, func(v *nmimock.Vault) {
			v.Card.Last4 = "5555"
			v.Card.Exp = "1131"
		})
		require.NoError(t, c.p.persist(t.Context()))
		_, err = c.a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{c.a.schema, "payment_methods"}.Sanitize()+" SET sync_status = 'unverified' WHERE merchant_id = $1 AND id = $2",
			c.a.alpha.MerchantID().UUID(), pmID.UUID())
		require.NoError(t, err)

		dirty, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), c.a.alpha, "ListPaymentMethods", customer, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, dirty.Items, 1)
		require.Equal(t, billing.SyncStatusUnverified, dirty.Items[0].SyncStatus)

		// Request a fresh provider read and verify the dirty card restores ground truth from NMI.
		_, err = invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{
			PSP:       onlyPSP(t, c.a.alpha),
			Customers: []billing.CustomerID{customer},
		})
		require.NoError(t, err)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.count(t, "payment_methods", "id = $2 AND sync_status = 'verified' AND card_last4 = '5555'", pmID.UUID()) == 1
		}, 3*time.Minute, 100*time.Millisecond, "dirty payment method re-pulls ground truth and transitions back to verified")

		reverified, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), c.a.alpha, "ListPaymentMethods", customer, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, reverified.Items, 1)
		require.Equal(t, billing.SyncStatusVerified, reverified.Items[0].SyncStatus)
		require.NotNil(t, reverified.Items[0].Card)
		require.Equal(t, "5555", *reverified.Items[0].Card.Last4)
		require.Equal(t, 11, *reverified.Items[0].Card.ExpMonth)
		require.Equal(t, 2031, *reverified.Items[0].Card.ExpYear)
	})
}
