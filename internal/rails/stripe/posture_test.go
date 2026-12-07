package stripe

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/stripemock"
)

// stripeLoad is one process loading a merchant's Stripe PSPs over the Stripe
// fixture, gated as against Stripe.
type stripeLoad struct {
	stripe   *stripemock.Mock
	factory  *stripeapi.Factory
	merchant billing.MerchantID
	name     string // the fixture's account is acct_<name> for this key
	key      string
}

func newStripeLoad() *stripeLoad {
	stripe := stripemock.NewUnstarted(stripemock.Options{})
	name := strings.ReplaceAll(uuid.NewString(), "-", "")
	return &stripeLoad{stripe: stripe, factory: stripeapi.NewWiredFactory(stripe, controls.Fixed(controls.Full)), merchant: billing.MerchantID(uuid.New()), name: name, key: "sk_test_acct_" + name}
}

func (l *stripeLoad) psp(key, account string, archived bool) rails.PSPPostureConfig {
	return rails.PSPPostureConfig{
		Key:         key,
		ID:          merchants.PspID("stripe", "test", account),
		Rail:        models.RailStripe,
		Environment: "test",
		AccountID:   account,
		Archived:    archived,
		Secrets:     map[string]string{"secret_key": l.key},
	}
}

// refund is a refund the merchant's key writes; nil when Stripe got it.
func (l *stripeLoad) refund(t *testing.T) error {
	t.Helper()
	req, err := http.NewRequestWithContext(merchant.WithID(context.Background(), l.merchant), http.MethodPost, stripeapi.APIBase+"/v1/refunds", strings.NewReader("payment_intent=pi_posture&amount=100"))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+l.key)
	response, err := l.factory.Client(0).Do(req)
	if response != nil {
		_ = response.Body.Close()
	}
	return err
}

// Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads and
// writes immediately and can be re-enabled with automatic catch-up.
func TestAnArchivedStripePSPMakesNoOutboundCallsUntilUnarchived(t *testing.T) {
	l := newStripeLoad()
	archived := map[string]rails.PSPPostureConfig{"retired": l.psp("retired", "acct_"+l.name, true)}
	RegisterPosture(l.factory, l.merchant, nil, archived)
	require.ErrorIs(t, l.refund(t), providerposture.ErrDisarmed)
	require.Empty(t, l.stripe.Submitted("/v1/refunds"))

	// Unarchiving re-registers posture so writes resume cleanly.
	RegisterPosture(l.factory, l.merchant, archived, map[string]rails.PSPPostureConfig{"retired": l.psp("retired", "acct_"+l.name, false)})
	require.NoError(t, l.refund(t))
	require.Len(t, l.stripe.Submitted("/v1/refunds"), 1)
}

// Correcting a typo'd account_id replaces the PSP's registration: its key
// writes again without a restart.
func TestACorrectedStripeAccountArmsWithoutARestart(t *testing.T) {
	l := newStripeLoad()
	typo := map[string]rails.PSPPostureConfig{"stripe": l.psp("stripe", "acct_typo"+l.name, false)}
	RegisterPosture(l.factory, l.merchant, nil, typo)
	err := l.refund(t)
	require.ErrorIs(t, err, providerposture.ErrDisarmed)
	require.ErrorContains(t, err, "mismatched")
	RegisterPosture(l.factory, l.merchant, typo, map[string]rails.PSPPostureConfig{"stripe": l.psp("stripe", "acct_"+l.name, false)})
	require.NoError(t, l.refund(t))
	require.Len(t, l.stripe.Submitted("/v1/refunds"), 1)
}

// A duplicate document declaring the original's key with a wrong account
// disarms only itself; once the original is gone, nothing proves the key.
func TestAWrongDuplicateDoesNotDisarmTheOriginal(t *testing.T) {
	l := newStripeLoad()
	both := map[string]rails.PSPPostureConfig{
		"stripe": l.psp("stripe", "acct_"+l.name, false),
		"copy":   l.psp("copy", "acct_wrong"+l.name, false),
	}
	RegisterPosture(l.factory, l.merchant, nil, both)
	require.NoError(t, l.refund(t))
	RegisterPosture(l.factory, l.merchant, both, map[string]rails.PSPPostureConfig{"copy": l.psp("copy", "acct_wrong"+l.name, false)})
	require.ErrorIs(t, l.refund(t), providerposture.ErrDisarmed)
	require.Len(t, l.stripe.Submitted("/v1/refunds"), 1)
}
