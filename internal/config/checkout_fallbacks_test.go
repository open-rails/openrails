package config

import (
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func TestParseMerchantDocumentCheckoutFallbacks(t *testing.T) {
	raw := []byte(`
slug: shop
display_name: Shop
checkout:
  fallbacks:
    ccbill:
      for: [stripe, mobius]
      after_failures: 2
`)
	doc, ignored, err := ParseMerchantDocument(raw)
	require.NoError(t, err)
	require.Empty(t, ignored)
	require.NotNil(t, doc.Checkout)
	require.Equal(t, map[string]billing.CheckoutFallback{
		"ccbill": {For: []string{"stripe", "mobius"}, AfterFailures: 2},
	}, doc.Checkout.Fallbacks)
}
