//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/grants"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func publicGrant(t *testing.T, a *authorityWorld, key string, hours int) billing.ProductAccessGrant {
	t.Helper()
	product, err := a.alphaRemote.CreateProduct(t.Context(), billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"library:read"}})
	require.NoError(t, err)
	grants, err := a.alphaRemote.CreateProductAccess(t.Context(), key, []billing.CreateProductAccessParams{{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), ProductID: product.ID, Hours: ptr(hours), Reason: billing.GrantReasonComp}})
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Equal(t, product.ID, grants[0].ProductID)
	require.Equal(t, billing.ProductAccessSourceGrant, grants[0].SourceType)
	return grants[0]
}

func publicPastClock(w *world, ago time.Duration) {
	// PostgreSQL's public timestamps have microsecond precision. Pin the
	// controlled input to that precision before creating any domain facts.
	w.clock.Advance(w.clock.Now().Truncate(time.Microsecond).Add(-ago).Sub(w.clock.Now()))
}

func publicAccess(t *testing.T, a *authorityWorld, at time.Time, expected bool) {
	t.Helper()
	check, err := a.alphaRemote.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Entitlements: []string{"library:read", "never:granted"}, At: at})
	require.NoError(t, err)
	require.Equal(t, expected, check.Entitlements["library:read"], at.String())
	require.False(t, check.Entitlements["never:granted"])
}

func TestPublicEntitlements(t *testing.T) {
	t.Run("OR-J38-S96/consumable-purchases-do-not-report-duplicate-ownership", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		consumable, price := publicSale(t, a, "repeat-consumable", 5_000_000, nil)
		unique, uniquePrice := publicSale(t, a, "duplicate-unique", 5_000_000, nil)
		buy := func(price billing.PriceID, key string) billing.Invoice {
			t.Helper()
			input := billing.CreateMyInvoiceParams{Lines: []billing.InvoiceLineParams{{PriceID: price}}, ExpectedTotal: ptr(int64(5_000_000)), Reusable: ptr(false),
				Payment: &billing.InvoicePaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/invoices", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var invoice billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &invoice))
			require.Equal(t, billing.InvoiceComplete, invoice.Status)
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
		convergeCustomer := func() []billing.Finding {
			t.Helper()
			_, err := converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
			require.NoError(t, err)
			findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "consistency.duplicate.ownership"})
			require.NoError(t, err)
			return findings.Items
		}
		require.Empty(t, convergeCustomer())
		windows, err := a.alpha.ListProductAccess(t.Context(), billing.ProductAccessListParams{CustomerIDs: []billing.CustomerID{owned.CustomerID}, ProductIDs: []billing.ProductID{consumable.ID}, LiveOnly: true})
		require.NoError(t, err)
		require.Len(t, windows.Items, 2)
		_, err = a.alpha.UpdateProduct(t.Context(), unique.ID, billing.UpdateProductParams{Ownership: catalog.Value(catalog.OwnershipUnique)})
		require.NoError(t, err)
		findings := convergeCustomer()
		require.Len(t, findings, 1)
		require.Contains(t, findings[0].SubjectKey, unique.ID.UUID().String())
		journal.money(t, 4, 2000)
	})

	t.Run("OR-J27-S01/purchase-and-grant-overlap-counts-once", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) { publicPastClock(w, 72*time.Hour) })
		_, price := publicSale(t, a, "purchased-day", 9_990_000, ptr(24))
		invoice := publicPurchase(t, a, p, price.ID, 1, 9_990_000, "overlap-purchase")
		start := a.clock.Now()
		a.clock.Advance(12 * time.Hour)
		grant := publicGrant(t, a, "overlapping-comp", 24)
		require.Equal(t, start.Add(12*time.Hour), *grant.StartsAt)
		require.Equal(t, start.Add(36*time.Hour), *grant.EndsAt)
		for _, hours := range []int{0, 12, 24, 35} {
			publicAccess(t, a, start.Add(time.Duration(hours)*time.Hour), true)
		}
		publicAccess(t, a, start.Add(36*time.Hour), false)
		a.clock.Advance(24 * time.Hour)
		tenure, err := a.alphaRemote.GetAccessTenure(t.Context(), invoice.CustomerID, billing.GetAccessTenureParams{Entitlements: []string{"library:read"}})
		require.NoError(t, err)
		require.EqualValues(t, 129600, *tenure.Seconds["library:read"], "36 hours, not the sum of two overlapping 24-hour sources")
	})
	t.Run("OR-J27-S02/revoking-one-source-preserves-the-other", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) { publicPastClock(w, 72*time.Hour) })
		first := publicGrant(t, a, "short-source", 24)
		second := publicGrant(t, a, "surviving-source", 48)
		a.clock.Advance(time.Hour)
		require.NoError(t, a.alphaRemote.RevokeProductAccess(t.Context(), first.ID, billing.RevokeProductAccessParams{Reason: "One complimentary source ends"}))
		var granter, revoker *string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT g.actor, r.actor FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" pa JOIN "+
			pgx.Identifier{a.schema, "grants"}.Sanitize()+" g ON g.merchant_id = pa.merchant_id AND g.id = pa.grant_id JOIN "+
			pgx.Identifier{a.schema, "grants"}.Sanitize()+" r ON r.merchant_id = g.merchant_id AND r.supersedes_id = g.id AND r.event = 'revoke' WHERE pa.merchant_id = $1 AND pa.id = $2",
			a.alpha.MerchantID().UUID(), first.ID.UUID()).Scan(&granter, &revoker))
		require.NotNil(t, granter)
		require.Equal(t, granter, revoker, "the revoke names the staff member who made it, as the grant does")
		publicAccess(t, a, a.clock.Now(), true)
		publicAccess(t, a, first.StartsAt.Add(24*time.Hour), true)
		publicAccess(t, a, *second.EndsAt, false)
		rows, err := a.alphaRemote.ListProductAccess(t.Context(), billing.ProductAccessListParams{IDs: []billing.ProductAccessID{first.ID, second.ID}})
		require.NoError(t, err)
		require.Len(t, rows.Items, 2)
		for _, row := range rows.Items {
			if row.ID == first.ID {
				require.NotNil(t, row.RevokedAt)
			} else {
				require.Equal(t, second.ID, row.ID)
				require.Nil(t, row.RevokedAt)
			}
		}

		// A dated revoke from an Ops finding also revokes the grant, names
		// its staff member, and stays revoked through re-projection.
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		asOf := second.StartsAt.Add(30 * time.Minute).UTC().Truncate(time.Second)
		rec := recommend.RevokeProductAccessRec(second.ID.UUID().String(), asOf.Format(time.RFC3339), nil)
		var finding reconcile.FindingRecord
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			finding, err = (&reconcile.PGStore{DB: database, Now: a.clock.Now}).RaiseFinding(ctx, reconcile.RaisedFinding{Type: reconcile.FindingAccessUnjustified,
				SubjectKey: "product_access:" + second.ID.UUID().String(), Severity: reconcile.SeverityHigh, Evidence: map[string]any{recommend.EvidenceKey: rec.Map()}})
			return err
		}))
		_, err = a.alphaRemote.ResolveFinding(t.Context(), billing.FindingID(finding.ID), billing.ResolveFindingParams{Outcome: billing.FindingApprove, Notes: "dated revoke"})
		require.NoError(t, err)
		datedRevoke := func() {
			t.Helper()
			var granter, revoker *string
			var effective, revokedAt time.Time
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT g.actor, r.actor, r.starts_at, pa.revoked_at FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" pa JOIN "+
				pgx.Identifier{a.schema, "grants"}.Sanitize()+" g ON g.merchant_id = pa.merchant_id AND g.id = pa.grant_id JOIN "+
				pgx.Identifier{a.schema, "grants"}.Sanitize()+" r ON r.merchant_id = g.merchant_id AND r.supersedes_id = g.id AND r.event = 'revoke' WHERE pa.merchant_id = $1 AND pa.id = $2",
				a.alpha.MerchantID().UUID(), second.ID.UUID()).Scan(&granter, &revoker, &effective, &revokedAt))
			require.NotNil(t, granter)
			require.Equal(t, granter, revoker, "the dated revoke names the staff member who made it")
			require.True(t, effective.Equal(asOf), "the grant's revoke takes effect at as_of: %s", effective)
			require.True(t, revokedAt.Equal(asOf), "the window ends at as_of: %s", revokedAt)
			publicAccess(t, a, a.clock.Now(), false)
		}
		datedRevoke()
		customer := uuid.MustParse(a.alice.ID)
		_, err = converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
		require.NoError(t, err)
		datedRevoke()
	})
	t.Run("OR-J27-S19/a-pass-bought-during-a-comp-starts-at-once-and-survives-its-revoke", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) { publicPastClock(w, 72*time.Hour) })
		product, price := publicSale(t, a, "comp-and-pass", 9_990_000, ptr(24))
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		granted, err := a.alphaRemote.CreateProductAccess(t.Context(), "comp", []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(48), Reason: billing.GrantReasonComp}})
		require.NoError(t, err)
		require.Len(t, granted, 1)
		a.clock.Advance(time.Hour)
		purchasedAt := a.clock.Now()
		publicPurchase(t, a, p, price.ID, 1, 9_990_000, "pass-during-comp")
		windows, err := a.alphaRemote.ListProductAccess(t.Context(), billing.ProductAccessListParams{CustomerIDs: []billing.CustomerID{customer}, ProductIDs: []billing.ProductID{product.ID}})
		require.NoError(t, err)
		require.Len(t, windows.Items, 2)
		var pass billing.ProductAccessGrant
		for _, window := range windows.Items {
			if window.SourceType == billing.ProductAccessSourcePurchase {
				pass = window
			}
		}
		require.NotNil(t, pass.StartsAt)
		require.NotNil(t, pass.EndsAt)
		require.Equal(t, purchasedAt, *pass.StartsAt)
		require.Equal(t, purchasedAt.Add(24*time.Hour), *pass.EndsAt)
		require.NoError(t, a.alphaRemote.RevokeProductAccess(t.Context(), granted[0].ID, billing.RevokeProductAccessParams{Reason: "Comp withdrawn"}))
		publicAccess(t, a, a.clock.Now(), true)
		windows, err = a.alphaRemote.ListProductAccess(t.Context(), billing.ProductAccessListParams{IDs: []billing.ProductAccessID{pass.ID}})
		require.NoError(t, err)
		require.Len(t, windows.Items, 1)
		require.Equal(t, pass, windows.Items[0], "revoking the comp leaves the paid window unchanged")
		require.Zero(t, accessEndedNotices(t, a.world, customer))
	})
	t.Run("OR-J27-S17/a-window-wider-than-its-grant-is-cut-back-to-the-grant", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) { publicPastClock(w, 72*time.Hour) })
		a.clock.Advance(48 * time.Hour)
		wide := publicGrant(t, a, "one-day-comp", 24)
		outside := publicGrant(t, a, "outside-comp", 24)
		narrowed := publicGrant(t, a, "narrowed-comp", 24)
		// Drift no writer makes: one window starts a day early and runs a month
		// late, one lies wholly after its grant. A narrowed window is normal.
		window := func(id billing.ProductAccessID, starts, ends time.Time) {
			t.Helper()
			_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" SET starts_at=$1, ends_at=$2 WHERE merchant_id=$3 AND id=$4",
				starts, ends, a.alpha.MerchantID().UUID(), id.UUID())
			require.NoError(t, err)
		}
		window(wide.ID, wide.StartsAt.Add(-24*time.Hour), wide.EndsAt.Add(30*24*time.Hour))
		window(outside.ID, outside.EndsAt.Add(24*time.Hour), outside.EndsAt.Add(48*time.Hour))
		window(narrowed.ID, *narrowed.StartsAt, narrowed.EndsAt.Add(-12*time.Hour))
		publicAccess(t, a, wide.EndsAt.Add(time.Hour), true)

		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		customer := uuid.MustParse(a.alice.ID)
		convergeCustomer := func() map[string]billing.FindingStatus {
			t.Helper()
			_, err := converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
			require.NoError(t, err)
			statuses := map[string]billing.FindingStatus{}
			for _, status := range []billing.FindingStatus{"reconcile_required", "requires_review", "auto_fixed"} {
				findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "derive.grant_effect.mismatch", Status: status})
				require.NoError(t, err)
				for _, f := range findings.Items {
					statuses[f.SubjectKey] = f.Status
				}
			}
			return statuses
		}
		subject := func(g billing.ProductAccessGrant) string { return "product_access:" + g.ID.UUID().String() }
		// Cutting access back waits for the merchant's destructive switch; a
		// window outside its grant is an operator's call.
		require.Equal(t, map[string]billing.FindingStatus{subject(wide): "reconcile_required", subject(outside): "requires_review"}, convergeCustomer())
		publicAccess(t, a, wide.EndsAt.Add(time.Hour), true)
		armDestructive(t, a, true)
		require.Equal(t, map[string]billing.FindingStatus{subject(wide): "auto_fixed", subject(outside): "requires_review"}, convergeCustomer())

		rows, err := a.alpha.ListProductAccess(t.Context(), billing.ProductAccessListParams{IDs: []billing.ProductAccessID{wide.ID, outside.ID}})
		require.NoError(t, err)
		require.Len(t, rows.Items, 2)
		for _, row := range rows.Items {
			require.Nil(t, row.RevokedAt)
			if row.ID == wide.ID {
				require.True(t, row.StartsAt.Equal(*wide.StartsAt), "starts at the grant's start: %s", row.StartsAt)
				require.True(t, row.EndsAt.Equal(*wide.EndsAt), "ends at the grant's end: %s", row.EndsAt)
			} else {
				require.True(t, row.StartsAt.Equal(outside.EndsAt.Add(24*time.Hour)), "an operator's window is left as found: %s", row.StartsAt)
			}
		}
		publicAccess(t, a, a.clock.Now(), true)
		publicAccess(t, a, wide.EndsAt.Add(time.Hour), false)
	})
	t.Run("OR-J27-S03/exact-window-boundaries-and-historical-tenure", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) { publicPastClock(w, 48*time.Hour) })
		grant := publicGrant(t, a, "six-hour-window", 6)
		for _, sample := range []struct {
			at      time.Time
			allowed bool
		}{{grant.StartsAt.Add(-time.Microsecond), false}, {*grant.StartsAt, true}, {grant.EndsAt.Add(-time.Microsecond), true}, {*grant.EndsAt, false}} {
			publicAccess(t, a, sample.at, sample.allowed)
		}
		exactCheckCacheMetadata(t, a, grant)
		for _, sample := range []struct {
			at      time.Time
			seconds int64
		}{{*grant.StartsAt, 0}, {grant.StartsAt.Add(3 * time.Hour), 10800}, {*grant.EndsAt, 21600}} {
			tenure, err := a.alphaRemote.GetAccessTenure(t.Context(), grant.CustomerID, billing.GetAccessTenureParams{Entitlements: []string{"library:read", "never:granted"}, At: sample.at})
			require.NoError(t, err)
			require.Equal(t, sample.seconds, *tenure.Seconds["library:read"])
			require.Zero(t, *tenure.Seconds["never:granted"])
		}
		_, err := a.alphaRemote.GetAccessTenure(t.Context(), grant.CustomerID, billing.GetAccessTenureParams{Entitlements: []string{"library:read"}, At: a.clock.Now().Add(time.Hour)})
		require.ErrorIs(t, err, billing.ErrInvalid)
	})
	t.Run("OR-J27-S04/archive-and-refund-obey-explicit-access-policy", func(t *testing.T) {
		for _, revoke := range []bool{false, true} {
			t.Run(map[bool]string{false: "keep-access", true: "revoke-purchased-access"}[revoke], func(t *testing.T) {
				a, p := newPaymentWorld(t)
				product, price := publicSale(t, a, "refund-policy", 9_990_000, nil)
				invoice := publicPurchase(t, a, p, price.ID, 1, 9_990_000, "refund-policy-purchase")
				_, err := a.alphaRemote.UpdateProduct(t.Context(), product.ID, billing.UpdateProductParams{Archived: catalog.Value(true)})
				require.NoError(t, err)
				publicAccess(t, a, time.Time{}, true)
				refund, err := a.alphaRemote.RefundPayment(t.Context(), "policy-refund", *invoice.Payment.PaymentID, billing.RefundPaymentParams{Full: true, RevokeAccess: revoke, Reason: "Explicit customer refund policy"})
				require.NoError(t, err)
				require.Equal(t, billing.PaymentSucceeded, refund.Status)
				publicAccess(t, a, time.Time{}, !revoke)
				if revoke {
					var requester, revoker *string
					require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT i.subject, r.actor FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" i JOIN "+
						pgx.Identifier{a.schema, "grants"}.Sanitize()+" r ON r.merchant_id = i.merchant_id AND r.event = 'revoke' AND r.reason = 'refund' WHERE i.merchant_id = $1 AND i.intent_type = 'stripe_refund'",
						a.alpha.MerchantID().UUID()).Scan(&requester, &revoker))
					require.NotNil(t, requester)
					require.Equal(t, requester, revoker, "the access revoke names who asked for the refund")
				}
				retained, err := a.alphaRemote.GetInvoice(t.Context(), invoice.ID)
				require.NoError(t, err)
				require.Equal(t, billing.InvoiceComplete, retained.Status)
				require.Equal(t, invoice.Payment.PaymentID, retained.Payment.PaymentID)
				payment, err := a.alphaRemote.GetPayment(t.Context(), *invoice.Payment.PaymentID)
				require.NoError(t, err)
				require.Equal(t, billing.PaymentRefunded, payment.Status)
				require.EqualValues(t, 9_990_000, payment.AmountRefunded)
				require.Len(t, p.effects(t), 2)
			})
		}
		membershipPayment := func(t *testing.T, a *authorityWorld, sub *billing.Subscription) billing.PaymentID {
			t.Helper()
			paid, err := a.alpha.ListPayments(t.Context(), billing.PaymentListParams{SubscriptionID: sub.ID})
			require.NoError(t, err)
			require.Len(t, paid.Items, 1)
			return paid.Items[0].ID
		}
		member := func(t *testing.T, a *authorityWorld, sub *billing.Subscription) bool {
			t.Helper()
			access, err := a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
			require.NoError(t, err)
			return access.Entitlements["membership:paid"]
		}
		t.Run("membership-renews-after-a-partial-or-kept-access-refund", func(t *testing.T) {
			a, _, sub := purchasedMembership(t)
			payment := membershipPayment(t, a, sub)
			_, err := a.alpha.RefundPayment(t.Context(), "membership-partial", payment, billing.RefundPaymentParams{Amount: 4_000_000, RevokeAccess: true, Reason: "Partial goodwill"})
			require.NoError(t, err)
			_, err = a.alpha.RefundPayment(t.Context(), "membership-rest", payment, billing.RefundPaymentParams{Full: true, Reason: "Rest, access kept"})
			require.NoError(t, err)
			current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, current.Status, "renewal stays scheduled")
			require.Equal(t, *sub.CurrentPeriodEndsAt, *current.CurrentPeriodEndsAt)
		})
		t.Run("membership-full-refund-revoking-access-ends-it", func(t *testing.T) {
			a, p, sub := purchasedMembership(t)
			a.clock.Advance(time.Hour)
			_, err := a.alpha.RefundPayment(t.Context(), "membership-full", membershipPayment(t, a, sub), billing.RefundPaymentParams{Full: true, RevokeAccess: true, Reason: "Refund and end"})
			require.NoError(t, err)
			ended, err := a.alpha.GetSubscription(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionStatus("canceled"), ended.Status, "the refunded membership renews no more")
			require.NotNil(t, ended.EndedAt)
			require.False(t, ended.EndedAt.After(a.clock.Now()), "it ends with the refund")
			require.False(t, ended.Resumable)
			require.False(t, member(t, a, sub))
			// Nothing stands between the customer and buying it again.
			token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
			again := billing.CreateMyInvoiceParams{Lines: []billing.InvoiceLineParams{{PriceID: *sub.PriceID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true), Payment: &billing.InvoicePaymentParams{Token: token}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/invoices", a.aliceToken, again, map[string]string{"Idempotency-Key": "membership-again"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var invoice billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &invoice))
			require.Equal(t, billing.InvoiceComplete, invoice.Status)
			require.True(t, member(t, a, sub))
		})
		t.Run("membership-full-refund-of-an-earlier-period-ends-it-at-period-end", func(t *testing.T) {
			a, p, sub := purchasedMembership(t)
			first := membershipPayment(t, a, sub)
			due := *sub.CurrentPeriodEndsAt
			a.clock.Advance(due.Sub(a.clock.Now()))
			runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 1)
			renewalSettled(t, a, p, sub, due)
			_, err := a.alpha.RefundPayment(t.Context(), "membership-first", first, billing.RefundPaymentParams{Full: true, RevokeAccess: true, Reason: "Refund the first period"})
			require.NoError(t, err)
			current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionStatus("canceled"), current.Status, "renewal stops")
			require.Equal(t, due.Add(due.Sub(*sub.CurrentPeriodStartsAt)), *current.CurrentPeriodEndsAt, "the newer paid period stays")
			require.True(t, member(t, a, sub))
		})
	})
}

func exactCheckCacheMetadata(t *testing.T, a *authorityWorld, grant billing.ProductAccessGrant) {
	t.Helper()
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	service := entitlements.NewEntitlementService(database, a.clock)
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	movie, err := a.alphaRemote.CreateProduct(ctx, billing.CreateProductParams{Key: "scheduled-movie", DisplayName: "Scheduled movie", Entitlements: []string{"movie:rental"}})
	require.NoError(t, err)
	start := *grant.StartsAt
	_, err = service.PushAccess(ctx, entitlements.PushAccessParams{
		UserID: a.alice.ID, CustomerID: grant.CustomerID.UUID(), ProductID: movie.ID.UUID(),
		SourceType: models.AccessSourceGrant, SourceID: "scheduled-movie", Actor: a.alice.ID, GrantReason: grants.ReasonComp,
		NotBefore: ptr(start.Add(time.Hour)), EndsAt: ptr(start.Add(4 * time.Hour)),
	})
	require.NoError(t, err)
	_, err = service.PushAccess(ctx, entitlements.PushAccessParams{
		UserID: a.alice.ID, CustomerID: grant.CustomerID.UUID(), ProductID: grant.ProductID.UUID(),
		SourceType: models.AccessSourceSubscription, SourceID: uuid.NewString(), Quantity: ptr(5),
		NotBefore: ptr(start.Add(2 * time.Hour)), EndsAt: ptr(start.Add(3 * time.Hour)),
	})
	require.NoError(t, err)

	check := func(params billing.CheckEntitlementsParams, headers map[string]string) billing.EntitlementCheck {
		t.Helper()
		status, raw := a.request(t, http.MethodPost, "/v1/app/entitlements/check", a.alphaKey.Secret, params, headers)
		require.Equal(t, http.StatusOK, status, string(raw))
		var out billing.EntitlementCheck
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}
	params := billing.CheckEntitlementsParams{CustomerID: grant.CustomerID, Entitlements: []string{"library:read", "movie:rental", "never:granted"}}
	// Unasked, both fields are present and null.
	status, raw := a.request(t, http.MethodPost, "/v1/app/entitlements/check", a.alphaKey.Secret, params, nil)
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
		a.clock.Advance(at.Sub(a.clock.Now()))
		out := check(validity, nil)
		require.Equal(t, &at, out.EvaluatedAt)
		require.Equal(t, map[string]bool{"library:read": tc.library, "movie:rental": tc.movie, "never:granted": false}, out.Entitlements)
		require.Equal(t, map[string]*int{"library:read": tc.seats, "movie:rental": nil, "never:granted": nil}, out.Quantities)
		if tc.nextHour == 0 {
			require.Nil(t, out.ValidUntil)
		} else {
			require.Equal(t, ptr(start.Add(time.Duration(tc.nextHour)*time.Hour)), out.ValidUntil)
		}
	}
}

func TestSubscriptionAccessRepair(t *testing.T) {
	t.Run("OR-J27-S05/future-subscription-repair-stays-closed", func(t *testing.T) {
		for _, removed := range []bool{false, true} {
			name := "close-future-window"
			if removed {
				name = "already-removed-window"
			}
			t.Run(name, func(t *testing.T) {
				a, _, sub := purchasedMembership(t)
				enableLifecycleMaintenance(t, a)
				database, err := producerDB(a.pool, a.schema)
				require.NoError(t, err)
				ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
				a.clock.Advance(time.Hour)
				closedAt := a.clock.Now().Truncate(time.Microsecond)
				a.clock.Advance(closedAt.Sub(a.clock.Now()))
				start, end := closedAt.Add(2*time.Hour), closedAt.Add(4*time.Hour)
				service := entitlements.NewEntitlementService(database, a.clock)
				window := subscriptionAccessWindow(t, a, service, sub, start, end)
				// Retained source drift is deliberate fixture state, not the normal chargeback writer.
				_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" SET status='canceled', cancel_type='chargeback', canceled_at=$1, ended_at=$1, lifecycle_rev=lifecycle_rev+1 WHERE merchant_id=$2 AND id=$3", closedAt, a.alpha.MerchantID().UUID(), sub.ID.UUID())
				require.NoError(t, err)
				if removed {
					// The previous boundary writer changed projections without terminating grants.
					_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" SET deleted_at=CASE WHEN starts_at >= $1 THEN $1 ELSE deleted_at END, ends_at=CASE WHEN starts_at < $1 AND (ends_at IS NULL OR ends_at > $1) THEN $1 ELSE ends_at END WHERE merchant_id=$2 AND source_type='subscription' AND source_id=$3 AND deleted_at IS NULL AND revoked_at IS NULL", closedAt, a.alpha.MerchantID().UUID(), sub.ID.UUID().String())
					require.NoError(t, err)
				} else {
					require.NoError(t, service.BoundSubscriptionAccess(ctx, sub.ID.UUID(), closedAt))
				}
				a.clock.Advance(3 * time.Hour)
				check := func(at time.Time, want bool) {
					t.Helper()
					answer, err := a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}, At: at})
					require.NoError(t, err)
					require.Equal(t, want, answer.Entitlements["membership:paid"])
				}
				check(a.clock.Now(), false)
				customer := sub.CustomerID.UUID()
				repair := converge.NewConvergeEngine(database, a.clock)
				if removed {
					armDestructive(t, a, false)
					_, err = repair.Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
					require.NoError(t, err)
					check(a.clock.Now(), false)
					assertGrantTermination(t, a, window.GrantID, nil)
					armDestructive(t, a, true)
				}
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
					assertGrantTermination(t, a, window.GrantID, &closedAt)
				}
			})
		}
	})
}

// Original grants stay immutable; a boundary is one additional event at business time.
func assertGrantTermination(t *testing.T, a *authorityWorld, grant uuid.UUID, at *time.Time) {
	t.Helper()
	var count int
	var startsAt *time.Time
	err := a.pool.QueryRow(t.Context(), "SELECT count(*), min(starts_at) FROM "+pgx.Identifier{a.schema, "grants"}.Sanitize()+" WHERE merchant_id=$1 AND supersedes_id=$2", a.alpha.MerchantID().UUID(), grant).Scan(&count, &startsAt)
	require.NoError(t, err)
	if at == nil {
		require.Zero(t, count)
	} else {
		require.Equal(t, 1, count)
		require.Equal(t, at.UTC(), startsAt.UTC())
	}
}

func TestSubscriptionAccessBoundary(t *testing.T) {
	t.Run("OR-J27-S06/closure-is-atomic-and-source-scoped", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		a.clock.Advance(time.Hour)
		bound := a.clock.Now().Truncate(time.Microsecond)
		a.clock.Advance(bound.Sub(a.clock.Now()))
		service := entitlements.NewEntitlementService(database, a.clock)
		end := bound.Add(4 * time.Hour)
		var windows []*models.ProductAccess
		for _, start := range []time.Time{bound.Add(-time.Microsecond), bound, bound.Add(time.Microsecond)} {
			window := subscriptionAccessWindow(t, a, service, sub, start, end)
			windows = append(windows, window)
		}
		// A manual grant overlaps the same product; it must survive the subscription closure.
		grants, err := a.alpha.CreateProductAccess(t.Context(), "unrelated-source", []billing.CreateProductAccessParams{{CustomerID: sub.CustomerID, ProductID: sub.ProductID, EndsAt: &end, Reason: billing.GrantReasonComp}})
		require.NoError(t, err)
		require.Len(t, grants, 1)
		var before string
		require.NoError(t, a.pool.QueryRow(ctx, "SELECT json_agg(g ORDER BY g.id)::text FROM "+pgx.Identifier{a.schema, "grants"}.Sanitize()+" g WHERE merchant_id=$1 AND event='grant'", a.alpha.MerchantID().UUID()).Scan(&before))
		rollback := errors.New("abort caller transaction")
		err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			require.NoError(t, entitlements.NewEntitlementService(database.NewWithPgxTx(tx), a.clock).BoundSubscriptionAccess(ctx, sub.ID.UUID(), bound))
			return rollback
		})
		require.ErrorIs(t, err, rollback)
		for _, window := range windows {
			retained, err := service.GetAccessByID(ctx, window.ID)
			require.NoError(t, err)
			require.Nil(t, retained.DeletedAt)
			require.Equal(t, end.UTC(), retained.EndsAt.UTC())
			assertGrantTermination(t, a, window.GrantID, nil)
		}
		// A merchant cannot close a different merchant's source by knowing its ID.
		require.NoError(t, service.BoundSubscriptionAccess(merchant.WithID(t.Context(), a.beta.MerchantID()), sub.ID.UUID(), bound))
		for _, window := range windows {
			assertGrantTermination(t, a, window.GrantID, nil)
		}
		results := make(chan error, 4)
		for range 4 {
			go func() { results <- service.BoundSubscriptionAccess(ctx, sub.ID.UUID(), bound) }()
		}
		for range 4 {
			require.NoError(t, <-results)
		}
		for i, window := range windows {
			if i == 0 {
				retained, err := service.GetAccessByID(ctx, window.ID)
				require.NoError(t, err)
				require.Equal(t, bound.UTC(), retained.EndsAt.UTC())
				assertGrantTermination(t, a, window.GrantID, nil)
			} else {
				assertGrantTermination(t, a, window.GrantID, &bound)
			}
		}
		var after string
		require.NoError(t, a.pool.QueryRow(ctx, "SELECT json_agg(g ORDER BY g.id)::text FROM "+pgx.Identifier{a.schema, "grants"}.Sanitize()+" g WHERE merchant_id=$1 AND event='grant'", a.alpha.MerchantID().UUID()).Scan(&after))
		require.Equal(t, before, after, "original grant facts must not change")
		a.clock.Advance(2 * time.Hour)
		answer, err := a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.True(t, answer.Entitlements["membership:paid"], "the independent grant still covers access")
	})
}

func TestSubscriptionAccessRepairRecheck(t *testing.T) {
	t.Run("OR-J27-S07/repair-rechecks-chargeback-after-detection", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		a.clock.Advance(time.Hour)
		bound := a.clock.Now().Truncate(time.Microsecond)
		a.clock.Advance(bound.Sub(a.clock.Now()))
		start, end := bound.Add(time.Hour), bound.Add(3*time.Hour)
		window := subscriptionAccessWindow(t, a, entitlements.NewEntitlementService(database, a.clock), sub, start, end)
		_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" SET deleted_at=$1 WHERE merchant_id=$2 AND id=$3", bound, a.alpha.MerchantID().UUID(), window.ID)
		require.NoError(t, err)
		// The source changes after detection, before the repair acquires its customer lock.
		fired := false
		remove := failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if fired || site.Point != failpoint.BeforeRepair || site.Kind != "derive.grant_effect.missing" {
				return nil
			}
			fired = true
			_, err := a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" SET status='canceled', cancel_type='chargeback', canceled_at=$1, ended_at=$1, lifecycle_rev=lifecycle_rev+1 WHERE merchant_id=$2 AND id=$3", bound, a.alpha.MerchantID().UUID(), sub.ID.UUID())
			return err
		})
		t.Cleanup(remove)
		customer := sub.CustomerID.UUID()
		repair := converge.NewConvergeEngine(database, a.clock)
		_, err = repair.Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
		require.NoError(t, err)
		require.True(t, fired)
		remove()
		var deletedAt *time.Time
		require.NoError(t, a.pool.QueryRow(ctx, "SELECT deleted_at FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), window.ID).Scan(&deletedAt))
		require.NotNil(t, deletedAt, "stale missing-effect repair must not restore the window")
		assertGrantTermination(t, a, window.GrantID, nil)
		armDestructive(t, a, true)
		_, err = repair.Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
		require.NoError(t, err)
		assertGrantTermination(t, a, window.GrantID, &bound)
	})
}

func TestSubscriptionAccessRepairPreservesSources(t *testing.T) {
	t.Run("OR-J27-S08/ordinary-and-uncertain-sources-keep-their-grants", func(t *testing.T) {
		for _, status := range []string{"canceled", "unverified"} {
			t.Run(status, func(t *testing.T) {
				a, _, sub := purchasedMembership(t)
				database, err := producerDB(a.pool, a.schema)
				require.NoError(t, err)
				ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
				a.clock.Advance(time.Hour)
				bound := a.clock.Now().Truncate(time.Microsecond)
				a.clock.Advance(bound.Sub(a.clock.Now()))
				start, end := bound.Add(time.Hour), bound.Add(3*time.Hour)
				window := subscriptionAccessWindow(t, a, entitlements.NewEntitlementService(database, a.clock), sub, start, end)
				_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" SET status=$1, cancel_type='user', canceled_at=$2, ended_at=$2, lifecycle_rev=lifecycle_rev+1 WHERE merchant_id=$3 AND id=$4", status, bound, a.alpha.MerchantID().UUID(), sub.ID.UUID())
				require.NoError(t, err)
				_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" SET deleted_at=$1 WHERE merchant_id=$2 AND id=$3", bound, a.alpha.MerchantID().UUID(), window.ID)
				require.NoError(t, err)
				enableLifecycleMaintenance(t, a)
				customer := sub.CustomerID.UUID()
				_, err = converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
				require.NoError(t, err)
				assertGrantTermination(t, a, window.GrantID, nil)
				var restored bool
				require.NoError(t, a.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE merchant_id=$1 AND grant_id=$2 AND deleted_at IS NULL)", a.alpha.MerchantID().UUID(), window.GrantID).Scan(&restored))
				require.True(t, restored, "ordinary and uncertain sources still repair missing windows")
				a.clock.Advance(2 * time.Hour)
				answer, err := a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
				require.NoError(t, err)
				require.True(t, answer.Entitlements["membership:paid"])
			})
		}
	})
}

func subscriptionAccessWindow(t *testing.T, a *authorityWorld, service *entitlements.EntitlementService, sub *billing.Subscription, start, end time.Time) *models.ProductAccess {
	t.Helper()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	_, err := service.PushAccess(ctx, entitlements.PushAccessParams{
		UserID: sub.CustomerID.UUID().String(), CustomerID: sub.CustomerID.UUID(), ProductID: sub.ProductID.UUID(),
		SourceType: models.AccessSourceSubscription, SourceID: sub.ID.UUID().String(), NotBefore: &start, EndsAt: &end,
	})
	require.NoError(t, err)
	// PushAccess returns the longest window of the source, which can be an older period.
	var id uuid.UUID
	require.NoError(t, a.pool.QueryRow(ctx, "SELECT id FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE merchant_id=$1 AND source_type='subscription' AND source_id=$2 AND starts_at=$3", a.alpha.MerchantID().UUID(), sub.ID.UUID().String(), start).Scan(&id))
	window, err := service.GetAccessByID(ctx, id)
	require.NoError(t, err)
	return window
}

func TestSubscriptionAccessRepairTerminated(t *testing.T) {
	t.Run("OR-J27-S09/an-ended-window-still-applies-its-recorded-revocation", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		armDestructive(t, a, true)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		a.clock.Advance(time.Hour)
		bound := a.clock.Now().Truncate(time.Microsecond)
		a.clock.Advance(bound.Sub(a.clock.Now()))
		start, end := bound.Add(time.Hour), bound.Add(2*time.Hour)
		window := subscriptionAccessWindow(t, a, entitlements.NewEntitlementService(database, a.clock), sub, start, end)
		_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" SET status='canceled', cancel_type='chargeback', canceled_at=$1, ended_at=$1, lifecycle_rev=lifecycle_rev+1 WHERE merchant_id=$2 AND id=$3", bound, a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NoError(t, err)
		_, err = a.pool.Exec(ctx, "UPDATE "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" SET ends_at=$1 WHERE merchant_id=$2 AND source_type='subscription' AND source_id=$3 AND starts_at < $1", bound, a.alpha.MerchantID().UUID(), sub.ID.UUID().String())
		require.NoError(t, err)
		// Model a committed revocation whose projection still needs repair.
		err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			ledger := grants.New(gen.New(tx), a.alpha.MerchantID().UUID())
			if err := ledger.LockCustomer(ctx, sub.CustomerID.UUID()); err != nil {
				return err
			}
			_, err := ledger.RevokeAsOf(ctx, window.GrantID, "chargeback", "", bound)
			return err
		})
		require.NoError(t, err)
		a.clock.Advance(3 * time.Hour)
		customer := sub.CustomerID.UUID()
		repair := converge.NewConvergeEngine(database, a.clock)
		for pass := range 2 {
			result, err := repair.Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &customer})
			require.NoError(t, err)
			var retracted bool
			require.NoError(t, a.pool.QueryRow(ctx, "SELECT revoked_at IS NOT NULL OR deleted_at IS NOT NULL FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), window.ID).Scan(&retracted))
			require.True(t, retracted, "an ended window must honor its already recorded grant revocation")
			assertGrantTermination(t, a, window.GrantID, &bound)
			if pass == 1 {
				require.Zero(t, result.AutoFixed, "a completed retraction must not be reported as fixed again")
			}
		}
	})
}

func TestImportedAdminGrants(t *testing.T) {
	t.Run("OR-J27-S10/imported-window-changes-and-replay", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		product, err := w.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "imported-comp", DisplayName: "Imported comp", Entitlements: []string{"comp:read"}})
		require.NoError(t, err)
		start := w.clock.Now().UTC().Truncate(time.Microsecond)
		grant := billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: "legacy-comp", StartsAt: start, EndsAt: ptr(start.Add(24 * time.Hour))}
		history := func() string {
			t.Helper()
			var state string
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT jsonb_build_object('grants', (SELECT jsonb_agg(g ORDER BY id) FROM "+pgx.Identifier{w.schema, "grants"}.Sanitize()+" g), 'access', (SELECT jsonb_agg(a ORDER BY id) FROM "+pgx.Identifier{w.schema, "product_access"}.Sanitize()+" a))::text").Scan(&state))
			return state
		}
		apply := func(asOf time.Time, decl billing.DeclaredAdminGrant, changed bool) {
			t.Helper()
			book := billing.DeclaredBilling{AsOf: asOf, AdminGrants: []billing.DeclaredAdminGrant{decl}}
			result, err := w.alpha.ImportBilling(t.Context(), book)
			require.NoError(t, err)
			if changed {
				require.Equal(t, []string{decl.SourceID}, result.Imported)
			} else {
				require.Equal(t, []string{decl.SourceID}, result.Skipped)
			}
			before := history()
			replay, err := w.alpha.ImportBilling(t.Context(), book)
			require.NoError(t, err)
			require.Empty(t, replay.Imported)
			require.Equal(t, []string{decl.SourceID}, replay.Skipped)
			require.Equal(t, before, history(), "replay changes neither the ledger nor its projection")
		}
		check := func(at time.Time, allowed bool) {
			t.Helper()
			got, err := w.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"comp:read"}, At: at})
			require.NoError(t, err)
			require.Equal(t, allowed, got.Entitlements["comp:read"], at.String())
		}
		apply(start, grant, true)
		grant.EndsAt = ptr(start.Add(48 * time.Hour))
		apply(start.Add(time.Hour), grant, true)
		check(start.Add(36*time.Hour), true)
		grant.EndsAt = ptr(start.Add(4 * time.Hour))
		apply(start.Add(2*time.Hour), grant, true)
		check(start.Add(3*time.Hour), true)
		check(start.Add(4*time.Hour), false)
		// The expired interval is revived by a later end.
		grant.EndsAt = ptr(start.Add(72 * time.Hour))
		apply(start.Add(5*time.Hour), grant, true)
		check(start.Add(4*time.Hour), false)
		check(start.Add(5*time.Hour), true)
		removed := billing.DeclaredAdminGrant{Customer: customer, Product: product.ID, SourceID: grant.SourceID, Removed: true}
		apply(start.Add(6*time.Hour), removed, true)
		check(start.Add(6*time.Hour-time.Microsecond), true)
		check(start.Add(6*time.Hour), false)
		apply(start.Add(7*time.Hour), grant, true)
		check(start.Add(6*time.Hour), false)
		check(start.Add(7*time.Hour), true)
		grant.StartsAt = start.Add(9 * time.Hour)
		grant.EndsAt = nil
		apply(start.Add(8*time.Hour), grant, true)
		check(start.Add(8*time.Hour), false)
		check(start.Add(9*time.Hour), true)
		apply(start.Add(10*time.Hour), grant, false)
		// Omission leaves the source's state alone.
		_, err = w.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: start.Add(11 * time.Hour)})
		require.NoError(t, err)
		check(start.Add(12*time.Hour), true)
		// Shortening to an end before AsOf grants no replacement interval.
		grant.EndsAt = ptr(start.Add(9*time.Hour + 30*time.Minute))
		apply(start.Add(12*time.Hour), grant, true)
		check(start.Add(12*time.Hour), false)
		check(start.Add(11*time.Hour), true)
		check(start.Add(30*time.Minute), true)
		before := history()
		stale := grant
		stale.EndsAt = nil
		for _, horizon := range []time.Time{start.Add(11 * time.Hour), start.Add(12 * time.Hour)} {
			result, err := w.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: horizon, AdminGrants: []billing.DeclaredAdminGrant{stale}})
			require.NoError(t, err)
			require.Equal(t, []string{stale.SourceID}, result.Blocked)
			require.Contains(t, result.Reasons[stale.SourceID], "as_of later than its last change")
			require.Empty(t, result.Imported)
			require.Empty(t, result.Skipped)
			require.Equal(t, before, history())
		}
		var events, roots, supersedes, revokes int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*), count(*) FILTER (WHERE event='grant'), count(*) FILTER (WHERE event='supersede'), count(*) FILTER (WHERE event='revoke') FROM "+pgx.Identifier{w.schema, "grants"}.Sanitize()).Scan(&events, &roots, &supersedes, &revokes))
		require.Equal(t, 13, events)
		require.Equal(t, 7, roots)
		require.Equal(t, 5, supersedes)
		require.Equal(t, 1, revokes)
		// The ordinary module projection can replay every stored grant twice.
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		for range 2 {
			require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				q := database.NewWithPgxTx(tx).Gen(ctx)
				ledger := grants.New(q, w.alpha.MerchantID().UUID())
				stored, err := q.ListGrantsByCustomer(ctx, gen.ListGrantsByCustomerParams{MerchantID: w.alpha.MerchantID().UUID(), CustomerID: customer.UUID()})
				if err != nil {
					return err
				}
				for _, g := range stored {
					if err := ledger.MaterializeGrant(ctx, g); err != nil {
						return err
					}
				}
				missing, err := ledger.MissingEffects(ctx, ptr(customer.UUID()), math.MaxInt32)
				require.NoError(t, err)
				require.Empty(t, missing)
				excess, err := ledger.UnretractedTerminations(ctx, ptr(customer.UUID()), math.MaxInt32)
				require.NoError(t, err)
				require.Empty(t, excess)
				return nil
			}))
			require.Equal(t, before, history())
		}

	})

	t.Run("OR-J27-S18/a-grant-of-unknown-start-runs-from-its-record-and-reads-unknown", func(t *testing.T) {
		a := newAuthorityWorld(t)
		product, err := a.alphaRemote.CreateProduct(t.Context(), billing.CreateProductParams{Key: "legacy-member", DisplayName: "Legacy member", Entitlements: []string{"member:read"}})
		require.NoError(t, err)
		// The catalog predates the import, as a host applies it first: tenure
		// counts a key only from when its product gained it.
		a.clock.Advance(72 * time.Hour)
		comped, longtime := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		recorded := a.clock.Now().UTC().Truncate(time.Microsecond)
		grant := func(customer billing.CustomerID, source string, fields map[string]any) map[string]any {
			g := map[string]any{"customer": customer, "product": product.ID, "source_id": source}
			for k, v := range fields {
				g[k] = v
			}
			return g
		}
		// The wire book omits starts_at: the source recorded none.
		book := func(asOf time.Time, declared ...map[string]any) billing.BillingImportResult {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, "/v1/merchant/billing-import", a.alphaKey.Secret, map[string]any{"as_of": asOf, "admin_grants": declared})
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.BillingImportResult
			require.NoError(t, json.Unmarshal(raw, &result))
			return result
		}
		allowed := func(customer billing.CustomerID, at time.Time) bool {
			t.Helper()
			got, err := a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"member:read"}, At: at})
			require.NoError(t, err)
			return got.Entitlements["member:read"]
		}
		windows := func(customer billing.CustomerID) []map[string]any {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/admin/product-access?customer_id="+customer.String(), a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var page struct {
				Data []map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(raw, &page))
			return page.Data
		}
		tenure := func(customer billing.CustomerID) map[string]any {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/admin/customers/"+customer.String()+"/access-tenure?entitlement=member:read", a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var out struct {
				Seconds map[string]any `json:"seconds"`
			}
			require.NoError(t, json.Unmarshal(raw, &out))
			return out.Seconds
		}
		count := func(where string, args ...any) (n int) {
			t.Helper()
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "grants"}.Sanitize()+" WHERE merchant_id=$1 AND "+where, append([]any{a.alpha.MerchantID().UUID()}, args...)...).Scan(&n))
			return n
		}
		comp := grant(comped, "legacy-member-comp", nil)
		staff := grant(longtime, "longtime-staff", map[string]any{"starts_at": recorded.Add(-48 * time.Hour)})
		first := book(recorded, comp, grant(longtime, "longtime-comp", nil), staff)
		require.Equal(t, []string{"legacy-member-comp", "longtime-comp", "longtime-staff"}, first.Imported, first.Reasons)
		require.Equal(t, 2, count("event='grant' AND starts_at IS NULL AND first_seen_at=$2", recorded), "stored unknown, its bound the instant it was recorded")
		require.Equal(t, 1, count("source_id='longtime-staff' AND starts_at=$2 AND first_seen_at IS NULL", recorded.Add(-48*time.Hour)))
		var held int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id=$1 AND customer_id=$2 AND starts_at=$3 AND deleted_at IS NULL", a.alpha.MerchantID().UUID(), comped.UUID(), recorded).Scan(&held))
		require.Equal(t, 1, held, "its window is held from the bound")

		require.False(t, allowed(comped, recorded.Add(-time.Microsecond)), "no access is invented before the record")
		require.True(t, allowed(comped, recorded))
		require.True(t, allowed(comped, recorded.Add(1000*time.Hour)), "open-ended")
		live := windows(comped)
		require.Len(t, live, 1)
		require.Contains(t, live[0], "starts_at")
		require.Nil(t, live[0]["starts_at"], "the API shows no start, never a guess")
		require.Equal(t, "active", live[0]["status"])
		var unknownStarts, knownStarts int
		for _, w := range windows(longtime) {
			if w["starts_at"] == nil {
				unknownStarts++
			} else {
				knownStarts++
				at, err := time.Parse(time.RFC3339Nano, w["starts_at"].(string))
				require.NoError(t, err)
				require.True(t, at.Equal(recorded.Add(-48*time.Hour)), "a declared start reads as declared: %s", at)
			}
		}
		require.Equal(t, [2]int{1, 1}, [2]int{unknownStarts, knownStarts})

		a.clock.Advance(3 * time.Hour)
		require.Equal(t, map[string]any{"member:read": nil}, tenure(comped), "tenure through an unrecorded start is unknown, not three hours")
		require.Equal(t, map[string]any{"member:read": float64(51 * 3600)}, tenure(longtime), "a known window over the comp's record keeps tenure known")

		events := count("true")
		replay := book(recorded.Add(time.Hour), comp, grant(longtime, "longtime-comp", nil), staff)
		require.Equal(t, []string{"legacy-member-comp", "longtime-comp", "longtime-staff"}, replay.Skipped, replay.Reasons)
		require.Equal(t, events, count("true"), "a re-declared unknown start is the same window, never filled by a later as_of")

		comp["ends_at"] = recorded.Add(5 * time.Hour)
		changed := book(recorded.Add(2*time.Hour), comp)
		require.Equal(t, []string{"legacy-member-comp"}, changed.Imported, changed.Reasons)
		require.True(t, allowed(comped, recorded.Add(4*time.Hour)))
		require.False(t, allowed(comped, recorded.Add(5*time.Hour)))
		require.Equal(t, 2, count("source_id='legacy-member-comp' AND event='grant' AND starts_at IS NULL AND first_seen_at=$2", recorded), "the replacement keeps the unknown start")
		for _, w := range windows(comped) {
			require.Nil(t, w["starts_at"])
		}
		require.Equal(t, map[string]any{"member:read": nil}, tenure(comped))

		// An unknown start cannot end by the time OpenRails first recorded it.
		refused := book(recorded.Add(3*time.Hour), grant(comped, "legacy-member-comp", map[string]any{"ends_at": recorded}), grant(comped, "legacy-member-late", map[string]any{"ends_at": recorded.Add(3 * time.Hour)}))
		require.Equal(t, []string{"legacy-member-comp", "legacy-member-late"}, refused.Blocked)
		for _, source := range refused.Blocked {
			require.Contains(t, refused.Reasons[source], "first recorded")
		}
		require.True(t, allowed(comped, recorded.Add(4*time.Hour)), "a refused declaration changes nothing")
	})
}
