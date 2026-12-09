package merchantbootstrap

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
	"github.com/open-rails/openrails/internal/stripemock"
)

// A one-off tool's load of a merchant registers its Stripe PSPs' posture as
// a server's does, so the tool's write is sent on its PSP's check rather than
// refused for want of one.
func TestAOneOffToolsStripeWriteIsSentOnItsPSPsCheck(t *testing.T) {
	stripe := stripemock.NewUnstarted(stripemock.Options{})
	factory := stripeapi.NewWiredFactory(stripe, controls.Fixed(controls.Full))
	svc := (&merchants.Service{}).WithRails(rails.NewRegistry(striperail.New(striperail.Deps{StripeClients: factory})))
	id := billing.MerchantID(uuid.New())
	name := strings.ReplaceAll(uuid.NewString(), "-", "")
	key := "sk_test_acct_" + name
	loaded := merchantdocs.Set{PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{"stripe": {Value: merchantdocs.PSP{
		Rail: "stripe", Environment: "test", AccountID: "acct_" + name, Secrets: map[string]string{"secret_key": key}}}}}
	_, err := oneOffSync(svc)(context.Background(), id, merchantdocs.Set{}, loaded)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(merchant.WithID(context.Background(), id), http.MethodPost, stripeapi.APIBase+"/v1/refunds", strings.NewReader("payment_intent=pi_tool&amount=100"))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+key)
	response, err := factory.Client(0).Do(req)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Len(t, stripe.Submitted("/v1/refunds"), 1)
}

func TestPSPDeclarationRetiringWebhookSecretsValidation(t *testing.T) {
	const retiring = "previous-webhook-secret-at-least-32-characters"
	validExpiry := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name     string
		rail     billing.Rail
		retiring []billing.RetiringSecret
		wantOK   bool
	}{
		{"missing expiry refused", billing.RailNMI, []billing.RetiringSecret{{Value: retiring}}, false},
		{"short ccbill token refused", billing.RailCCBill, []billing.RetiringSecret{{Value: "too-short", ExpiresAt: validExpiry}}, false},
		{"valid nmi retiring accepted", billing.RailNMI, []billing.RetiringSecret{{Value: retiring, ExpiresAt: validExpiry}}, true},
		{"valid ccbill retiring accepted", billing.RailCCBill, []billing.RetiringSecret{{Value: retiring, ExpiresAt: validExpiry}}, true},
		{"empty retiring accepted", billing.RailNMI, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accountID := "overlap"
			secrets := map[string]string{}
			var settings map[string]any
			if tc.rail == billing.RailCCBill {
				accountID = "999999"
				settings = map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"}
				secrets["salt.0000"] = "test-salt"
			}
			doc := billing.MerchantDocument{DisplayName: "Overlap", PSPs: billing.PSPs{"overlap": {
				Rail: tc.rail, AccountID: accountID, Settings: settings, Secrets: secrets, RetiringWebhookSecrets: tc.retiring,
			}}}
			served, refused := ScopeDeclaration(nil, doc)
			if tc.wantOK {
				require.Empty(t, refused)
				require.Contains(t, served.PSPs, "overlap")
			} else {
				require.NotEmpty(t, refused)
				require.NotContains(t, served.PSPs, "overlap")
			}
		})
	}
}
