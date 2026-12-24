//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/stretchr/testify/require"
)

func publicGrant(t *testing.T, a *authorityWorld, key string, hours int) billing.EntitlementGrant {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"library:read"}})
	require.NoError(t, err)
	grants, err := a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), ProductID: product.ID, Hours: ptr(hours), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey(key))
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Equal(t, product.ID, grants[0].ProductID)
	require.Equal(t, billing.EntitlementGrantSourceGrant, grants[0].SourceType)
	return grants[0]
}

// atMicrosecond moves the world's clock to its next whole microsecond, the
// precision PostgreSQL stores, before any domain fact.
func atMicrosecond(w *world) {
	w.clock.advanceTo(w.clock.Now().Truncate(time.Microsecond).Add(time.Microsecond))
}

func publicAccess(t *testing.T, a *authorityWorld, at time.Time, expected bool) {
	t.Helper()
	check, err := a.alphaRemote.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Entitlements: []string{"library:read", "never:granted"}, At: at})
	require.NoError(t, err)
	require.Equal(t, expected, check.Entitlements["library:read"], at.String())
	require.False(t, check.Entitlements["never:granted"])
}

func TestPublicEntitlements(t *testing.T) {
	t.Run("OR-J38-S96/consumable-purchases-do-not-report-duplicate-ownership", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		consumable, price := publicSale(t, a, "repeat-consumable", amount("5 USD"), nil)
		unique, uniquePrice := publicSale(t, a, "duplicate-unique", amount("5 USD"), nil)
		buy := func(price billing.PriceID, key string) billing.Invoice {
			t.Helper()
			input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(5_000_000)), Reusable: ptr(false),
				Payment: &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := paidCheckoutInvoice(t, a, raw)
			require.Equal(t, billing.InvoicePaid, invoice.Status)
			return invoice
		}
		first := buy(price.ID, "consumable-first")
		second := buy(price.ID, "consumable-second")
		require.NotEqual(t, first.ID, second.ID)
		owned := buy(uniquePrice.ID, "unique-first")
		buy(uniquePrice.ID, "unique-second")
		customer := owned.CustomerID.UUID()
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		convergeCustomer := func() []billing.Incident {
			t.Helper()
			_, err := converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
			require.NoError(t, err)
			return incidentsOf(t, a.alpha, incidents.DriftDuplicateBilling, "ownership", "")
		}
		require.Empty(t, convergeCustomer())
		windows, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{owned.CustomerID}, ProductIDs: []billing.ProductID{consumable.ID}, LiveOnly: true})
		require.NoError(t, err)
		require.Len(t, windows.Items, 2)
		_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", unique.ID, billing.UpdateProductParams{Ownership: catalog.Value(catalog.OwnershipUnique)})
		require.NoError(t, err)
		twice := convergeCustomer()
		require.Len(t, twice, 1)
		require.Contains(t, twice[0].ItemKey, unique.ID.UUID().String())
		journal.money(t, 4, 2000)
	})

	t.Run("OR-J27-S01/purchase-and-grant-overlap-counts-once", func(t *testing.T) {
		a, p := newPaymentWorld(t, atMicrosecond)
		_, price := publicSale(t, a, "purchased-day", amount("9.99 USD"), ptr(24))
		invoice := publicPurchase(t, a, p, price.ID, 1, 9_990_000, "overlap-purchase")
		start := a.clock.Now()
		a.clock.Advance(12 * time.Hour)
		grant := publicGrant(t, a, "overlapping-comp", 24)
		sameInstant(t, start.Add(12*time.Hour), grant.StartsAt)
		sameInstant(t, start.Add(36*time.Hour), *grant.EndsAt)
		for _, hours := range []int{0, 12, 24, 35} {
			publicAccess(t, a, start.Add(time.Duration(hours)*time.Hour), true)
		}
		publicAccess(t, a, start.Add(36*time.Hour), false)
		a.clock.Advance(24 * time.Hour)
		tenure, err := invoke[*billing.AccessTenure](t.Context(), a.alphaRemote, "GetAccessTenure", invoice.CustomerID, billing.GetAccessTenureParams{Entitlements: []string{"library:read"}})
		require.NoError(t, err)
		require.EqualValues(t, 129600, tenure.Seconds["library:read"], "36 hours, not the sum of two overlapping 24-hour sources")
	})
	t.Run("OR-J27-S02/revoking-one-source-preserves-the-other", func(t *testing.T) {
		a, _ := newPaymentWorld(t, atMicrosecond)
		first := publicGrant(t, a, "short-source", 24)
		second := publicGrant(t, a, "surviving-source", 48)
		a.clock.Advance(time.Hour)
		{
			_, err := a.alphaRemote.Entitlements().Revoke(t.Context(), first.ID, billing.RevokeEntitlementGrantParams{Reason: "One complimentary source ends"})
			require.NoError(t, err)
		}
		granter, revoker := accessRevoker(t, a, first.ID.UUID())
		require.NotNil(t, granter)
		require.Equal(t, *granter, revoker, "the revoke's destructive action names the staff member who made it, as the grant does")
		publicAccess(t, a, a.clock.Now(), true)
		publicAccess(t, a, first.StartsAt.Add(24*time.Hour), true)
		publicAccess(t, a, *second.EndsAt, false)
		rows, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alphaRemote, "ListEntitlementGrants", billing.EntitlementGrantListParams{IDs: []billing.EntitlementGrantID{first.ID, second.ID}})
		require.NoError(t, err)
		require.Len(t, rows.Items, 2)
		for _, row := range rows.Items {
			if row.ID == first.ID {
				require.NotNil(t, row.RevokedAt)
				require.Equal(t, ptr("One complimentary source ends"), row.RevokeReason, "a free grant's revoke keeps the staff reason, as every source's does")
			} else {
				require.Equal(t, second.ID, row.ID)
				require.Nil(t, row.RevokedAt)
			}
		}

		// A dated revoke from an incident also revokes the grant, names the
		// person who approved it, and stays revoked through re-projection.
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		asOf := second.StartsAt.Add(30 * time.Minute).UTC().Truncate(time.Second)
		offers := recommend.RevokeAccessOffer(second.ID.UUID().String(), asOf.Format(time.RFC3339))
		evidence, err := json.Marshal(offers.Map())
		require.NoError(t, err)
		var incident gen.BillingIncident
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			incident, err = incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{Merchant: a.alpha.MerchantID().UUID(), Type: incidents.AccessUnjustified,
				Subject: "product_access:" + second.ID.UUID().String(), Evidence: evidence})
			return err
		}))
		_, err = invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, a), "ActOnIncident", billing.IncidentID(incident.ID), incidents.ActionRevokeAccess, billing.IncidentActionParams{Reason: "dated revoke"})
		require.NoError(t, err)
		datedRevoke := func() {
			t.Helper()
			granter, revoker := accessRevoker(t, a, second.ID.UUID())
			require.NotNil(t, granter)
			require.Equal(t, a.alice.ID, revoker, "the dated revoke's destructive action names the person who approved it, not the grant's maker")
			var revokedAt time.Time
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT revoked_at FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				a.alpha.MerchantID().UUID(), second.ID.UUID()).Scan(&revokedAt))
			require.True(t, revokedAt.Equal(asOf), "the window is revoked at as_of: %s", revokedAt)
			publicAccess(t, a, a.clock.Now(), false)
		}
		datedRevoke()
		customer := uuid.MustParse(a.alice.ID)
		_, err = converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
		require.NoError(t, err)
		datedRevoke()
	})
	t.Run("OR-J27-S19/a-pass-bought-during-a-comp-starts-at-once-and-survives-its-revoke", func(t *testing.T) {
		a, p := newPaymentWorld(t, atMicrosecond)
		product, price := publicSale(t, a, "comp-and-pass", amount("9.99 USD"), ptr(24))
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		granted, err := a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(48), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("comp"))
		require.NoError(t, err)
		require.Len(t, granted, 1)
		a.clock.Advance(time.Hour)
		purchasedAt := a.clock.Now()
		publicPurchase(t, a, p, price.ID, 1, 9_990_000, "pass-during-comp")
		windows, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alphaRemote, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{customer}, ProductIDs: []billing.ProductID{product.ID}})
		require.NoError(t, err)
		require.Len(t, windows.Items, 3, "the comp's used hour, the pass, and the comp's rest after the pass")
		var pass, rest billing.EntitlementGrant
		for _, window := range windows.Items {
			switch {
			case window.SourceType == billing.EntitlementGrantSourcePurchase:
				pass = window
			case window.ID != granted[0].ID:
				rest = window
			}
		}
		require.NotNil(t, pass.EndsAt)
		sameInstant(t, purchasedAt, pass.StartsAt)
		sameInstant(t, purchasedAt.Add(24*time.Hour), *pass.EndsAt)
		require.Equal(t, "moved:"+granted[0].ID.String(), rest.SourceID)
		sameInstant(t, *pass.EndsAt, rest.StartsAt)
		{
			_, err := a.alphaRemote.Entitlements().Revoke(t.Context(), rest.ID, billing.RevokeEntitlementGrantParams{Reason: "Comp withdrawn"})
			require.NoError(t, err)
		}
		publicAccess(t, a, a.clock.Now(), true)
		windows, err = invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alphaRemote, "ListEntitlementGrants", billing.EntitlementGrantListParams{IDs: []billing.EntitlementGrantID{pass.ID}})
		require.NoError(t, err)
		require.Len(t, windows.Items, 1)
		same(t, pass, windows.Items[0], "revoking the comp leaves the paid window unchanged")
		require.Zero(t, accessEndedNotices(t, a.world, customer))
	})
	windowsOf := func(t *testing.T, a *authorityWorld, product billing.ProductID) map[string]billing.EntitlementGrant {
		t.Helper()
		page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alphaRemote, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{customerOf(a.alice)}, ProductIDs: []billing.ProductID{product}})
		require.NoError(t, err)
		out := map[string]billing.EntitlementGrant{}
		for _, w := range page.Items {
			out[w.SourceID] = w
		}
		return out
	}
	t.Run("OR-J27-S21/a-paid-pass-moves-the-comp-time-it-overlaps-after-it", func(t *testing.T) {
		t.Run("a-started-comp-resumes-after-the-pass", func(t *testing.T) {
			const day = 24 * time.Hour
			a, p := newPaymentWorld(t, atMicrosecond)
			product, price := publicSale(t, a, "month-comp-then-pass", amount("9.99 USD"), ptr(30*24))
			customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
			compAt := a.clock.Now()
			comp, err := a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(30 * 24), Reason: billing.GrantReasonComp, Note: ptr("Welcome month")}}, openrails.WithIdempotencyKey("month-comp"))
			require.NoError(t, err)
			require.Len(t, comp, 1)
			a.clock.Advance(10 * day)
			paidAt := a.clock.Now()
			publicPurchase(t, a, p, price.ID, 1, 9_990_000, "pass-ten-days-into-comp")
			paidEnd := paidAt.Add(30 * day)
			end := paidEnd.Add(20 * day)
			publicAccess(t, a, paidAt.Add(-time.Second), true)
			publicAccess(t, a, paidEnd.Add(-time.Second), true)
			publicAccess(t, a, paidEnd.Add(10*day), true)
			publicAccess(t, a, end.Add(-time.Microsecond), true)
			publicAccess(t, a, end, false)

			windows := windowsOf(t, a, product.ID)
			require.Len(t, windows, 3)
			used := windows[comp[0].SourceID]
			require.Equal(t, comp[0].ID, used.ID)
			sameInstant(t, compAt, used.StartsAt)
			sameInstant(t, paidAt, *used.EndsAt, "the comp's window ends where the pass begins")
			rest, ok := windows["moved:"+comp[0].ID.String()]
			require.True(t, ok, "the comp's unused 20 days move after the pass")
			require.Equal(t, billing.EntitlementGrantSourceGrant, rest.SourceType)
			sameInstant(t, paidEnd, rest.StartsAt)
			sameInstant(t, end, *rest.EndsAt)
			require.Equal(t, ptr(billing.GrantReasonComp), rest.GrantReason)
			require.Equal(t, ptr("Welcome month"), rest.Note)
			require.Zero(t, accessEndedNotices(t, a.world, customer))
		})
		t.Run("a-comp-queued-behind-a-pass-moves-whole-after-the-next-pass", func(t *testing.T) {
			a, p := newPaymentWorld(t, atMicrosecond)
			product, price := publicSale(t, a, "pass-comp-pass", amount("9.99 USD"), ptr(24))
			customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
			firstAt := a.clock.Now()
			publicPurchase(t, a, p, price.ID, 1, 9_990_000, "first-pass")
			comp, err := a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(48), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("queued-comp"))
			require.NoError(t, err)
			require.Len(t, comp, 1)
			sameInstant(t, firstAt.Add(24*time.Hour), comp[0].StartsAt, "a comp queues after the paid pass")
			a.clock.Advance(time.Hour)
			publicPurchase(t, a, p, price.ID, 1, 9_990_000, "second-pass")
			end := firstAt.Add(96 * time.Hour)
			publicAccess(t, a, end.Add(-time.Microsecond), true)
			publicAccess(t, a, end, false)
			windows := windowsOf(t, a, product.ID)
			require.Len(t, windows, 3)
			moved := windows[comp[0].SourceID]
			require.Equal(t, comp[0].ID, moved.ID, "a comp not yet started moves as itself")
			sameInstant(t, firstAt.Add(48*time.Hour), moved.StartsAt)
			sameInstant(t, end, *moved.EndsAt)
			replay, err := a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(48), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("queued-comp"))
			require.NoError(t, err, "the moved comp still replays under its key")
			require.Equal(t, comp[0].ID, replay[0].ID)
		})
	})
	t.Run("OR-J27-S30/a-comp-given-to-a-subscriber-moves-past-each-paid-renewal", func(t *testing.T) {
		const month = 30 * 24 * time.Hour
		a, p, sub := purchasedMembershipWith(t, 30*24, atMicrosecond)
		enableLifecycleMaintenance(t, a)
		fleet := quietFleet(t, a.world)
		due := *sub.CurrentPeriodEndsAt
		addon, addonPrice := createItemCatalogProductPrice(t, a.alpha, "renewing-addon", "Renewing add-on", "USD", 5_000_000, ptr(30*24), nil, nil, nil, 0, []string{"addon:renewing"}, nil)
		_, err := a.alpha.Subscriptions().CreateItem(t.Context(), sub.ID, billing.AddSubscriptionItemParams{
			PriceID: addonPrice.ID, ProrationBehavior: "none", Reason: "Attach the add-on",
		}, openrails.WithIdempotencyKey("attach-renewing-addon"))
		require.NoError(t, err)
		a.clock.Advance(48 * time.Hour)
		addonComp, err := a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{
			CustomerID: sub.CustomerID, ProductID: addon.ID, Hours: ptr(48), Reason: billing.GrantReasonComp,
		}}, openrails.WithIdempotencyKey("renewing-addon-comp"))
		require.NoError(t, err)
		require.Len(t, addonComp, 1)
		sameInstant(t, due, addonComp[0].StartsAt)
		comp, err := a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: sub.CustomerID, ProductID: sub.ProductID, Hours: ptr(48), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("renewing-comp"))
		require.NoError(t, err)
		require.Len(t, comp, 1)
		sameInstant(t, due, comp[0].StartsAt)
		// These grants overlap the first renewal and keep their original dates.
		fixedEnd := due.Add(24 * time.Hour)
		fixed, err := a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: sub.CustomerID, ProductID: sub.ProductID, EndsAt: &fixedEnd, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("fixed-renewing-comp"))
		require.NoError(t, err)
		require.Len(t, fixed, 1)
		decl := billing.DeclaredAdminGrant{Customer: sub.CustomerID, Product: sub.ProductID, SourceID: "legacy-renewing-comp", StartsAt: *sub.CurrentPeriodStartsAt, EndsAt: &fixedEnd}
		res, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: a.clock.Now(), AdminGrants: []billing.DeclaredAdminGrant{decl}})
		require.NoError(t, err)
		require.Equal(t, []string{decl.SourceID}, res.Imported)
		var imported billing.EntitlementGrant
		for _, w := range windowsOf(t, a, sub.ProductID) {
			if w.GrantReason != nil && *w.GrantReason == billing.GrantReasonImport {
				imported = w
			}
		}
		require.NotEmpty(t, imported.SourceID)

		for range 2 {
			a.clock.advanceTo(due)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			paidEnd := due.Add(month)
			eventually(t, func() bool {
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && current.Status == billing.SubscriptionActive && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.Equal(paidEnd)
			}, 20*time.Second, 20*time.Millisecond, "the paid renewal advances the period")
			windows := windowsOf(t, a, sub.ProductID)
			moved := windows[comp[0].SourceID]
			require.Equal(t, comp[0].ID, moved.ID)
			require.NotNil(t, moved.EndsAt)
			sameInstant(t, paidEnd, moved.StartsAt)
			sameInstant(t, paidEnd.Add(48*time.Hour), *moved.EndsAt)
			movedAddon := windowsOf(t, a, addon.ID)[addonComp[0].SourceID]
			require.Equal(t, addonComp[0].ID, movedAddon.ID)
			require.NotNil(t, movedAddon.EndsAt)
			sameInstant(t, paidEnd, movedAddon.StartsAt)
			sameInstant(t, paidEnd.Add(48*time.Hour), *movedAddon.EndsAt)
			for _, grant := range []billing.EntitlementGrant{fixed[0], imported} {
				unchanged := windows[grant.SourceID]
				require.Equal(t, grant.ID, unchanged.ID)
				require.NotNil(t, unchanged.EndsAt)
				sameInstant(t, grant.StartsAt, unchanged.StartsAt)
				sameInstant(t, fixedEnd, *unchanged.EndsAt)
			}
			due = paidEnd
		}
		require.Len(t, p.effects(t), 3, "the purchase and two renewals")
		canceled, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Cancel at period end"})
		require.NoError(t, err)
		require.True(t, canceled.CancelAtPeriodEnd)
		require.NotNil(t, canceled.CurrentPeriodEndsAt)
		sameInstant(t, due, *canceled.CurrentPeriodEndsAt)
		compEnd := due.Add(48 * time.Hour)
		for _, at := range []time.Time{due.Add(-time.Microsecond), due, compEnd.Add(-time.Microsecond), compEnd} {
			check, err := a.alphaRemote.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}, At: at})
			require.NoError(t, err)
			require.Equal(t, at.Before(compEnd), check.Entitlements["membership:paid"], at.String())
		}
	})
	t.Run("OR-J27-S31/a-late-renewal-payment-moves-only-the-unused-comp-time", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 30*24, atMicrosecond, dunningPolicy(billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessKeep}))
		enableLifecycleMaintenance(t, a)
		fleet := quietFleet(t, a.world)
		due := *sub.CurrentPeriodEndsAt
		a.clock.Advance(48 * time.Hour)
		comp, err := a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: sub.CustomerID, ProductID: sub.ProductID, Hours: ptr(48), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("late-renewing-comp"))
		require.NoError(t, err)
		require.Len(t, comp, 1)
		sameInstant(t, due, comp[0].StartsAt)

		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		dunnedOnce(t, a, sub.ID)
		a.clock.advanceTo(due.Add(12 * time.Hour))
		settledAt := a.clock.Now()
		p.core.SetDecline("4242", "")
		invoice := myRenewalInvoice(t, a, sub.ID)
		status, raw := payMyRenewal(t, a, invoice, chargedCard(t, a, sub), "late-renewal-comp-payment")
		require.Equal(t, http.StatusOK, status, string(raw))
		paid := subscriptionState(t, a, sub.ID, "active")
		require.Nil(t, paid.Dunning)
		require.NotNil(t, paid.CurrentPeriodEndsAt)
		paidEnd := due.Add(30 * 24 * time.Hour)
		sameInstant(t, paidEnd, *paid.CurrentPeriodEndsAt)

		windows := windowsOf(t, a, sub.ProductID)
		used := windows[comp[0].SourceID]
		require.Equal(t, comp[0].ID, used.ID)
		require.NotNil(t, used.EndsAt)
		sameInstant(t, due, used.StartsAt)
		sameInstant(t, settledAt, *used.EndsAt)
		rest, ok := windows["moved:"+comp[0].ID.String()]
		require.True(t, ok, "the unused comp time moves after the renewed period")
		require.Equal(t, ptr(billing.GrantReasonComp), rest.GrantReason)
		require.NotNil(t, rest.EndsAt)
		sameInstant(t, paidEnd, rest.StartsAt)
		sameInstant(t, paidEnd.Add(36*time.Hour), *rest.EndsAt)
	})
	// A replay of a free grant compares the request as first made, not the
	// window a paid pass has moved since: the end it named, or its length.
	compReplay := func(t *testing.T, key string) (a *authorityWorld, grant func(ends *time.Time, hours *int) ([]billing.EntitlementGrant, error), pass func(), windowOf func(billing.EntitlementGrantID) billing.EntitlementGrant, count func() int) {
		a, p := newPaymentWorld(t, atMicrosecond)
		product, price := publicSale(t, a, key, amount("9.99 USD"), ptr(24))
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		grant = func(ends *time.Time, hours *int) ([]billing.EntitlementGrant, error) {
			return a.alphaRemote.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID, EndsAt: ends, Hours: hours, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey(key+"-comp"))
		}
		pass = func() { publicPurchase(t, a, p, price.ID, 1, 9_990_000, key+"-pass") }
		windowOf = func(id billing.EntitlementGrantID) billing.EntitlementGrant {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alphaRemote, "ListEntitlementGrants", billing.EntitlementGrantListParams{IDs: []billing.EntitlementGrantID{id}})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			return page.Items[0]
		}
		count = func() int {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alphaRemote, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{customer}, ProductIDs: []billing.ProductID{product.ID}})
			require.NoError(t, err)
			return len(page.Items)
		}
		return a, grant, pass, windowOf, count
	}
	t.Run("OR-J27-S26/a-fixed-end-comp-a-pass-moved-replays-under-the-end-it-was-granted-with", func(t *testing.T) {
		a, grant, pass, windowOf, count := compReplay(t, "fixed-comp")
		grantedAt := a.clock.Now()
		end := grantedAt.Add(48 * time.Hour)
		comp, err := grant(&end, nil)
		require.NoError(t, err)
		require.Len(t, comp, 1)
		// A pass bought as the comp starts moves the whole comp after it.
		pass()
		moved := windowOf(comp[0].ID)
		sameInstant(t, grantedAt.Add(24*time.Hour), moved.StartsAt, "the comp moved after the pass")
		sameInstant(t, end.Add(24*time.Hour), *moved.EndsAt)

		replay, err := grant(&end, nil)
		require.NoError(t, err, "the replay names the end the comp was granted with")
		require.Len(t, replay, 1)
		require.Equal(t, comp[0].ID, replay[0].ID, "the replay answers the original grant")
		sameInstant(t, moved.StartsAt, replay[0].StartsAt)
		sameInstant(t, *moved.EndsAt, *replay[0].EndsAt)
		require.Equal(t, 2, count(), "the pass and the comp: the replay granted nothing")

		_, err = grant(moved.EndsAt, nil)
		requireCode(t, err, billing.CodeIdempotencyKeyReused)
		_, err = grant(nil, ptr(48))
		requireCode(t, err, billing.CodeIdempotencyKeyReused)
	})
	t.Run("OR-J27-S27/an-hours-comp-a-pass-moved-replays-by-its-length-and-not-by-an-end", func(t *testing.T) {
		a, grant, pass, windowOf, count := compReplay(t, "hours-comp")
		grantedAt := a.clock.Now()
		comp, err := grant(nil, ptr(48))
		require.NoError(t, err)
		require.Len(t, comp, 1)
		pass()
		moved := windowOf(comp[0].ID)
		sameInstant(t, grantedAt.Add(24*time.Hour), moved.StartsAt, "the comp moved after the pass")
		sameInstant(t, grantedAt.Add(72*time.Hour), *moved.EndsAt)

		replay, err := grant(nil, ptr(48))
		require.NoError(t, err, "a move keeps the hours the comp was granted for")
		require.Len(t, replay, 1)
		require.Equal(t, comp[0].ID, replay[0].ID)
		require.Equal(t, 2, count(), "the pass and the comp: the replay granted nothing")

		_, err = grant(moved.EndsAt, nil)
		requireCode(t, err, billing.CodeIdempotencyKeyReused)
	})
	t.Run("OR-J27-S03/exact-window-boundaries-and-historical-tenure", func(t *testing.T) {
		a, _ := newPaymentWorld(t, atMicrosecond)
		grant := publicGrant(t, a, "six-hour-window", 6)
		for _, sample := range []struct {
			at      time.Time
			allowed bool
		}{{grant.StartsAt.Add(-time.Microsecond), false}, {grant.StartsAt, true}, {grant.EndsAt.Add(-time.Microsecond), true}, {*grant.EndsAt, false}} {
			publicAccess(t, a, sample.at, sample.allowed)
		}
		exactCheckCacheMetadata(t, a, grant)
		for _, sample := range []struct {
			at      time.Time
			seconds int64
		}{{grant.StartsAt, 0}, {grant.StartsAt.Add(3 * time.Hour), 10800}, {*grant.EndsAt, 21600}} {
			tenure, err := invoke[*billing.AccessTenure](t.Context(), a.alphaRemote, "GetAccessTenure", grant.CustomerID, billing.GetAccessTenureParams{Entitlements: []string{"library:read", "never:granted"}, At: sample.at})
			require.NoError(t, err)
			require.Equal(t, sample.seconds, tenure.Seconds["library:read"])
			require.Zero(t, tenure.Seconds["never:granted"])
		}
		_, err := invoke[*billing.AccessTenure](t.Context(), a.alphaRemote, "GetAccessTenure", grant.CustomerID, billing.GetAccessTenureParams{Entitlements: []string{"library:read"}, At: a.clock.Now().Add(time.Hour)})
		require.ErrorIs(t, err, billing.ErrInvalid)
	})
	t.Run("OR-J27-S23/checks-answer-keys-granted-every-customer", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, "schema_version: 1\ndefault_entitlements: [site:read]\nproducts:\n  plus: {display_name: Plus, entitlements: ['site:plus']}\n")
		customer := billing.CustomerID(uuid.New())
		keys := []string{"site:plus", "site:read"}
		check := func(validity bool) *billing.EntitlementCheck {
			t.Helper()
			out, err := w.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: keys, IncludeValidity: validity})
			require.NoError(t, err)
			return out
		}
		held := func() []string {
			t.Helper()
			out, err := w.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Prefixes: []string{"site:"}})
			require.NoError(t, err)
			return out.Held["site:"].Keys
		}
		// A customer OpenRails has never seen holds every customer's key.
		for _, validity := range []bool{false, true} {
			got := check(validity)
			require.Equal(t, map[string]bool{"site:plus": false, "site:read": true}, got.Entitlements)
			require.Nil(t, got.Quantities["site:read"], "a granted key has no seats")
			require.Nil(t, got.ValidUntil, "nor a scheduled end")
		}
		require.Equal(t, []string{"site:read"}, held())

		// A product's key beside the default key.
		grantAllowanceProduct(t, w.alpha, customer, "plus", 24)
		require.Equal(t, map[string]bool{"site:plus": true, "site:read": true}, check(true).Entitlements)
		require.Equal(t, keys, held(), "in byte order")
		page, err := invoke[*billing.ListPage[billing.CustomerEntitlement]](t.Context(), w.alpha, "ListEntitlements", billing.EntitlementListParams{CustomerIDs: []billing.CustomerID{customer}})
		require.NoError(t, err)
		require.Len(t, page.Items, 2)

		// A file that grants every customer nothing takes the key from everyone.
		doc, err := invoke[*catalog.Application](t.Context(), w.alpha, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, catalog.Value([]string{"site:read"}), doc.DefaultEntitlements)
		applied, err := declare(t, w.alpha, &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion, DefaultEntitlements: catalog.Value([]string{})})
		require.NoError(t, err)
		require.Len(t, applied.Changes, 1)
		require.False(t, check(false).Entitlements["site:read"])
		require.Equal(t, []string{"site:plus"}, held())

		// The history keeps each grant's keys added and removed.
		logged := func(objectID string) []string {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.LogEntry]](t.Context(), w.alpha, "ListChanges", billing.LogListParams{ObjectType: billing.LogObjectGrant, ObjectID: objectID})
			require.NoError(t, err)
			var out []string
			for _, e := range page.Items {
				var keys struct{ Keys []string }
				require.NoError(t, json.Unmarshal(e.Changes, &keys))
				out = append(out, string(e.Action)+" "+strings.Join(keys.Keys, ","))
			}
			return out
		}
		require.Equal(t, []string{"key_remove site:read", "key_add site:read"}, logged("default"), "newest first")
	})

	t.Run("OR-J27-S22/a-products-keys-follow-it-through-every-window", func(t *testing.T) {
		a, _ := newPaymentWorld(t, atMicrosecond)
		grant := publicGrant(t, a, "keyed-pass", 6)
		customer, start, end := grant.CustomerID, grant.StartsAt, *grant.EndsAt
		keys := []string{"library:read", "library:extra", "library:moved"}
		held := func(at time.Time) map[string]bool {
			t.Helper()
			check, err := a.alphaRemote.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: keys, At: at})
			require.NoError(t, err)
			return check.Entitlements
		}
		tenure := func() map[string]int64 {
			t.Helper()
			out, err := invoke[*billing.AccessTenure](t.Context(), a.alphaRemote, "GetAccessTenure", customer, billing.GetAccessTenureParams{Entitlements: keys})
			require.NoError(t, err)
			return out.Seconds
		}
		listed := func(params billing.EntitlementListParams) []string {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.CustomerEntitlement]](t.Context(), a.alphaRemote, "ListEntitlements", params)
			require.NoError(t, err)
			out := []string{}
			for _, row := range page.Items {
				require.Equal(t, customer, row.CustomerID)
				out = append(out, row.Entitlement)
			}
			return out
		}
		holders := func(key string) int {
			t.Helper()
			return len(listed(billing.EntitlementListParams{Entitlements: []string{key}, At: start}))
		}
		now := start.Add(2 * time.Hour)
		a.clock.advanceTo(now)

		// A key added two hours into the window counts from its start: in a
		// past check, the reverse lookup, tenure, and the current validity.
		added, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", grant.ProductID, billing.UpdateProductParams{Entitlements: catalog.Value([]string{"library:read", "library:extra"})})
		require.NoError(t, err)
		require.Equal(t, map[string]bool{"library:read": true, "library:extra": true, "library:moved": false}, held(start))
		require.Equal(t, map[string]bool{"library:read": false, "library:extra": false, "library:moved": false}, held(start.Add(-time.Microsecond)))
		require.Equal(t, 1, holders("library:extra"))
		require.Equal(t, map[string]int64{"library:read": 7200, "library:extra": 7200, "library:moved": 0}, tenure())
		valid, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"library:extra"}, IncludeValidity: true})
		require.NoError(t, err)
		require.True(t, valid.Entitlements["library:extra"])
		same(t, &now, valid.EvaluatedAt)
		same(t, &end, valid.ValidUntil, "the window's end alone bounds the answer")

		// A removed key is gone from past and present reads alike.
		removed, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", grant.ProductID, billing.UpdateProductParams{Entitlements: catalog.Value([]string{"library:extra"})})
		require.NoError(t, err)
		require.Greater(t, removed.Revision, added.Revision)
		require.Equal(t, map[string]bool{"library:read": false, "library:extra": true, "library:moved": false}, held(start))
		require.Equal(t, map[string]bool{"library:read": false, "library:extra": true, "library:moved": false}, held(now))
		require.Zero(t, holders("library:read"))
		require.Equal(t, []string{"library:extra"}, listed(billing.EntitlementListParams{CustomerIDs: []billing.CustomerID{customer}, Prefix: "library:", At: start}))
		require.Equal(t, map[string]int64{"library:read": 0, "library:extra": 7200, "library:moved": 0}, tenure())

		// A catalog application's replacement moves the key for the whole
		// window too, and reports the product's one holder.
		document, err := invoke[*catalog.Application](t.Context(), a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		pass := document.Products["keyed-pass"]
		pass.Entitlements = catalog.Value([]string{"library:moved"})
		receipt, err := declare(t, a.alphaRemote, &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion,
			EntitlementReplacements: []catalog.EntitlementReplacement{{From: "library:extra", To: "library:moved"}},
			Products:                map[string]catalog.ApplyProduct{"keyed-pass": pass}})
		require.NoError(t, err)
		require.Empty(t, receipt.Failed)
		require.Equal(t, []billing.EntitlementChange{{ProductID: grant.ProductID, ProductKey: "keyed-pass", Added: []string{"library:moved"}, Removed: []string{"library:extra"}, Holders: 1}}, receipt.EntitlementChanges)
		moved, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "GetProduct", grant.ProductID)
		require.NoError(t, err)
		require.Equal(t, []string{"library:moved"}, moved.Entitlements)
		require.Greater(t, moved.Revision, removed.Revision)
		require.Equal(t, map[string]bool{"library:read": false, "library:extra": false, "library:moved": true}, held(start))
		require.Equal(t, map[string]int64{"library:read": 0, "library:extra": 0, "library:moved": 7200}, tenure())
	})
	t.Run("OR-J27-S04/a-staff-refund-of-all-a-purchase-took-ends-its-access-unless-kept-and-a-partial-one-keeps-it", func(t *testing.T) {
		// The product is archived first: its access stands until a refund
		// ends it.
		for _, keep := range []bool{false, true} {
			t.Run(map[bool]string{false: "revoke-purchased-access", true: "keep-access"}[keep], func(t *testing.T) {
				a, p := newPaymentWorld(t)
				armDestructive(t, a, true)
				product, price := publicSale(t, a, "refund-policy", amount("9.99 USD"), nil)
				invoice := publicPurchase(t, a, p, price.ID, 1, 9_990_000, "refund-policy-purchase")
				_, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{Archived: catalog.Value(true)})
				require.NoError(t, err)
				publicAccess(t, a, time.Time{}, true)
				partial, err := a.alphaRemote.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{Amount: money("1 USD"), Reason: "Goodwill"}, openrails.WithIdempotencyKey("policy-partial"))
				require.NoError(t, err)
				require.Equal(t, billing.PaymentSucceeded, partial.Status)
				publicAccess(t, a, time.Time{}, true)
				refund, err := a.alphaRemote.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{Full: true, KeepAccess: keep, Reason: "Customer refund policy"}, openrails.WithIdempotencyKey("policy-refund"))
				require.NoError(t, err)
				require.Equal(t, billing.PaymentSucceeded, refund.Status)
				publicAccess(t, a, time.Time{}, keep)
				if !keep {
					var requester *string
					var revoker, reason string
					require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT i.subject, d.actor_id, pa.revoke_reason FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" i JOIN "+
						pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+" d ON d.merchant_id = i.merchant_id AND d.kind = 'refund' AND d.target = $2 JOIN "+
						pgx.Identifier{a.schema, "product_access"}.Sanitize()+" pa ON pa.merchant_id = i.merchant_id AND pa.payment_id = $3 WHERE i.merchant_id = $1 AND i.intent_type = 'refund'",
						a.alpha.MerchantID().UUID(), invoice.Payment.PaymentID.UUID().String(), invoice.Payment.PaymentID.UUID()).Scan(&requester, &revoker, &reason))
					require.NotNil(t, requester)
					require.Equal(t, *requester, revoker, "the refund that revoked access names who asked for it")
					require.Equal(t, "refund", reason)
				}
				retained, err := a.alphaRemote.Invoices().Get(t.Context(), invoice.ID)
				require.NoError(t, err)
				require.Equal(t, billing.InvoicePaid, retained.Status)
				require.Equal(t, invoice.Payment.PaymentID, retained.Payment.PaymentID)
				payment, err := a.alphaRemote.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
				require.NoError(t, err)
				require.Equal(t, billing.PaymentRefunded, payment.Status)
				require.Equal(t, decUSD(9_990_000), payment.AmountRefunded)
				require.Len(t, p.effects(t), 3, "the charge and two refunds")
			})
		}
		membershipPayment := func(t *testing.T, a *authorityWorld, sub *billing.Subscription) billing.PaymentID {
			t.Helper()
			paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
			require.NoError(t, err)
			require.Len(t, paid.Items, 1)
			return paid.Items[0].ID
		}
		member := func(t *testing.T, a *authorityWorld, sub *billing.Subscription) bool {
			t.Helper()
			access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
			require.NoError(t, err)
			return access.Entitlements["membership:paid"]
		}
		t.Run("membership-renews-after-a-partial-or-kept-access-refund", func(t *testing.T) {
			a, _, sub := purchasedMembership(t)
			armDestructive(t, a, true)
			payment := membershipPayment(t, a, sub)
			_, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(4_000_000), Reason: "Partial goodwill"}, openrails.WithIdempotencyKey("membership-partial"))
			require.NoError(t, err)
			_, err = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Full: true, KeepAccess: true, Reason: "Rest, access kept"}, openrails.WithIdempotencyKey("membership-rest"))
			require.NoError(t, err)
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, current.Status, "renewal stays scheduled")
			sameInstant(t, *sub.CurrentPeriodEndsAt, *current.CurrentPeriodEndsAt)
		})
		t.Run("membership-full-refund-revoking-access-keeps-renewing", func(t *testing.T) {
			a, _, sub := purchasedMembership(t)
			armDestructive(t, a, true)
			due := *sub.CurrentPeriodEndsAt
			a.clock.Advance(time.Hour)
			refunded := membershipPayment(t, a, sub)
			_, err := a.alpha.Payments().Refund(t.Context(), refunded, billing.RefundPaymentParams{Amount: decUSD(4_000_000), Reason: "Partial goodwill"}, openrails.WithIdempotencyKey("membership-first-part"))
			require.NoError(t, err)
			_, err = a.alpha.Payments().Refund(t.Context(), refunded, billing.RefundPaymentParams{Full: true, Reason: "Refund, not a cancel"}, openrails.WithIdempotencyKey("membership-full"))
			require.NoError(t, err)
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, current.Status, "a refund never cancels")
			require.Nil(t, current.EndedAt)
			require.Nil(t, current.CanceledAt)
			sameInstant(t, due, *current.CurrentPeriodEndsAt, "renewal stays scheduled")
			require.False(t, member(t, a, sub), "the refunded period's access is gone")
			// The next period is charged and grants its own access.
			a.clock.advanceTo(due)
			runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 1)
			eventually(t, func() bool {
				renewed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && renewed.CurrentPeriodStartsAt.Equal(due)
			}, 20*time.Second, 20*time.Millisecond)
			require.True(t, member(t, a, sub))
			charges, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID, Kind: billing.PaymentCharge})
			require.NoError(t, err)
			require.Len(t, charges.Items, 2)
			renewal := charges.Items[0]
			require.NotEqual(t, refunded, renewal.ID)
			found := incidentsOf(t, a.alpha, incidents.RenewalAfterRefund, "", billing.IncidentOpen)
			require.Len(t, found, 1)
			items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{})
			require.NoError(t, err)
			require.Len(t, items.Items, 1)
			item := items.Items[0]
			require.Equal(t, renewal.ID.String(), item.Key)
			require.Equal(t, sub.ID.String(), item.Body["subscription_id"])
			require.Equal(t, sub.CustomerID.String(), item.Body["customer_id"])
			require.Equal(t, renewal.ID.String(), item.Body["payment_id"])
			require.EqualValues(t, 10_000_000, item.Body["amount"])
			require.Equal(t, "USD", item.Body["currency"])
			require.Equal(t, refunded.String(), item.Body["refunded_payment_id"])
		})
		t.Run("membership-full-refund-revoking-access-stays-revoked-when-an-operator-charges-from-now", func(t *testing.T) {
			a, p, sub := purchasedMembership(t, 1)
			armDestructive(t, a, true)
			refund, err := a.alpha.Payments().Refund(t.Context(), membershipPayment(t, a, sub), billing.RefundPaymentParams{Full: true, Reason: "Refund the membership"}, openrails.WithIdempotencyKey("membership-full"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, refund.Status)
			require.False(t, member(t, a, sub), "the refunded period's access is gone")

			fleet := quietFleet(t, a.world)
			a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(2*time.Hour + time.Minute))
			require.False(t, runPass(t, fleet))
			stalled := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, "")
			require.Len(t, stalled, 1)
			require.Equal(t, []string{sub.ID.UUID().String()}, incidentItems(t, a.alpha, stalled[0].ID))

			staff := consoleStaff(t, a, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)
			require.NoError(t, fleet.QueuePause(t.Context(), queueBilling, nil))
			require.False(t, member(t, a, sub), "access is revoked before approval")
			now := a.clock.Now()
			status, raw := actOn(t, a, staff, stalled[0].ID, incidents.ActionChargeFromNow, billing.IncidentActionParams{Reason: "Resume billing from today", Expect: ptr(1)})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Len(t, p.effects(t), 2, "approval leaves the renewal charge unpaid")
			require.False(t, member(t, a, sub), "access stays revoked after charge_from_now approval until the renewal is paid")

			require.NoError(t, fleet.QueueResume(t.Context(), queueBilling, nil))
			renewedAt(t, a, fleet, sub.ID, now, now)
			effects := p.effects(t)
			require.Len(t, effects, 3)
			require.Equal(t, []string{"charge", "charge", "refund"}, []string{effects[0].Kind, effects[1].Kind, effects[2].Kind})
			require.True(t, member(t, a, sub), "the paid renewal grants access")
		})
		t.Run("membership-full-refund-of-an-earlier-period-keeps-the-newer-period-and-renewal", func(t *testing.T) {
			a, p, sub := purchasedMembership(t)
			armDestructive(t, a, true)
			first := membershipPayment(t, a, sub)
			due := *sub.CurrentPeriodEndsAt
			a.clock.advanceTo(due)
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			renewalSettled(t, a, p, sub, due)
			_, err := a.alpha.Payments().Refund(t.Context(), first, billing.RefundPaymentParams{Full: true, Reason: "Refund the first period"}, openrails.WithIdempotencyKey("membership-first"))
			require.NoError(t, err)
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, current.Status, "renewal stays scheduled")
			require.Nil(t, current.CanceledAt)
			sameInstant(t, due.Add(due.Sub(*sub.CurrentPeriodStartsAt)), *current.CurrentPeriodEndsAt, "the newer paid period stays")
			require.True(t, member(t, a, sub))
			next := *current.CurrentPeriodEndsAt
			renewedAt(t, a, fleet, sub.ID, next, next)
			require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalAfterRefund, "", ""), "only a refund of the immediately preceding charge qualifies")
		})
		t.Run("a-refunded-upgrade-charge-is-not-the-renewals-previous-charge", func(t *testing.T) {
			a, _, sub := purchasedMembership(t)
			armDestructive(t, a, true)
			initial := membershipPayment(t, a, sub)
			higher := upgradePrice(t, a, sub)
			a.clock.Advance(12 * time.Hour)
			status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": higher.ID}, map[string]string{"Idempotency-Key": "s04-upgrade"})
			require.Equal(t, http.StatusOK, status, string(raw))
			charges, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID, Kind: billing.PaymentCharge})
			require.NoError(t, err)
			require.Len(t, charges.Items, 2)
			upgrade := charges.Items[0]
			require.NotEqual(t, initial, upgrade.ID)
			_, err = a.alpha.Payments().Refund(t.Context(), upgrade.ID, billing.RefundPaymentParams{Full: true, KeepAccess: true, Reason: "Upgrade by mistake"}, openrails.WithIdempotencyKey("s04-upgrade-refund"))
			require.NoError(t, err)
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			renewedAt(t, a, startFleet(t, a.world), sub.ID, *current.CurrentPeriodEndsAt, *current.CurrentPeriodEndsAt)
			require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalAfterRefund, "", ""), "a refunded upgrade charge is no previous charge")
		})
		t.Run("replayed-provider-refund-webhook-does-not-undo-staff-keep-access", func(t *testing.T) {
			a, p := newPaymentWorld(t)
			armDestructive(t, a, true)
			_, price := publicSale(t, a, "refund-replay-keep", amount("30 USD"), nil)
			invoice := publicPurchase(t, a, p, price.ID, 1, 30_000_000, "refund-replay-keep-purchase")
			publicAccess(t, a, time.Time{}, true)

			var chargeID string
			for _, effect := range p.effects(t) {
				if effect.Kind == "charge" {
					chargeID = effect.ID
				}
			}
			require.NotEmpty(t, chargeID)

			// 1. $10 provider partial refund arrives via Stripe refund.updated webhook.
			providerRefund, err := p.core.Refund(chargeID, 1000)
			require.NoError(t, err)
			body1 := stripeNotice(t, "evt_provider_partial_1", "refund.updated", providerRefund)
			status, resp := callback(t, a, "acct_e2e", body1, stripeSignature(body1, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, resp)
			publicAccess(t, a, time.Time{}, true)

			// 2. Staff refunds the remaining $20 with KeepAccess: true.
			staffRefund, err := a.alphaRemote.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{
				Amount:     decUSD(20_000_000),
				KeepAccess: true,
				Reason:     "Goodwill full remainder keeping access",
			}, openrails.WithIdempotencyKey("staff-keep-access-20"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, staffRefund.Status)
			publicAccess(t, a, time.Time{}, true)

			// 3. A distinct refund.updated webhook (new event ID) arrives for the already-recorded $10 provider refund.
			body2 := stripeNotice(t, "evt_provider_partial_2", "refund.updated", providerRefund)
			status, resp = callback(t, a, "acct_e2e", body2, stripeSignature(body2, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, resp)

			// Staff KeepAccess decision must remain intact.
			publicAccess(t, a, time.Time{}, true)
		})
	})
	t.Run("OR-J27-S24/a-tier-change-and-a-staff-recorded-payment-need-the-products-required-entitlements", func(t *testing.T) {
		t.Run("tier-change", func(t *testing.T) {
			a, _, sub := purchasedMembership(t)
			_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("gated-level"), TierRank: catalog.Value(1)})
			require.NoError(t, err)
			gated, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "gated-membership", DisplayName: "Gated membership", TierGroup: ptr("gated-level"), TierRank: 2,
				Entitlements: []string{"membership:gated"}, RequiredEntitlements: []string{"vip:verified"}})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: gated.ID, Key: "gated-day", Currency: "USD", Kind: "fixed",
				FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
			require.NoError(t, err)
			_, err = invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "gated-upgrade", sub.ID, billing.ChangeSubscriptionParams{PriceID: &price.ID, Reason: "Customer asked for the gated plan"})
			requireCode(t, err, billing.CodeEntitlementRequired)
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, sub.PriceID, current.PriceID, "the subscription stays on its plan")
			require.Nil(t, current.ScheduledChange)
		})
		t.Run("staff-recorded-payment", func(t *testing.T) {
			a, _ := newPaymentWorld(t)
			customer := customerOf(a.alice)
			pass, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "vip-pass", DisplayName: "VIP pass", Entitlements: []string{"vip:verified"}})
			require.NoError(t, err)
			gated, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "gated-item", DisplayName: "Gated item", Ownership: catalog.OwnershipConsumable,
				Entitlements: []string{"gated:owned"}, RequiredEntitlements: []string{"vip:verified"}})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: gated.ID, Key: "gated-item", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
			require.NoError(t, err)
			_, err = a.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: pass.ID, Hours: ptr(1), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("vip-for-an-hour"))
			require.NoError(t, err)
			invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("gated-invoice"))
			require.NoError(t, err, "a customer holding the key is invoiced")
			whileHeld := a.clock.Now().Add(30 * time.Minute)
			// The key lapses before the money arrives outside OpenRails.
			a.clock.Advance(2 * time.Hour)
			_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(10_000_000), TransactionID: "bank-gated"})
			requireCode(t, err, billing.CodeEntitlementRequired)
			read, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
			require.NoError(t, err)
			require.NotEqual(t, billing.InvoicePaid, read.Status)
			// Money the customer paid while holding the key buys it, recorded late.
			_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(10_000_000), TransactionID: "bank-gated-on-time", PaidAt: &whileHeld})
			require.NoError(t, err, "the key is checked when the customer paid")
			read, err = a.alpha.Invoices().Get(t.Context(), invoice.ID)
			require.NoError(t, err)
			require.Equal(t, billing.InvoicePaid, read.Status)
		})
	})
	t.Run("OR-J27-S29/a-key-suspended-for-non-payment-does-not-buy-a-product-that-requires-it", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.MerchantSettings.DunningPolicy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessKeep}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		addon, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key:                  "member-addon",
			DisplayName:          "Member addon",
			Ownership:            catalog.OwnershipConsumable,
			Entitlements:         []string{"addon:owned"},
			RequiredEntitlements: []string{"membership:paid"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID:       addon.ID,
			Key:             "member-addon",
			Currency:        "USD",
			Kind:            "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)},
		})
		require.NoError(t, err)
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: sub.CustomerID,
			Lines:      []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("addon-while-paid"))
		require.NoError(t, err)

		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, a, sub.ID, "past_due")
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "Keep still allows access during dunning")
		paidAt := a.clock.Now()
		a.clock.Advance(time.Minute)
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) {
			m.DunningPolicy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessSuspend}
		})
		followed(t, fleet)
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"), "suspend ends the dunned member's access")

		_, err = a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: sub.CustomerID,
			Lines:      []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("addon-while-suspended"))
		requireCode(t, err, billing.CodeEntitlementRequired)
		_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{
			InvoiceID: invoice.ID, Amount: decUSD(5_000_000), TransactionID: "remittance-while-kept", PaidAt: &paidAt,
		})
		require.NoError(t, err, "the received remittance settles under the access the customer held")
		paid, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
	})
	t.Run("OR-J27-S33/late-remittance-uses-the-access-policy-in-force-when-it-was-received", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, atMicrosecond)
		addon, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "member-extra", DisplayName: "Member extra", Ownership: catalog.OwnershipConsumable,
			Entitlements: []string{"extra:owned"}, RequiredEntitlements: []string{"membership:paid"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: addon.ID, Key: "member-extra", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)},
		})
		require.NoError(t, err)
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: sub.CustomerID, Lines: []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("historical-member-extra"))
		require.NoError(t, err)

		enableLifecycleMaintenance(t, a)
		fleet := quietFleet(t, a.world)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		first := dunnedOnce(t, a, sub.ID)
		switchedAt := due.Add(2 * time.Hour)
		keptAt := switchedAt.Add(-time.Microsecond)
		a.clock.advanceTo(keptAt)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"))
		a.clock.advanceTo(switchedAt)
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) {
			m.DunningPolicy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessSuspend}
		})
		followed(t, fleet)
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"))
		a.clock.advanceTo(*first.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		var second *billing.Subscription
		eventually(t, func() bool {
			var err error
			second, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && second.Dunning != nil && second.Dunning.Attempts == 2 && second.Dunning.NextRetryAt != nil
		}, 20*time.Second, 20*time.Millisecond, "the first retry declined and the final retry is scheduled")
		a.clock.advanceTo(*second.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		ended := subscriptionState(t, a, sub.ID, "ended")
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		// Today's policy is keep again. The suspended part of the old case
		// must still refuse a purchase, and only the kept part adds tenure.
		a.clock.Advance(time.Hour)
		redeclare(t, a.world, "alpha", func(m *billing.MerchantDeclaration) {
			m.DunningPolicy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessKeep}
		})
		followed(t, fleet)
		tenure, err := invoke[*billing.AccessTenure](t.Context(), a.alpha, "GetAccessTenure", sub.CustomerID, billing.GetAccessTenureParams{
			Entitlements: []string{"membership:paid"},
		})
		require.NoError(t, err)
		require.Equal(t, int64(switchedAt.Sub(*sub.CurrentPeriodStartsAt)/time.Second), tenure.Seconds["membership:paid"])
		readersAgreeWithCheck(t, a, sub.CustomerID, sub.ProductID, "membership:paid",
			due.Add(-time.Microsecond), due.Add(time.Microsecond), keptAt, switchedAt.Add(time.Microsecond),
			ended.EndedAt.Add(-time.Microsecond), ended.EndedAt.Add(time.Microsecond))

		remit := func(at time.Time, transaction string) error {
			_, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{
				InvoiceID: invoice.ID, Amount: decUSD(5_000_000), TransactionID: transaction, PaidAt: &at,
			})
			return err
		}
		requireCode(t, remit(switchedAt, "remittance-while-suspended"), billing.CodeEntitlementRequired)
		require.NoError(t, remit(keptAt, "remittance-while-kept-before-exhaustion"))
		paid, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
	})
	t.Run("OR-J27-S32/holder-pages-and-catalog-counts-agree-with-individual-checks", func(t *testing.T) {
		a, _, sub := boughtSeats(t, 3)
		const key = "team:member"
		past := sub.CurrentPeriodStartsAt.Add(time.Hour)
		customers := []billing.CustomerID{sub.CustomerID}
		grants := make([]billing.CreateEntitlementGrantParams, 0, 4)
		for i := range 4 {
			customer := billing.CustomerID(uuid.New())
			_, err := a.alpha.Customers().Create(t.Context(), billing.CreateCustomerParams{CustomerID: customer})
			require.NoError(t, err)
			customers = append(customers, customer)
			grant := billing.CreateEntitlementGrantParams{CustomerID: customer, ProductID: sub.ProductID}
			if i == 0 {
				grant.EndsAt = ptr(past.Add(time.Hour))
			}
			grants = append(grants, grant)
		}
		_, err := a.alpha.Entitlements().Grant(t.Context(), grants, openrails.WithIdempotencyKey("holder-grants"))
		require.NoError(t, err)
		slices.SortFunc(customers, func(x, y billing.CustomerID) int {
			return strings.Compare(x.String(), y.String())
		})

		fleet := startFleet(t, a.world)
		renewedAt(t, a, fleet, sub.ID, *sub.CurrentPeriodEndsAt, *sub.CurrentPeriodEndsAt)
		require.NoError(t, fleet.Stop(t.Context()))

		assertPages := func(key string, at time.Time, count int) {
			t.Helper()
			want := make([]billing.CustomerEntitlement, 0, count)
			for _, customer := range customers {
				check, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{
					CustomerID: customer, Entitlements: []string{key}, At: at,
				})
				require.NoError(t, err)
				if check.Entitlements[key] {
					want = append(want, billing.CustomerEntitlement{CustomerID: customer, Entitlement: key, Quantity: check.Quantities[key]})
				}
				if customer == sub.CustomerID {
					require.Equal(t, ptr(3), check.Quantities[key])
				}
			}
			require.Len(t, want, count)
			for _, size := range []int{1, 2, 10} {
				cursor := ""
				for offset := 0; offset < len(want); offset += size {
					page, err := invoke[*billing.ListPage[billing.CustomerEntitlement]](t.Context(), a.alpha, "ListEntitlements", billing.EntitlementListParams{
						PageRequest: billing.PageRequest{Limit: size, Cursor: cursor}, Entitlements: []string{key}, At: at,
					})
					require.NoError(t, err)
					end := min(offset+size, len(want))
					require.Equal(t, want[offset:end], page.Items)
					require.Equal(t, end < len(want), page.HasMore)
					require.Equal(t, page.HasMore, page.Next != "")
					cursor = page.Next
				}
			}
		}
		assertPages(key, a.clock.Now(), 4)

		doc, err := invoke[*catalog.Application](t.Context(), a.alpha, "GetCatalogDocument")
		require.NoError(t, err)
		team := doc.Products["team"]
		team.Entitlements = catalog.Value([]string{"team:paid"})
		receipt, err := declare(t, a.alpha, &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion,
			EntitlementReplacements: []catalog.EntitlementReplacement{{From: key, To: "team:paid"}},
			Products:                map[string]catalog.ApplyProduct{"team": team},
		})
		require.NoError(t, err)
		require.Empty(t, receipt.Failed)
		require.Equal(t, []billing.EntitlementChange{{
			ProductID: sub.ProductID, ProductKey: "team", Added: []string{"team:paid"}, Removed: []string{key}, Holders: 4,
		}}, receipt.EntitlementChanges)

		// An ended subscription's paid history must still supply its seats.
		ended, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{
			Reason: "End current access", RevokeAccess: true,
		})
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, ended.Status)
		assertPages("team:paid", past, 5)
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "team:paid"))
	})
}

func exactCheckCacheMetadata(t *testing.T, a *authorityWorld, grant billing.EntitlementGrant) {
	t.Helper()
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	service := entitlements.NewEntitlementService(database, a.clock)
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	movie, err := invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "scheduled-movie", DisplayName: "Scheduled movie", Entitlements: []string{"movie:rental"}})
	require.NoError(t, err)
	start := grant.StartsAt
	_, err = service.PushAccess(ctx, entitlements.PushAccessParams{
		UserID: a.alice.ID, CustomerID: grant.CustomerID.UUID(), ProductID: movie.ID.UUID(),
		SourceType: models.AccessSourceGrant, SourceID: "scheduled-movie", Actor: a.alice.ID, GrantReason: models.GrantReasonComp,
		NotBefore: ptr(start.Add(time.Hour)), EndsAt: ptr(start.Add(4 * time.Hour)),
	})
	require.NoError(t, err)
	seatPrice, err := invoke[*billing.Price](ctx, a.alphaRemote, "CreatePrice", billing.CreatePriceParams{
		ProductID: grant.ProductID, Key: "seat-sub", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)},
	})
	require.NoError(t, err)
	pspID := onlyPSP(t, a.alpha).UUID()
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var seatPriceUUID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM billing.prices WHERE merchant_id = $1 AND public_id = $2`,
			a.alpha.MerchantID().UUID(), string(seatPrice.ID)).Scan(&seatPriceUUID); err != nil {
			return err
		}
		subID := uuid.New()
		if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, cancel_at_period_end, canceled_at, end_reason, quantity, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot
		) VALUES ($1, $2, $3, $4, $5, $8, 'stripe', 'engine', true, 'active', true, $9, 'user', 5, $6, $6, $7, true)`,
			a.alpha.MerchantID().UUID(), subID, grant.CustomerID.UUID(), grant.ProductID.UUID(), seatPriceUUID, start.Add(2*time.Hour), start.Add(3*time.Hour), pspID, start); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
			merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, quantity, provider_access_default_snapshot
		) VALUES ($1, $2, $3, $4, 0, true, $5, $6, 5, true)`,
			a.alpha.MerchantID().UUID(), uuid.New(), subID, grant.CustomerID.UUID(), grant.ProductID.UUID(), seatPriceUUID)
		return err
	}))

	check := func(params billing.CheckEntitlementsParams, headers map[string]string) billing.EntitlementCheck {
		t.Helper()
		status, raw := a.request(t, http.MethodPost, "/v1/entitlements/check", a.alphaKey.Secret, params, headers)
		require.Equal(t, http.StatusOK, status, string(raw))
		var out billing.EntitlementCheck
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}
	params := billing.CheckEntitlementsParams{CustomerID: grant.CustomerID, Entitlements: []string{"library:read", "movie:rental", "never:granted"}}
	// Unasked, both fields are present and null.
	status, raw := a.request(t, http.MethodPost, "/v1/entitlements/check", a.alphaKey.Secret, params, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Contains(t, string(raw), `"evaluated_at":null`)
	require.Contains(t, string(raw), `"valid_until":null`)
	validity := params
	validity.IncludeValidity = true
	historical := validity
	historical.At = grant.StartsAt.Add(-time.Microsecond)
	require.Nil(t, check(historical, nil).EvaluatedAt)
	prefix := validity
	prefix.Prefixes = []string{"library:"}
	require.Nil(t, check(prefix, nil).EvaluatedAt)
	for _, tc := range []struct {
		hour     int
		nextHour int
		library  bool
		movie    bool
		seats    *int
	}{
		{0, 1, true, false, nil},
		{1, 2, true, true, nil},
		{2, 3, true, true, ptr(5)},
		{3, 4, true, true, nil},
		{4, 6, true, false, nil},
		{6, 0, false, false, nil},
	} {
		at := start.Add(time.Duration(tc.hour) * time.Hour)
		a.clock.advanceTo(at)
		out := check(validity, nil)
		same(t, &at, out.EvaluatedAt)
		require.Equal(t, map[string]bool{"library:read": tc.library, "movie:rental": tc.movie, "never:granted": false}, out.Entitlements)
		require.Equal(t, map[string]*int{"library:read": tc.seats, "movie:rental": nil, "never:granted": nil}, out.Quantities)
		if tc.nextHour == 0 {
			require.Nil(t, out.ValidUntil)
		} else {
			same(t, ptr(start.Add(time.Duration(tc.nextHour)*time.Hour)), out.ValidUntil)
		}
	}
}

func TestSubscriptionAccessRepair(t *testing.T) {
	t.Run("OR-J27-S05/future-subscription-repair-stays-closed", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		enableLifecycleMaintenance(t, a)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		closedAt := a.clock.Now().Add(time.Hour).Truncate(time.Microsecond)
		a.clock.advanceTo(closedAt)
		// End the subscription for chargeback at closedAt.
		_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" SET status='ended', end_reason='chargeback', canceled_at=$1, ended_at=$1, row_version=row_version+1 WHERE merchant_id=$2 AND id=$3", closedAt, a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NoError(t, err)
		_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "invoice_lines"}.Sanitize()+" l SET service_ended_at = GREATEST($1, l.service_starts_at) FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" o WHERE o.merchant_id=$2 AND l.merchant_id=o.merchant_id AND l.invoice_id=o.id AND COALESCE(l.subscription_id, o.subscription_id)=$3 AND l.service_starts_at IS NOT NULL", closedAt, a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NoError(t, err)
		a.clock.Advance(3 * time.Hour)
		check := func(at time.Time, want bool) {
			t.Helper()
			answer, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}, At: at})
			require.NoError(t, err)
			require.Equal(t, want, answer.Entitlements["membership:paid"])
		}
		check(a.clock.Now(), false)
		customer := sub.CustomerID.UUID()
		repair := converge.NewConvergeEngine(database, a.clock)
		armDestructive(t, a, false)
		_, err = repair.Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
		require.NoError(t, err)
		check(a.clock.Now(), false)
		armDestructive(t, a, true)
		results := make(chan error, 4)
		for range 4 {
			go func() {
				_, err := repair.Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
				results <- err
			}()
		}
		for range 4 {
			require.NoError(t, <-results)
		}
		for range 4 {
			_, err := repair.Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
			require.NoError(t, err)
			check(a.clock.Now(), false)
			check(closedAt.Add(-time.Microsecond), true)
		}
	})
}

// accessRevoker is who granted a window and who revoked it: the actor of its
// revoke_access destructive action.
func accessRevoker(t *testing.T, a *authorityWorld, access uuid.UUID) (*string, string) {
	t.Helper()
	var granter *string
	var revoker string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT pa.actor, d.actor_id FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" pa JOIN "+
		pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+" d ON d.merchant_id = pa.merchant_id AND d.kind = 'revoke_access' AND d.target = pa.id::text AND d.state = 'succeeded'"+
		" WHERE pa.merchant_id = $1 AND pa.id = $2", a.alpha.MerchantID().UUID(), access).Scan(&granter, &revoker))
	return granter, revoker
}

// grantFacts is every grant's terms, which ending access never changes.
func grantFacts(t *testing.T, a *authorityWorld) string {
	t.Helper()
	var facts string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT json_agg(json_build_object('id', id, 'customer_id', customer_id, 'product_id', product_id, 'source_type', source_type, 'source_id', source_id, "+
		"'payment_id', payment_id, 'starts_at', starts_at, 'granted_ends_at', granted_ends_at, 'requested_ends_at', requested_ends_at, 'quantity', quantity, 'actor', actor, 'grant_reason', grant_reason, 'note', note) ORDER BY id)::text FROM "+
		pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE merchant_id=$1", a.alpha.MerchantID().UUID()).Scan(&facts))
	return facts
}

func TestSubscriptionAccessBoundary(t *testing.T) {
	t.Run("OR-J27-S06/closure-is-atomic-and-source-scoped", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		armDestructive(t, a, true)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		bound := a.clock.Now().Add(time.Hour).Truncate(time.Microsecond)
		a.clock.advanceTo(bound)
		end := bound.Add(4 * time.Hour)
		// A manual grant overlaps the same product; it must survive the subscription closure.
		grants, err := a.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: sub.CustomerID, ProductID: sub.ProductID, EndsAt: &end, Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("unrelated-source"))
		require.NoError(t, err)
		require.Len(t, grants, 1)
		before := grantFacts(t, a)

		// Closing the subscription inside a rolled-back transaction leaves access intact.
		rollback := errors.New("abort caller transaction")
		err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "UPDATE billing.subscriptions SET status='ended', end_reason='merchant', canceled_at=$1, ended_at=$1, row_version=row_version+1 WHERE merchant_id=$2 AND id=$3", bound, a.alpha.MerchantID().UUID(), sub.ID.UUID()); err != nil {
				return err
			}
			return rollback
		})
		require.ErrorIs(t, err, rollback)
		answer, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.True(t, answer.Entitlements["membership:paid"])

		// Immediately cancel the subscription via public API.
		status, raw := a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret,
			map[string]any{"reason": "Close subscription immediately", "revoke_access": true})
		require.Equal(t, http.StatusOK, status, string(raw))

		// Original independent grant facts must be untouched and still cover access.
		require.Equal(t, before, grantFacts(t, a), "original grant facts must not change")
		a.clock.Advance(2 * time.Hour)
		answer, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.True(t, answer.Entitlements["membership:paid"], "the independent grant still covers access")

		// After the independent grant expires, access ends (the ended subscription no longer grants access).
		a.clock.Advance(3 * time.Hour)
		answer, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.False(t, answer.Entitlements["membership:paid"])
		// Historical access just before cancellation remains true.
		hist, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}, At: bound.Add(-time.Microsecond)})
		require.NoError(t, err)
		require.True(t, hist.Entitlements["membership:paid"])
	})
}

func TestSubscriptionAccessRepairPreservesSources(t *testing.T) {
	t.Run("OR-J27-S08/ordinary-and-uncertain-sources-keep-their-grants", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			cancel bool
			unread bool
		}{
			{name: "cancel_at_period_end", cancel: true},
			{name: "unverified", unread: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, _, sub := purchasedMembership(t)
				database, err := producerDB(a.pool, a.schema)
				require.NoError(t, err)
				ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
				bound := a.clock.Now().Add(time.Hour).Truncate(time.Microsecond)
				a.clock.advanceTo(bound)
				if tc.cancel {
					_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" SET cancel_at_period_end=true, end_reason='user', canceled_at=$1, row_version=row_version+1 WHERE merchant_id=$2 AND id=$3", bound, a.alpha.MerchantID().UUID(), sub.ID.UUID())
					require.NoError(t, err)
				}
				if tc.unread {
					_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" SET provider_read_at=NULL, row_version=row_version+1 WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), sub.ID.UUID())
					require.NoError(t, err)
				}
				enableLifecycleMaintenance(t, a)
				customer := sub.CustomerID.UUID()
				_, err = converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
				require.NoError(t, err)
				a.clock.Advance(2 * time.Hour)
				answer, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
				require.NoError(t, err)
				require.True(t, answer.Entitlements["membership:paid"])
			})
		}
	})
}

func TestImportedAdminGrants(t *testing.T) {
	t.Run("OR-J27-S10/imported-window-changes-and-replay", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "imported-comp", DisplayName: "Imported comp", Entitlements: []string{"comp:read"}})
		require.NoError(t, err)
		start := w.clock.Now().UTC().Truncate(time.Microsecond)
		grant := billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: "legacy-comp", StartsAt: start, EndsAt: ptr(start.Add(24 * time.Hour))}
		history := func() string {
			t.Helper()
			var state string
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT jsonb_agg(a ORDER BY id)::text FROM "+pgx.Identifier{w.schema, "product_access"}.Sanitize()+" a").Scan(&state))
			return state
		}
		// Each book is posted at the world's now; a replay changes nothing.
		apply := func(decl billing.DeclaredAdminGrant, outcome func(*billing.BillingImportResult) []string) {
			t.Helper()
			book := billing.DeclaredBilling{AsOf: w.clock.Now(), AdminGrants: []billing.DeclaredAdminGrant{decl}}
			result, err := w.alpha.Merchant().Import(t.Context(), book)
			require.NoError(t, err)
			require.Empty(t, result.Blocked, "%v", result.Reasons)
			require.Equal(t, []string{decl.SourceID}, outcome(result))
			before := history()
			replay, err := w.alpha.Merchant().Import(t.Context(), book)
			require.NoError(t, err)
			require.Empty(t, replay.Imported)
			require.Equal(t, before, history(), "replay changes no window")
		}
		imported := func(r *billing.BillingImportResult) []string { return r.Imported }
		updated := func(r *billing.BillingImportResult) []string { return r.Updated }
		check := func(at time.Time, allowed bool) {
			t.Helper()
			got, err := w.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"comp:read"}, At: at})
			require.NoError(t, err)
			require.Equal(t, allowed, got.Entitlements["comp:read"], at.String())
		}
		apply(grant, imported)
		check(start.Add(time.Hour), true)
		check(start.Add(24*time.Hour), false)
		// A later book's window replaces it from when it lands.
		w.clock.Advance(time.Hour)
		grant.EndsAt = ptr(start.Add(48 * time.Hour))
		apply(grant, updated)
		check(start.Add(36*time.Hour), true)
		check(start.Add(48*time.Hour), false)
		w.clock.Advance(time.Hour)
		grant.EndsAt = ptr(start.Add(4 * time.Hour))
		apply(grant, updated)
		check(start.Add(3*time.Hour), true)
		check(start.Add(4*time.Hour), false)
		check(start.Add(36*time.Hour), false)
		// An ended window is extended by a later end.
		w.clock.Advance(3 * time.Hour)
		grant.EndsAt = ptr(start.Add(72 * time.Hour))
		apply(grant, updated)
		check(start.Add(5*time.Hour), true)
		check(start.Add(71*time.Hour), true)
		// Naming only its source and an end ends it.
		w.clock.Advance(time.Hour)
		ended := w.clock.Now().UTC().Truncate(time.Microsecond)
		apply(billing.DeclaredAdminGrant{SourceID: grant.SourceID, EndsAt: &ended}, updated)
		check(ended.Add(-time.Microsecond), true)
		check(ended, false)
		// An end of a comp no book landed is skipped and grants nothing.
		result, err := w.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: w.clock.Now(), AdminGrants: []billing.DeclaredAdminGrant{{SourceID: "never-landed", EndsAt: &ended}}})
		require.NoError(t, err)
		require.Equal(t, []string{"never-landed"}, result.Skipped)
		// Comped again, open-ended.
		w.clock.Advance(time.Hour)
		grant.StartsAt, grant.EndsAt = w.clock.Now().UTC().Truncate(time.Microsecond), nil
		again := grant.StartsAt
		apply(grant, updated)
		check(again, true)
		check(again.Add(1000*time.Hour), true)
		// Omission leaves the source's state alone.
		before := history()
		_, err = w.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: w.clock.Now()})
		require.NoError(t, err)
		require.Equal(t, before, history())
		// A window that ends by its start ends the comp from when it lands.
		w.clock.Advance(2 * time.Hour)
		gone := w.clock.Now().UTC().Truncate(time.Microsecond)
		apply(billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: grant.SourceID, StartsAt: gone, EndsAt: &gone}, updated)
		check(gone.Add(-time.Microsecond), true)
		check(gone, false)
		var windows, bounded int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*), count(*) FILTER (WHERE ends_at IS DISTINCT FROM granted_ends_at OR deleted_at IS NOT NULL) FROM "+pgx.Identifier{w.schema, "product_access"}.Sanitize()).Scan(&windows, &bounded))
		require.Equal(t, 5, windows, "one window a grant that grants")
		require.Equal(t, 4, bounded, "each replaced or ended window ends when the book lands")
	})
	t.Run("OR-J27-S25/comp-declared-again-after-its-end", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "member-comp", DisplayName: "Member comp", Entitlements: []string{"comp:read"}})
		require.NoError(t, err)
		start := w.clock.Now().UTC().Truncate(time.Microsecond)
		member := billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: "member-role", StartsAt: start}
		now := func() time.Time { return w.clock.Now().UTC().Truncate(time.Microsecond) }
		windows := func() string {
			t.Helper()
			var state string
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT COALESCE(jsonb_agg(jsonb_build_array(id, source_id, starts_at, ends_at, granted_ends_at, revoked_at, deleted_at) ORDER BY id), '[]')::text FROM "+
				pgx.Identifier{w.schema, "product_access"}.Sanitize()+" WHERE customer_id = $1", customer.UUID()).Scan(&state))
			return state
		}
		land := func(decl billing.DeclaredAdminGrant) *billing.BillingImportResult {
			t.Helper()
			result, err := w.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: w.clock.Now(), AdminGrants: []billing.DeclaredAdminGrant{decl}})
			require.NoError(t, err)
			require.Empty(t, result.Blocked, "%v", result.Reasons)
			return result
		}
		// The same book again lands nothing.
		replay := func(decl billing.DeclaredAdminGrant) {
			t.Helper()
			before := windows()
			result := land(decl)
			require.Equal(t, []string{decl.SourceID}, result.Skipped)
			require.Empty(t, result.Imported)
			require.Empty(t, result.Updated)
			require.Equal(t, before, windows(), "a replay changes no window")
		}
		check := func(at time.Time, allowed bool) {
			t.Helper()
			got, err := w.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"comp:read"}, At: at})
			require.NoError(t, err)
			require.Equal(t, allowed, got.Entitlements["comp:read"], at.String())
		}
		require.Equal(t, []string{member.SourceID}, land(member).Imported)
		check(start, true)
		replay(member)
		// The role is removed: its comp ends.
		w.clock.Advance(time.Hour)
		removed := now()
		end := billing.DeclaredAdminGrant{SourceID: member.SourceID, EndsAt: &removed}
		require.Equal(t, []string{member.SourceID}, land(end).Updated)
		check(removed.Add(-time.Microsecond), true)
		check(removed, false)
		replay(end)
		// The role is added again: the same window grants again from now.
		w.clock.Advance(time.Hour)
		back := now()
		require.Equal(t, []string{member.SourceID}, land(member).Updated)
		check(removed.Add(30*time.Minute), false)
		check(back, true)
		check(back.Add(1000*time.Hour), true)
		replay(member)
		// A replay leaves a revocation standing.
		w.clock.Advance(time.Hour)
		var live uuid.UUID
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.schema, "product_access"}.Sanitize()+
			" WHERE customer_id = $1 AND ends_at IS NULL AND revoked_at IS NULL AND deleted_at IS NULL", customer.UUID()).Scan(&live))
		{
			_, err := w.alpha.Entitlements().Revoke(t.Context(), billing.EntitlementGrantID(live), billing.RevokeEntitlementGrantParams{Reason: "comp withdrawn"})
			require.NoError(t, err)
		}
		replay(member)
		check(now(), false)
		// A manual expiry set back to an end it had before grants to that end.
		w.clock.Advance(time.Hour)
		first := now().Add(10 * 24 * time.Hour)
		expiry := member
		expiry.EndsAt = &first
		require.Equal(t, []string{member.SourceID}, land(expiry).Updated)
		w.clock.Advance(time.Hour)
		second := now().Add(20 * 24 * time.Hour)
		expiry.EndsAt = &second
		require.Equal(t, []string{member.SourceID}, land(expiry).Updated)
		w.clock.Advance(time.Hour)
		expiry.EndsAt = &first
		require.Equal(t, []string{member.SourceID}, land(expiry).Updated)
		check(first.Add(-time.Hour), true)
		check(first, false)
		replay(expiry)
		// An end still ahead, sent again, lands nothing.
		w.clock.Advance(time.Hour)
		leaving := now().Add(5 * 24 * time.Hour)
		end = billing.DeclaredAdminGrant{SourceID: member.SourceID, EndsAt: &leaving}
		require.Equal(t, []string{member.SourceID}, land(end).Updated)
		check(leaving.Add(-time.Hour), true)
		check(leaving, false)
		replay(end)
	})
	t.Run("OR-J27-S28/comp-long-source-omitted-start-and-moved-remainder", func(t *testing.T) {
		const day = 24 * time.Hour
		a, p := newPaymentWorld(t, atMicrosecond)
		product, price := publicSale(t, a, "comp-edge-cases", amount("9.99 USD"), ptr(5*24))
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		now := func() time.Time { return a.clock.Now().UTC().Truncate(time.Microsecond) }
		land := func(book billing.DeclaredBilling) *billing.BillingImportResult {
			t.Helper()
			res, err := a.alpha.Merchant().Import(t.Context(), book)
			require.NoError(t, err)
			require.Empty(t, res.Blocked, "%v", res.Reasons)
			return res
		}
		check := func(at time.Time, allowed bool) {
			t.Helper()
			got, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{product.Entitlements[0]}, At: at})
			require.NoError(t, err)
			require.Equal(t, allowed, got.Entitlements[product.Entitlements[0]], at.String())
		}
		windowCount := func() int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE customer_id = $1 AND product_id = $2", customer.UUID(), product.ID.UUID()).Scan(&n))
			return n
		}

		// 1. A 280-byte source_id exceeds product_access.source_id's 255-byte limit if stored verbatim.
		longComp := strings.Repeat("long-comp-source-", 16) + "01234567" // 280 bytes
		require.Len(t, longComp, 280)
		start1 := now()
		end1 := start1.Add(48 * time.Hour)
		res := land(billing.DeclaredBilling{
			AsOf:        start1,
			AdminGrants: []billing.DeclaredAdminGrant{{Customer: customer, Product: product.ID, SourceID: longComp, StartsAt: start1, EndsAt: &end1}},
		})
		require.Equal(t, []string{longComp}, res.Imported)
		check(start1.Add(time.Hour), true)
		// Replay and end both work with the long source_id.
		res = land(billing.DeclaredBilling{
			AsOf:        start1,
			AdminGrants: []billing.DeclaredAdminGrant{{Customer: customer, Product: product.ID, SourceID: longComp, StartsAt: start1, EndsAt: &end1}},
		})
		require.Equal(t, []string{longComp}, res.Skipped)
		a.clock.Advance(time.Hour)
		stopLong := now()
		res = land(billing.DeclaredBilling{
			AsOf:        stopLong,
			AdminGrants: []billing.DeclaredAdminGrant{{SourceID: longComp, EndsAt: &stopLong}},
		})
		require.Equal(t, []string{longComp}, res.Updated)
		check(stopLong, false)

		// 2. A comp with no StartsAt keeps its original start across later books' as_of.
		a.clock.Advance(time.Hour)
		noStartEnd := now().Add(10 * day)
		noStart := billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: "omitted-start-comp", EndsAt: &noStartEnd}
		res = land(billing.DeclaredBilling{AsOf: now(), AdminGrants: []billing.DeclaredAdminGrant{noStart}})
		require.Equal(t, []string{noStart.SourceID}, res.Imported)
		countBefore := windowCount()
		a.clock.Advance(2 * time.Hour)
		res = land(billing.DeclaredBilling{AsOf: now(), AdminGrants: []billing.DeclaredAdminGrant{noStart}})
		require.Equal(t, []string{noStart.SourceID}, res.Skipped)
		require.Empty(t, res.Updated)
		require.Equal(t, countBefore, windowCount(), "omitted StartsAt must not restart on a later book's as_of")
		stopNoStart := now()
		res = land(billing.DeclaredBilling{AsOf: stopNoStart, AdminGrants: []billing.DeclaredAdminGrant{{SourceID: noStart.SourceID, EndsAt: &stopNoStart}}})
		require.Equal(t, []string{noStart.SourceID}, res.Updated)
		check(stopNoStart, false)

		// 3. A later book's end reaches a comp remainder moved after a paid pass.
		a.clock.Advance(time.Hour)
		compStart := now()
		compEnd := compStart.Add(10 * day)
		movedComp := billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: "moved-comp", StartsAt: compStart, EndsAt: &compEnd}
		res = land(billing.DeclaredBilling{AsOf: compStart, AdminGrants: []billing.DeclaredAdminGrant{movedComp}})
		require.Equal(t, []string{movedComp.SourceID}, res.Imported)

		a.clock.Advance(2 * day)
		paidAt := now()
		publicPurchase(t, a, p, price.ID, 1, 9_990_000, "pass-moves-imported-comp")
		paidEnd := paidAt.Add(5 * day)
		// Paid pass moved the comp's 8 unused days to [paidEnd, paidEnd+8d).
		check(paidEnd.Add(day), true)

		// End the comp during the paid pass: removes the moved remainder, keeps the paid pass intact.
		a.clock.Advance(day)
		endDuringPass := now()
		res = land(billing.DeclaredBilling{AsOf: endDuringPass, AdminGrants: []billing.DeclaredAdminGrant{{SourceID: movedComp.SourceID, EndsAt: &endDuringPass}}})
		require.Equal(t, []string{movedComp.SourceID}, res.Updated)
		check(paidEnd.Add(-time.Second), true)
		check(paidEnd, false)
		check(paidEnd.Add(day), false)

		// End a moved comp remainder after it has already started.
		a.clock.Advance(10 * day)
		comp2Start := now()
		comp2End := comp2Start.Add(10 * day)
		movedComp2 := billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: "moved-comp-active-remainder", StartsAt: comp2Start, EndsAt: &comp2End}
		res = land(billing.DeclaredBilling{AsOf: comp2Start, AdminGrants: []billing.DeclaredAdminGrant{movedComp2}})
		require.Equal(t, []string{movedComp2.SourceID}, res.Imported)
		a.clock.Advance(2 * day)
		paid2At := now()
		publicPurchase(t, a, p, price.ID, 1, 9_990_000, "pass-moves-imported-comp-2")
		paid2End := paid2At.Add(5 * day)
		// Advance into the moved remainder [paid2End, paid2End+8d).
		a.clock.Advance(6 * day)
		endInRemainder := now()
		require.True(t, endInRemainder.After(paid2End))
		res = land(billing.DeclaredBilling{AsOf: endInRemainder, AdminGrants: []billing.DeclaredAdminGrant{{SourceID: movedComp2.SourceID, EndsAt: &endInRemainder}}})
		require.Equal(t, []string{movedComp2.SourceID}, res.Updated)
		check(endInRemainder.Add(-time.Microsecond), true)
		check(endInRemainder, false)
	})
}

func TestStaffAccessPaging(t *testing.T) {
	t.Run("OR-J27-S34/staff-grants-page-through-independent-and-derived-history", func(t *testing.T) {
		const count = 2100
		a, _, sub := purchasedMembershipWith(t, 30*24, atMicrosecond)
		ctx := t.Context()
		at := a.clock.Now()
		table := func(name string) string { return pgx.Identifier{a.schema, name}.Sanitize() }
		params := billing.EntitlementGrantListParams{
			CustomerIDs: []billing.CustomerID{sub.CustomerID},
			ProductIDs:  []billing.ProductID{sub.ProductID},
			PageRequest: billing.PageRequest{Limit: 200},
		}
		page := func() *billing.ListPage[billing.EntitlementGrant] {
			t.Helper()
			result, err := invoke[*billing.ListPage[billing.EntitlementGrant]](ctx, a.alphaRemote, "ListEntitlementGrants", params)
			require.NoError(t, err)
			return result
		}

		type window struct {
			id     billing.EntitlementGrantID
			status string
		}
		var want []window
		for _, item := range page().Items {
			want = append(want, window{item.ID, item.Status})
		}

		rows, err := a.pool.Query(ctx, `
			INSERT INTO `+table("product_access")+`
				(merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, actor, grant_reason)
			SELECT $1, $2, $3, 'grant', 'paging:' || n,
			       $4::timestamptz + CASE n % 3 WHEN 0 THEN interval '1 hour' ELSE interval '-2 hours' END,
			       $4::timestamptz + CASE n % 3 WHEN 1 THEN interval '-1 hour' ELSE interval '2 hours' END,
			       'critical', 'comp'
			FROM generate_series(1, $5::int) n
			RETURNING id, starts_at, ends_at`, a.alpha.MerchantID().UUID(), sub.CustomerID.UUID(), sub.ProductID.UUID(), at, count)
		require.NoError(t, err)
		grants, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (window, error) {
			var grant window
			var start, end time.Time
			err := row.Scan(&grant.id, &start, &end)
			grant.status = "active"
			if start.After(at) {
				grant.status = "scheduled"
			} else if !end.After(at) {
				grant.status = "expired"
			}
			return grant, err
		})
		require.NoError(t, err)
		require.Len(t, grants, count)
		want = append(want, grants...)

		rows, err = a.pool.Query(ctx, `
			WITH invoices AS (
				INSERT INTO `+table("invoices")+`
					(merchant_id, customer_id, subscription_id, origin, status, payment_status, currency,
					 total, subtotal, number, collection_method, subscription_bill_kind,
					 period_starts_at, period_ends_at, due_at, completed_at, finalized_at,
					 dunning_declines, dunning_transient_declines)
				SELECT $1, $2, $3, 'subscription', 'paid', 'succeeded', 'USD', 0, 0, 10000 + n,
				       'charge_automatically', 'renewal', starts_at, ends_at, starts_at, starts_at, starts_at, 0, 0
				FROM generate_series(1, $6::int) n
				CROSS JOIN LATERAL (
					SELECT $5::timestamptz - n * interval '1 millisecond' AS starts_at,
					       $5::timestamptz - n * interval '1 millisecond' + interval '1 hour' AS ends_at
				) period
				RETURNING merchant_id, customer_id, id, subscription_id, period_starts_at, period_ends_at
			), lines AS (
				INSERT INTO `+table("invoice_lines")+`
					(merchant_id, customer_id, invoice_id, position, subscription_id, product_id, description,
					 ownership, claim_key, quantity, unit_amount, amount, service_starts_at, service_ends_at)
				SELECT merchant_id, customer_id, id, 0, subscription_id, $4, 'Access', 'unique', $4::uuid::text, 1, 0, 0,
				       period_starts_at, period_ends_at
				FROM invoices
				RETURNING service_starts_at
			)
			SELECT service_starts_at FROM lines`,
			a.alpha.MerchantID().UUID(), sub.CustomerID.UUID(), sub.ID.UUID(), sub.ProductID.UUID(), at.Add(-24*time.Hour), count)
		require.NoError(t, err)
		derived, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (window, error) {
			var start time.Time
			err := row.Scan(&start)
			id := uuidutil.DerivedV7(start, sub.ID.UUID(), string(models.AccessSourceSubscription)+":"+sub.ProductID.UUID().String())
			return window{billing.EntitlementGrantID(id), "expired"}, err
		})
		require.NoError(t, err)
		require.Len(t, derived, count)
		want = append(want, derived...)

		rank := map[string]int{"active": 0, "scheduled": 1, "expired": 2, "revoked": 2}
		slices.SortFunc(want, func(a, b window) int {
			if byRank := rank[a.status] - rank[b.status]; byRank != 0 {
				return byRank
			}
			return strings.Compare(b.id.UUID().String(), a.id.UUID().String())
		})

		walk := func(afterFirstPage func()) {
			t.Helper()
			params.Cursor = ""
			var got []window
			for {
				result := page()
				for _, item := range result.Items {
					got = append(got, window{item.ID, item.Status})
				}
				require.LessOrEqual(t, len(got), len(want), "paging repeated rows")
				if params.Cursor == "" && afterFirstPage != nil {
					afterFirstPage()
				}
				if result.Next == "" {
					require.False(t, result.HasMore)
					break
				}
				require.True(t, result.HasMore)
				require.NotEmpty(t, result.Items)
				require.NotEqual(t, params.Cursor, result.Next)
				params.Cursor = result.Next
			}
			require.Len(t, got, len(want), "paging omitted rows")
			for i := range want {
				require.Equal(t, want[i], got[i], "position %d", i)
			}
		}
		walk(nil)
		walk(func() { a.clock.Advance(90 * time.Minute) })

		params.Cursor = pagination.Encode(want[0].id.UUID())
		_, err = invoke[*billing.ListPage[billing.EntitlementGrant]](ctx, a.alphaRemote, "ListEntitlementGrants", params)
		requireCode(t, err, billing.CodeInvalidCursor)
	})
}
