//go:build integration

package critical_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// TestPriceKeyEdits: a price key's revision is read from its versions and
// their edits; an edit naming one it no longer has is refused, and a PSP
// link states its rail and only that rail's ids.
func TestPriceKeyEdits(t *testing.T) {
	t.Run("OR-J05-S19/two-concurrent-edits-of-one-price-admit-one", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		product, err := invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "edited", DisplayName: "Edited"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](ctx, a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "pass", Currency: "USD", Kind: catalog.PriceFixed,
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(9_990_000), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		read := price.Revision

		// Both read the key at one revision: one archives the version, the
		// other writes the next.
		edits := []func() error{
			func() error {
				_, err := invoke[*billing.Price](ctx, a.alphaRemote, "UpdatePrice", price.ID, billing.UpdatePriceParams{Archived: catalog.Value(true), ExpectedRevision: &read})
				return err
			},
			func() error {
				_, err := invoke[*billing.Price](ctx, a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "pass", Currency: "USD", Kind: catalog.PriceFixed, ExpectedRevision: &read,
					FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_990_000), AccessDurationHours: ptr(24)}})
				return err
			},
		}
		start := make(chan struct{})
		results := make(chan error, len(edits))
		for _, edit := range edits {
			go func() {
				<-start
				results <- edit()
			}()
		}
		close(start)
		var refused []error
		for range edits {
			if err := <-results; err != nil {
				refused = append(refused, err)
			}
		}
		require.Len(t, refused, 1, "one edit lands, the other read a revision the key moved past")
		failure := requireCode(t, refused[0], billing.CodeRevisionMismatch)

		versions, err := invoke[*billing.ListPage[billing.Price]](ctx, a.alphaRemote, "ListPrices", billing.PriceListParams{ProductKey: "edited", Key: "pass"})
		require.NoError(t, err)
		require.NotEmpty(t, versions.Items)
		now := versions.Items[0].Revision
		require.Greater(t, now, read)
		require.EqualValues(t, now, whole(t, failure.Metadata["revision"]), "the refusal names the key's revision")
		live := 0
		for _, v := range versions.Items {
			require.Equal(t, now, v.Revision, "every version reads its key's revision")
			if !v.Archived {
				live++
			}
		}
		if len(versions.Items) == 1 {
			require.Zero(t, live, "the archive landed alone")
		} else {
			require.Len(t, versions.Items, 2)
			require.Equal(t, 1, live, "the new version landed alone")
		}
	})

	t.Run("OR-J05-S20/an-edit-after-a-psp-link-change-is-refused", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		ctx := t.Context()
		product, err := invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "linked", DisplayName: "Linked", Entitlements: []string{"linked:member"}})
		require.NoError(t, err)
		terms := billing.CreateProviderPriceParams{ProductID: product.ID, PSP: "ccbill", RecurringBillingOptionID: "0000000041",
			Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)}
		earlier := terms
		earlier.Key, earlier.Archived = "earlier-monthly", true
		old, err := invoke[*billing.Price](ctx, a.alphaRemote, "CreateProviderPrice", earlier)
		require.NoError(t, err)
		require.NotNil(t, old.Provider)
		read := old.Revision

		// A new key mirroring the same billing option takes the archived key's
		// link: the archived version's links change in place.
		later := terms
		later.Key = "monthly"
		_, err = invoke[*billing.Price](ctx, a.alphaRemote, "CreateProviderPrice", later)
		require.NoError(t, err)
		var linked bool
		require.NoError(t, a.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+pgx.Identifier{a.schema, "price_psp_bindings"}.Sanitize()+" b JOIN "+
			pgx.Identifier{a.schema, "prices"}.Sanitize()+" p ON p.merchant_id = b.merchant_id AND p.id = b.price_id WHERE p.merchant_id = $1 AND p.public_id = $2)",
			a.alpha.MerchantID().UUID(), old.ID.String()).Scan(&linked))
		require.False(t, linked, "the archived key gave its link up")
		moved, err := invoke[*billing.Price](ctx, a.alphaRemote, "GetPrice", old.ID)
		require.NoError(t, err)
		require.Greater(t, moved.Revision, read, "a PSP link change moves its key's revision")
		require.Equal(t, old.Version, moved.Version, "in place: no new version")

		_, err = invoke[*billing.Price](ctx, a.alphaRemote, "UpdatePrice", old.ID, billing.UpdatePriceParams{Archived: catalog.Value(false), ExpectedRevision: &read})
		failure := requireCode(t, err, billing.CodeRevisionMismatch)
		require.EqualValues(t, moved.Revision, whole(t, failure.Metadata["revision"]))
		kept, err := invoke[*billing.Price](ctx, a.alphaRemote, "GetPrice", old.ID)
		require.NoError(t, err)
		require.True(t, kept.Archived)
		require.Equal(t, moved.Revision, kept.Revision)

		_, err = invoke[*billing.Price](ctx, a.alphaRemote, "UpdatePrice", old.ID, billing.UpdatePriceParams{Archived: catalog.Value(true), ExpectedRevision: &moved.Revision})
		require.NoError(t, err, "the revision read after the change is current")
	})

	t.Run("OR-J05-S21/a-psp-link-states-its-rail-and-only-its-ids", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		ctx := t.Context()
		product, err := invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "railed", DisplayName: "Railed", Entitlements: []string{"railed:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](ctx, a.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "monthly", PSP: "ccbill",
			FlexID: "critical-railed-flex", RecurringBillingOptionID: "0000000042", Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)

		bindings, prices := pgx.Identifier{a.schema, "price_psp_bindings"}.Sanitize(), pgx.Identifier{a.schema, "prices"}.Sanitize()
		merchantID := a.alpha.MerchantID().UUID()
		where := " WHERE merchant_id = $1 AND price_id = (SELECT id FROM " + prices + " WHERE merchant_id = $1 AND public_id = $2)"
		var rail string
		require.NoError(t, a.pool.QueryRow(ctx, "SELECT rail FROM "+bindings+where, merchantID, price.ID.String()).Scan(&rail))
		require.Equal(t, "ccbill", rail, "the link states its PSP's rail")

		refused := func(set, code, constraint string) {
			t.Helper()
			_, err := a.pool.Exec(ctx, "UPDATE "+bindings+" SET "+set+where, merchantID, price.ID.String())
			var pgErr *pgconn.PgError
			require.True(t, errors.As(err, &pgErr), "%s: %v", set, err)
			require.Equal(t, code, pgErr.Code, set)
			require.Equal(t, constraint, pgErr.ConstraintName, set)
		}
		// Another rail's id on a CCBill link, or none of its own.
		refused("plan_id = 'nmi-plan'", "23514", "price_psp_bindings_ccbill_check")
		refused("price_ref = 'price_critical'", "23514", "price_psp_bindings_ccbill_check")
		refused("plan_pda = 'De1egAFMkMWZSN5rYXRj9CAdheBamobVNubTsi9avR44'", "23514", "price_psp_bindings_ccbill_check")
		refused("recurring_billing_option_id = NULL, flex_id = NULL", "23514", "price_psp_bindings_ccbill_check")
		// NMI's shape, stated on a CCBill PSP: the rail is the PSP's.
		refused("rail = 'nmi', plan_id = 'nmi-plan', recurring_billing_option_id = NULL, flex_id = NULL", "23503", "price_psp_bindings_psp_id_rail_fkey")
		// Either CCBill id alone is a CCBill link: imported prices carry only
		// the billing option.
		_, err = a.pool.Exec(ctx, "UPDATE "+bindings+" SET flex_id = NULL"+where, merchantID, price.ID.String())
		require.NoError(t, err)
	})
}
