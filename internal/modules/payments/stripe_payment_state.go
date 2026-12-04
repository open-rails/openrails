package payments

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/open-rails/openrails/internal/db/models"
)

// ErrStripeObjectNotFound reports provider truth that no longer has the object.
var ErrStripeObjectNotFound = errors.New("stripe object not found")

// StripePaymentStateReader reads current payment-method and customer-default
// state from Stripe through a read-only transport.
type StripePaymentStateReader interface {
	PaymentMethod(ctx context.Context, paymentMethodID string) (*StripePaymentMethodState, error)
	CustomerPaymentState(ctx context.Context, customerID string) (*StripeCustomerPaymentState, error)
}

// StripePaymentMethodState is fetched Stripe truth for one stored card.
type StripePaymentMethodState struct {
	ID          string
	CustomerID  string
	Card        *models.Card
	Fingerprint string
	// CardCountry is the issuing country; BillingCountry the billing
	// address's (ISO 3166-1 alpha-2, "" unknown).
	CardCountry, BillingCountry string
}

// StripeSubscriptionPaymentState is the effective card selection for one
// Stripe subscription after applying Stripe's subscription-over-customer
// default precedence.
type StripeSubscriptionPaymentState struct {
	SubscriptionID string
	PaymentMethod  *StripePaymentMethodState
}

// StripeCustomerPaymentState contains effective defaults for one customer.
type StripeCustomerPaymentState struct {
	CustomerID    string
	Subscriptions []StripeSubscriptionPaymentState
}

// ParseStripePaymentMethodState reads a Stripe PaymentMethod body.
func ParseStripePaymentMethodState(body []byte) (*StripePaymentMethodState, error) {
	var paymentMethod struct {
		ID             string            `json:"id"`
		Customer       json.RawMessage   `json:"customer"`
		Card           StripeCardDetails `json:"card"`
		BillingDetails struct {
			Address struct {
				Country string `json:"country"`
			} `json:"address"`
		} `json:"billing_details"`
	}
	if err := json.Unmarshal(body, &paymentMethod); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(paymentMethod.ID)
	if id == "" {
		return nil, errors.New("stripe payment method response missing id")
	}
	return &StripePaymentMethodState{
		ID:             id,
		CustomerID:     stripeObjectID(paymentMethod.Customer),
		Card:           NormalizeStripeCard(paymentMethod.Card),
		Fingerprint:    strings.TrimSpace(paymentMethod.Card.Fingerprint),
		CardCountry:    strings.ToUpper(strings.TrimSpace(paymentMethod.Card.Country)),
		BillingCountry: strings.ToUpper(strings.TrimSpace(paymentMethod.BillingDetails.Address.Country)),
	}, nil
}

func stripeObjectID(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var id string
	if err := json.Unmarshal(raw, &id); err == nil {
		return strings.TrimSpace(id)
	}
	var object struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return ""
	}
	return strings.TrimSpace(object.ID)
}
