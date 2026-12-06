//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/incidents"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func TestCalendarSubscription(t *testing.T) {
	t.Run("OR-J14-S07/calendar-anchor-survives-short-month-restart-and-archive", func(t *testing.T) {
		// Bought on the next 31 January: February is short, March and April
		// are not.
		var anchor time.Time
		a, provider := newPaymentWorld(t, func(w *world) {
			anchor = nextDate(w.clock, time.January, 31).Add(12*time.Hour + 34*time.Minute + 56*time.Second)
			w.clock.advanceTo(anchor)
		})
		february := time.Date(anchor.Year(), time.March, 0, 12, 34, 56, 0, time.UTC)
		march := time.Date(anchor.Year(), time.March, 31, 12, 34, 56, 0, time.UTC)
		april := time.Date(anchor.Year(), time.April, 30, 12, 34, 56, 0, time.UTC)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "calendar", DisplayName: "Monthly membership", Entitlements: []string{"calendar:paid"}})
		require.NoError(t, err)
		for _, invalid := range []billing.CreatePriceParams{
			{ProductID: product.ID, Key: "ambiguous", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(720), BillingIntervalMonths: ptr(1)}},
			{ProductID: product.ID, Key: "zero", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(0)}},
			{ProductID: product.ID, Key: "overflow", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(1201)}},
			{ProductID: product.ID, Key: "solana", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(1), SellVia: []catalog.SellVia{catalog.SellViaSolana}}},
		} {
			_, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", invalid)
			require.ErrorIs(t, err, billing.ErrInvalid)
		}
		require.Empty(t, provider.effects(t), "invalid or unsupported calendar terms cannot move money")
		document, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
products:
  calendar-doc:
    display_name: Calendar catalog
    prices:
      monthly:
        kind: fixed
        fixed:
          amount: 20 USD
          billing_interval: 1 month
      fixed:
        kind: fixed
        fixed:
          amount: 20 USD
          billing_interval: 30 days
`))
		require.NoError(t, err)
		_, err = declare(t, a.alpha, document)
		require.NoError(t, err)
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{Keys: []string{"calendar-doc"}})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		require.Len(t, products.Items[0].Prices, 2)
		for _, authored := range products.Items[0].Prices {
			if authored.Key == "monthly" {
				require.Equal(t, ptr(1), authored.BillingIntervalMonths)
				require.Nil(t, authored.BillingIntervalHours)
			}
			if authored.Key == "fixed" {
				require.Equal(t, ptr(720), authored.BillingIntervalHours)
				require.Nil(t, authored.BillingIntervalMonths)
			}
		}

		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)
		require.Nil(t, price.BillingIntervalHours)
		require.Equal(t, 1, *price.BillingIntervalMonths)
		token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "calendar-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Nil(t, invoice.Lines[0].BillingIntervalHours)
		require.Equal(t, 1, *invoice.Lines[0].BillingIntervalMonths)
		subID := *invoice.Lines[0].SubscriptionID
		sub, err := a.alpha.Subscriptions().Get(t.Context(), subID)
		require.NoError(t, err)
		sameInstant(t, february, *sub.CurrentPeriodEndsAt)

		status, raw = a.request(t, http.MethodGet, "/v1/me/mandates", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var mandates billing.ListPage[billing.Mandate]
		require.NoError(t, json.Unmarshal(raw, &mandates))
		// The subscription's mandate, beside the collection mandate of
		// the default its card became.
		require.Len(t, mandates.Items, 2)
		i := slices.IndexFunc(mandates.Items, func(a billing.Mandate) bool { return a.Kind == billing.MandateRecurring })
		require.GreaterOrEqual(t, i, 0)
		terms := mandates.Items[i].Subscription
		require.NotNil(t, terms)
		require.Equal(t, subID, terms.ID)
		require.Nil(t, terms.BillingIntervalHours)
		require.Equal(t, ptr(1), terms.BillingIntervalMonths)
		same(t, sub.CurrentPeriodEndsAt, terms.NextChargeAt)

		fixed, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "fixed", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(720)}})
		require.NoError(t, err)
		preview, err := a.alpha.Catalog().PreviewMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: price.ID, ToPriceID: fixed.ID})
		require.NoError(t, err)
		require.Equal(t, 0, preview.Blocked)
		require.Equal(t, 1, preview.Scheduled)

		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		resumed, err := invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", subID)
		require.NoError(t, err)
		sameInstant(t, *sub.CurrentPeriodEndsAt, *resumed.CurrentPeriodEndsAt)
		require.Len(t, provider.effects(t), 1, "cancel and resume retain the paid calendar period")

		// Replacing the catalog price cannot rewrite this customer's paid agreement.
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(2)}})
		require.NoError(t, err)
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(-time.Microsecond))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Len(t, provider.effects(t), 1, "no early calendar charge")
		a.clock.Advance(time.Microsecond)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			s, err := a.alpha.Subscriptions().Get(t.Context(), subID)
			return err == nil && s.CurrentPeriodEndsAt.Equal(march)
		}, 20*time.Second, 20*time.Millisecond)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Len(t, provider.effects(t), 2, "duplicate due workers collect one calendar period")

		// A restart after February must recover the 31st, not repeat February's elapsed days.
		require.NoError(t, fleet.Stop(context.Background()))
		require.NoError(t, a.engine.Close(context.Background()))
		a.engine, err = embedded.New(t.Context(), a.cfg, a.deps)
		require.NoError(t, err)
		a.alpha, err = declaredMerchant(a.engine, "alpha")
		require.NoError(t, err)
		fleet = quietFleet(t, a.world)
		a.clock.advanceTo(march.Add(time.Hour))
		provider.core.SetDecline("4242", "insufficient_funds")
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		var declined *billing.Subscription
		eventually(t, func() bool {
			var err error
			declined, err = a.alpha.Subscriptions().Get(t.Context(), subID)
			return err == nil && declined.Status == billing.SubscriptionStatus("past_due") &&
				declined.Dunning != nil && declined.Dunning.NextRetryAt != nil
		}, 20*time.Second, 20*time.Millisecond, "the declined calendar renewal schedules a retry")
		sameInstant(t, march, *declined.CurrentPeriodEndsAt)
		require.Len(t, provider.effects(t), 2, "a declined calendar renewal charges nothing")
		provider.core.SetDecline("4242", "")
		a.clock.advanceTo(*declined.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			s, err := a.alpha.Subscriptions().Get(t.Context(), subID)
			return err == nil && s.CurrentPeriodStartsAt.Equal(march) && s.CurrentPeriodEndsAt.Equal(april)
		}, 20*time.Second, 20*time.Millisecond)
		for _, effect := range provider.effects(t) {
			require.EqualValues(t, 1000, effect.Amount)
		}
		require.Len(t, provider.effects(t), 3)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"calendar:paid"}, At: april.Add(-time.Microsecond)})
		require.NoError(t, err)
		require.True(t, access.Entitlements["calendar:paid"], "default access follows each unequal calendar period")
		_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{DisplayName: catalog.Value("Renamed")})
		require.NoError(t, err)
		require.NoError(t, fleet.Stop(context.Background()))
		archive := archiveBytes(t, a.alpha)
		_, restored := archiveTarget(t, a.world)
		_, err = importArchive(t.Context(), restored, bytes.NewReader(archive))
		require.NoError(t, err)
		copy, err := restored.Subscriptions().Get(t.Context(), subID)
		require.NoError(t, err)
		sameInstant(t, march, *copy.CurrentPeriodStartsAt)
		sameInstant(t, april, *copy.CurrentPeriodEndsAt)
		copyInvoice, err := restored.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, 1, *copyInvoice.Lines[0].BillingIntervalMonths)
		require.Nil(t, copyInvoice.Lines[0].BillingIntervalHours)
		require.Len(t, provider.effects(t), 3, "archive transfer never collects a payment")
		refund, err := a.alpha.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, billing.RefundPaymentParams{Full: true, Reason: "Refund the initial calendar period"}, openrails.WithIdempotencyKey("calendar-first-refund"))
		require.NoError(t, err)
		require.EqualValues(t, -10_000_000, parseUSD(t, refund.Amount))
		require.Empty(t, incidentsOf(t, a.alpha, incidents.AccessRefunded, "", ""), "the calendar line identifies its exact initial access window")
		access, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"calendar:paid"}, At: april.Add(-time.Microsecond)})
		require.NoError(t, err)
		require.True(t, access.Entitlements["calendar:paid"], "refunding January leaves March's paid access intact")
	})

	t.Run("OR-J14-S202/a-cadence-change-keeps-its-calendar-anchor-past-a-voided-period", func(t *testing.T) {
		// Monthly from the next 31 January, then quarterly from February's
		// last day, whose calendar runs to the same day in May, August and
		// November: never the 31st's (April 30, July 31, October 31).
		var bought time.Time
		a, provider := newPaymentWorld(t, func(w *world) {
			bought = nextDate(w.clock, time.January, 31).Add(9 * time.Hour)
			w.clock.advanceTo(bought)
		})
		changed := time.Date(bought.Year(), time.March, 0, 9, 0, 0, 0, time.UTC)
		quarter := func(n int) time.Time {
			return time.Date(changed.Year(), changed.Month()+time.Month(3*n), changed.Day(), 9, 0, 0, 0, time.UTC)
		}
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "calendar-cadence", DisplayName: "Membership", Entitlements: []string{"calendar:paid"}})
		require.NoError(t, err)
		monthly, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)
		quarterly, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "quarterly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(24_000_000), BillingIntervalMonths: ptr(3)}})
		require.NoError(t, err)
		token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: monthly.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "calendar-cadence-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		subID := *paidCheckoutInvoice(t, a, raw).Lines[0].SubscriptionID
		_, err = a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: monthly.ID, ToPriceID: quarterly.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)

		fleet := quietFleet(t, a.world)
		renews := func(n int) {
			t.Helper()
			a.clock.advanceTo(quarter(n))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			eventually(t, func() bool {
				s, err := a.alpha.Subscriptions().Get(t.Context(), subID)
				return err == nil && s.CurrentPeriodStartsAt.Equal(quarter(n)) && s.CurrentPeriodEndsAt.Equal(quarter(n+1)) && *s.PriceID == quarterly.ID
			}, 20*time.Second, 20*time.Millisecond, "the renewal at %s bills the quarter to %s", quarter(n), quarter(n+1))
		}
		renews(0)
		renews(1)

		// The quarter just paid is voided: no paid period leads back to
		// where the quarterly calendar began.
		mid := a.alpha.MerchantID().UUID()
		voided, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
			" SET status = 'void', voided_at = $3, completed_at = NULL WHERE merchant_id = $1 AND subscription_id = $2 AND period_starts_at = $4 AND status = 'paid'",
			mid, subID.UUID(), a.clock.Now(), quarter(1))
		require.NoError(t, err)
		require.EqualValues(t, 1, voided.RowsAffected())
		renews(2)
		effects := provider.effects(t)
		require.Len(t, effects, 4, "the purchase and three quarters")
		for i, want := range []int64{1000, 2400, 2400, 2400} {
			require.EqualValues(t, want, effects[i].Amount)
		}

		// The migration's fill-in derives, from this history, the anchor the
		// renewals stored, in a transaction no other write of the row enters.
		subscriptions := pgx.Identifier{a.schema, "subscriptions"}.Sanitize()
		anchor := func(q interface {
			QueryRow(context.Context, string, ...any) pgx.Row
		}) *time.Time {
			var at *time.Time
			require.NoError(t, q.QueryRow(t.Context(), "SELECT calendar_anchor_at FROM "+subscriptions+" WHERE merchant_id = $1 AND id = $2", mid, subID.UUID()).Scan(&at))
			return at
		}
		stored := anchor(a.pool)
		require.NotNil(t, stored)
		sameInstant(t, changed, *stored)
		body, err := postgresmigrations.FS.ReadFile("0008_subscription_calendar_anchor.up.sql")
		require.NoError(t, err)
		var fill string
		for _, statement := range strings.Split(string(body), ";\n") {
			if strings.Contains(statement, "UPDATE billing.subscriptions") {
				fill = statement
			}
		}
		require.NotEmpty(t, fill)
		fill, err = sqlschema.Rewrite(fill, a.schema)
		require.NoError(t, err)
		tx, err := a.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		_, err = tx.Exec(t.Context(), "UPDATE "+subscriptions+" SET calendar_anchor_at = NULL WHERE merchant_id = $1 AND id = $2", mid, subID.UUID())
		require.NoError(t, err)
		require.Nil(t, anchor(tx))
		_, err = tx.Exec(t.Context(), fill)
		require.NoError(t, err)
		filled := anchor(tx)
		require.NotNil(t, filled, "the fill-in dates the current quarter")
		sameInstant(t, changed, *filled)
	})
}
