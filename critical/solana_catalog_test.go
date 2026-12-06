//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

func TestSolanaCatalog(t *testing.T) {
	t.Run("OR-J37-S71/a-price-created-with-its-product-publishes-its-plan-outside-the-catalog-lock", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		defer gate.unblock()
		s.wire.mu.Lock()
		s.wire.gate = gate
		s.wire.mu.Unlock()
		type created struct {
			price *billing.Price
			err   error
		}
		done := make(chan created, 1)
		go func() {
			price, err := invoke[*billing.Price](context.Background(), s.alpha, "CreatePrice", billing.CreatePriceParams{ProductData: &billing.CreatePriceProduct{Key: "chain-inline", DisplayName: "Chain inline"},
				Key: "chain-inline-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), SellVia: []catalog.SellVia{catalog.SellViaSolana}, BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
			done <- created{price, err}
		}()
		select {
		case <-gate.arrived:
		case <-time.After(20 * time.Second):
			t.Fatal("the plan's publication never reached the chain")
		}
		<-s.wire.signed
		// While the publication waits on the chain, another catalog edit commits:
		// neither a transaction nor the catalog lock is held across it.
		edited := make(chan error, 1)
		go func() {
			_, err := invoke[*billing.Product](context.Background(), s.alpha, "CreateProduct", billing.CreateProductParams{Key: "chain-other", DisplayName: "Chain other"})
			edited <- err
		}()
		select {
		case err := <-edited:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("a catalog edit waited for a Solana plan's publication")
		}
		gate.unblock()
		var result created
		select {
		case result = <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("the price was never created")
		}
		require.NoError(t, result.err)
		require.NotNil(t, result.price.SolanaPlan, "the published plan is bound to the price")
		product, err := invoke[*billing.Product](t.Context(), s.alpha, "GetProduct", result.price.ProductID)
		require.NoError(t, err)
		require.Equal(t, "chain-inline", product.Key)
		again, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{ProductData: &billing.CreatePriceProduct{Key: "chain-inline", DisplayName: "Chain inline"},
			Key: "chain-inline-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), SellVia: []catalog.SellVia{catalog.SellViaSolana}, BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		require.Equal(t, result.price.ID, again.ID)
		require.Equal(t, *result.price.SolanaPlan, *again.SolanaPlan, "a retry binds the same plan")
	})

	t.Run("OR-J37-S88/a-refused-catalog-application-publishes-no-solana-plan", func(t *testing.T) {
		s := newSolanaWorld(t, true, solanaFixtureOptions{hourly: 1})
		grants := destructiveAccesses(t, s.authorityWorld, 1, "spent-budget")
		{
			_, err := s.alphaRemote.Entitlements().Revoke(t.Context(), grants[0].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
			require.NoError(t, err)
		}
		document, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
products:
  chain-held:
    display_name: Chain held
    prices:
      weekly:
        kind: fixed
        fixed:
          amount: 10 USD
          billing_interval: 7 days
          sell_via: [solana]
      monthly:
        kind: fixed
        fixed:
          amount: 30 USD
          billing_interval: 30 days
          sell_via: [solana]
`))
		require.NoError(t, err)
		s.wire.mu.Lock()
		before := s.wire.sent
		s.wire.mu.Unlock()
		_, err = declare(t, s.alpha, document)
		require.Equal(t, http.StatusTooManyRequests, requireCode(t, err, billing.CodeRateLimitExceeded).Status, "the hour's budget is spent")
		s.wire.mu.Lock()
		after := s.wire.sent
		s.wire.mu.Unlock()
		require.Equal(t, before, after, "a refused application sends nothing on chain")
		require.Empty(t, collect(t, s.alpha.Catalog().ListProducts(t.Context(), billing.ProductListParams{Keys: []string{"chain-held"}})))
	})

	t.Run("OR-J37-S89/a-plan-no-cranker-can-publish-spends-no-budget", func(t *testing.T) {
		s := newSolanaWorld(t, false, solanaFixtureOptions{hourly: 1})
		grants := destructiveAccesses(t, s.authorityWorld, 1, "spent-budget")
		{
			_, err := s.alphaRemote.Entitlements().Revoke(t.Context(), grants[0].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
			require.NoError(t, err)
		}
		document, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
products:
  chain-uncranked:
    display_name: Chain uncranked
    prices:
      weekly:
        kind: fixed
        fixed:
          amount: 10 USD
          billing_interval: 7 days
          sell_via: [solana]
`))
		require.NoError(t, err)
		receipt, err := declare(t, s.alpha, document)
		requireCode(t, err, billing.CodeCatalogApplyFailed)
		require.Len(t, receipt.Failed, 1, "a plan that cannot be published is no destructive change: the price alone fails")
		require.Equal(t, "weekly", receipt.Failed[0].Key)
		require.Contains(t, receipt.Failed[0].Message, "solana.crankers")
		require.Len(t, collect(t, s.alpha.Catalog().ListProducts(t.Context(), billing.ProductListParams{Keys: []string{"chain-uncranked"}})), 1)
	})
}
