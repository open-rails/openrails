package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
)

func init() {
	reconcile.RegisterCredentialsRefusedMatcher(func(err error) bool {
		return errors.Is(err, stripeapi.ErrKeyRefused)
	})
}

// ArmPull builds the read-only Stripe fetcher and subscription prober for scope.
func (r *Rail) ArmPull(ctx context.Context, _ billing.MerchantID, _ merchants.PSPScope, opts reconcile.ArmOptions) reconcile.ArmedRail {
	secretKey, ok := opts.RequireSecret(ctx, "secret_key")
	if !ok {
		return reconcile.ArmedRail{}
	}
	clients := r.stripeClients()
	fetcher := NewFetcher(secretKey)
	fetcher.HTTPClient = clients.ReadOnlyClient(30 * time.Second)
	return reconcile.ArmedRail{
		Fetcher: fetcher,
		Prober: &SubscriptionProber{Prober: &subscriptions.HTTPStripeLivenessProber{
			SecretKey:  secretKey,
			HTTPClient: clients.ReadOnlyClient(30 * time.Second),
		}},
	}
}

// ReadCharge reads the current standing of a Stripe charge (ch_) or payment
// intent's latest charge (pi_).
func (r *Rail) ReadCharge(ctx context.Context, armed reconcile.MerchantPullClients, transactionID string, _ time.Time) (reconcile.ChargeStanding, error) {
	f, ok := reconcile.UnwrapFetcher(armed.Fetchers[reconcile.ProviderStripe]).(*Fetcher)
	if !ok {
		return reconcile.ChargeStanding{}, reconcile.ErrUnreadable
	}
	return readStripeCharge(ctx, f, transactionID)
}

func readStripeCharge(ctx context.Context, f *Fetcher, id string) (reconcile.ChargeStanding, error) {
	if strings.HasPrefix(id, "pi_") {
		body, found, err := f.StripeGet(ctx, "/v1/payment_intents/"+url.PathEscape(id))
		if err != nil || !found {
			return reconcile.ChargeStanding{}, err
		}
		var pi struct {
			LatestCharge json.RawMessage `json:"latest_charge"`
		}
		if err := json.Unmarshal(body, &pi); err != nil {
			return reconcile.ChargeStanding{}, fmt.Errorf("stripe payment intent %s: %w", id, err)
		}
		if id = rawStripeID(pi.LatestCharge); id == "" {
			return reconcile.ChargeStanding{}, nil
		}
	}
	body, found, err := f.StripeGet(ctx, "/v1/charges/"+url.PathEscape(id))
	if err != nil || !found {
		return reconcile.ChargeStanding{}, err
	}
	var ch struct {
		Status         string `json:"status"`
		Paid           bool   `json:"paid"`
		Refunded       bool   `json:"refunded"`
		AmountRefunded int64  `json:"amount_refunded"`
		Disputed       bool   `json:"disputed"`
	}
	if err := json.Unmarshal(body, &ch); err != nil {
		return reconcile.ChargeStanding{}, fmt.Errorf("stripe charge %s: %w", id, err)
	}
	return reconcile.ChargeStanding{
		Settled:  ch.Status == "succeeded" && ch.Paid,
		Reversed: ch.Refunded || ch.AmountRefunded > 0 || ch.Disputed,
	}, nil
}

// rawStripeID is an expandable field's id: a string, or an object's id.
func rawStripeID(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.ID
}

var (
	_ reconcile.FetcherProvider      = (*Rail)(nil)
	_ reconcile.ChargeReader         = (*Rail)(nil)
	_ reconcile.OperationReader      = (*Fetcher)(nil)
	_ reconcile.PaymentAliasResolver = (*Fetcher)(nil)
)
