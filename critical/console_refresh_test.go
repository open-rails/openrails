//go:build integration

package critical_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/stretchr/testify/require"
)

// The console reads when someone acts or comes back, never on a timer, and
// draws again only what changed.
func TestConsoleRefresh(t *testing.T) {
	t.Run("OR-J42-S49/an-idle-dashboard-reads-and-redraws-nothing-and-the-same-figures-redraw-no-chart", func(t *testing.T) {
		a, _, _ := staleAndLive(t, true)
		staff := consoleStaff(t, a, "console-metrics", billing.MerchantMetricsRead, billing.MerchantConfigRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}},
			map[string]consoleAction{"tick": func(context.Context) (any, error) {
				a.clock.Advance(time.Minute)
				return nil, nil
			}},
			"console-idle-dashboard-reads-and-redraws-nothing")
		require.NotZero(t, counts["POST /v1/metrics/batch"], "the dashboard reads its widgets")
		require.Empty(t, writes(counts), "watching the dashboard writes nothing")
	})

	t.Run("OR-J42-S50/the-dashboard-reads-each-figure-once-in-the-currency-it-shows", func(t *testing.T) {
		// Alice pays by card in USD and holds alpha's CREDITS: the page has
		// currencies to settle on.
		s, _ := unitPaymentWorld(t)
		credits := s.pack(t, "credits-20", "CREDITS", 2000, 365, unitPrice{"usd", 20_000_000, "USD"})
		s.buy(t, credits["usd"], 20_000_000, "console-figures-credits")
		staff := consoleStaff(t, s.a, "console-figures", billing.MerchantMetricsRead, billing.MerchantConfigRead)
		counts := consoleBrowser(t, s.a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil,
			"console-dashboard-reads-each-figure-once")
		t.Logf("dashboard metrics requests: %d", counts["POST /v1/metrics/batch"])
		require.Equal(t, 1, counts["GET /v1/metrics/dashboard"], "the layout is read once")
		require.Empty(t, writes(counts), "opening the dashboard writes nothing")
	})

	t.Run("OR-J42-S53/the-overview-asks-its-figures-in-one-request", func(t *testing.T) {
		a, _, _ := staleAndLive(t, true)
		staff := consoleStaff(t, a, "console-one-request", billing.MerchantMetricsRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil,
			"console-dashboard-loads-in-one-request")
		require.Equal(t, 1, counts["POST /v1/metrics/batch"], "the overview asks its figures in one request")
		require.Zero(t, counts["POST /v1/metrics/query"], "and no figure on its own")
	})

	t.Run("OR-J42-S55/a-product-picker-narrows-the-dashboard-to-the-products-picked", func(t *testing.T) {
		a, fixture := twoProductConsole(t)
		counts := consoleBrowser(t, a, fixture, nil, "console-product-picker-narrows-the-dashboard-to-a-product")
		require.Empty(t, writes(counts), "picking products writes nothing")
	})

	t.Run("OR-J42-S56/member-tiles-count-each-products-holders-apart", func(t *testing.T) {
		a, fixture := twoProductConsole(t)
		counts := consoleBrowser(t, a, fixture, nil, "console-member-tiles-count-each-product-apart")
		require.Empty(t, writes(counts), "reading members per product writes nothing")
	})

	t.Run("OR-J38-S50/console-bell-reads-when-opened-and-on-navigation-and-a-resolved-incident-leaves-it", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		for _, account := range []string{"accounts/nmi/1111111", "accounts/nmi/2222222"} {
			require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				_, err := incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{Merchant: a.alpha.MerchantID().UUID(), Type: incidents.ConfigInvalid,
					Subject: merchantdocs.UndeclaredAccountSubject + account, Action: account + ": declare the account's credentials under any PSP key."})
				return err
			}))
		}
		needing := func() []billing.Incident {
			var out []billing.Incident
			for _, f := range incidentsOf(t, a.alpha, "", "", "") {
				if f.NeedsPerson {
					out = append(out, f)
				}
			}
			return out
		}
		before := len(needing())
		require.GreaterOrEqual(t, before, 2)
		staff := consoleStaff(t, a, "console-bell", billing.MerchantMetricsRead, billing.MerchantConfigRead, billing.MerchantConfigManage)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "open": before}, nil, "console-bell-reads-when-opened-and-on-navigation")
		resolved := 0
		for k, n := range counts {
			if strings.HasPrefix(k, "POST /v1/merchant/incidents/") && strings.HasSuffix(k, "/resolve") {
				resolved += n
			}
		}
		require.Equal(t, 1, resolved, "one incident was resolved")
		left := needing()
		require.Len(t, left, before-1)
		for _, f := range left {
			require.NotEqual(t, merchantdocs.UndeclaredAccountSubject+"accounts/nmi/1111111", f.Subject)
		}
	})

	t.Run("OR-J38-S49/console-import-polls-a-running-pull-and-one-failed-read-stops-it-until-the-page-is-back", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi")
		// The engine is not started: the pull stays running.
		imp := iw.started(t, "nmi")
		counts := consoleBrowser(t, iw.authorityWorld,
			map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, iw.authorityWorld)}, "import": imp.ID.String()},
			nil, "console-import-polls-stop-after-a-failed-read")
		require.NotZero(t, counts["GET /v1/merchant/psp-imports/"+imp.ID.String()])
		require.Empty(t, writes(counts), "reading the import writes nothing")
	})
}

// twoProductConsole is alpha selling Gold at $20 and Silver at $13 a month,
// Alice holding both and Bob Gold, beside beta selling one product: the
// product picker's fixture, each product's MRR and members in the page's
// order.
func twoProductConsole(t *testing.T) (*authorityWorld, map[string]any) {
	t.Helper()
	a, p := newPaymentWorld(t)
	monthly := func(amount int64) billing.CreatePriceParams {
		return billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalMonths: ptr(1)}}
	}
	gold, silver := mrrPlan(t, a.alpha, "Gold", monthly(20_000_000)), mrrPlan(t, a.alpha, "Silver", monthly(13_000_000))
	buyAs(t, a, p, a.aliceToken, gold, 20_000_000, "picker-alice-gold")
	buyAs(t, a, p, a.aliceToken, silver, 13_000_000, "picker-alice-silver")
	buyAs(t, a, p, a.bobToken, gold, 20_000_000, "picker-bob-gold")
	mrrPlan(t, a.beta, "Single", monthly(10_000_000))
	a.clock.Advance(time.Hour)
	perms := []billing.Permission{billing.MerchantMetricsRead, billing.MerchantConfigRead}
	return a, map[string]any{
		"tokens": map[string]string{
			"staff":  consoleStaff(t, a, "console-picker", perms...),
			"single": consoleStaffIn(t, a, a.betaGroup, "console-picker-single", perms...),
		},
		"products": []map[string]any{
			{"id": productOf(t, a, gold), "name": "Gold", "mrr": "40", "members": 2},
			{"id": productOf(t, a, silver), "name": "Silver", "mrr": "13", "members": 1},
		},
		"mrr": "53",
	}
}
