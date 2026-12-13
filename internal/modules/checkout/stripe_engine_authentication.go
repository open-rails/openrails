package checkout

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// stripeAuthentication is the issuer challenge a Stripe engine payment or
// zero-amount card setup waits on: its PaymentIntent or SetupIntent and the
// ephemeral client secret Stripe.js completes it with.
type stripeAuthentication struct {
	PaymentIntentID string
	SetupIntentID   string
	ClientSecret    string
}

func (s *Collector) ownedStripeEngineOperation(ctx context.Context, id uuid.UUID, principal billingauth.Payer) (gen.BillingAction, error) {
	var empty gen.BillingAction
	mid, err := merchant.Require(ctx)
	if err != nil {
		return empty, err
	}
	if billingauth.ValidatePayer(&principal) != nil || principal.CredentialClass != billingauth.CredentialClassUserSession || principal.Invoker != "" || principal.MerchantID != mid {
		return empty, apperr.New(403, billing.CodeCustomerSessionRequired, "payment authentication requires an interactive customer session")
	}
	if s == nil || s.deps == nil || s.deps.db == nil {
		return empty, errors.New("payment authentication unavailable")
	}
	in, err := intents.NewStore(s.deps.db).Get(ctx, id)
	if err != nil {
		return empty, apperr.New(404, billing.CodeResourceNotFound, "payment not found").WithParam("payment")
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil || in.MerchantID != mid.UUID() || params.CustomerID.String() != principal.SubjectID {
		return empty, apperr.New(404, billing.CodeResourceNotFound, "payment not found").WithParam("payment")
	}
	return in, nil
}

// stripeAuthentication reads an unresolved payment's client secret, for its
// interactive customer only; zero when it waits on nothing. Credential scopes and
// the immutable operation, not request fields, select the account and card.
// The secret is read from Stripe on every answer and never stored.
func (s *Collector) stripeAuthentication(ctx context.Context, id uuid.UUID, principal billingauth.Payer, railReg *rails.Registry) (stripeAuthentication, error) {
	in, err := s.ownedStripeEngineOperation(ctx, id, principal)
	if err != nil {
		return stripeAuthentication{}, err
	}
	if in.Status == intents.StatusSucceeded || in.Status == intents.StatusFailedTerminal {
		return stripeAuthentication{}, nil
	}
	if railReg == nil && s != nil && s.deps != nil {
		railReg = s.deps.railsRegistry
	}
	engine, ok := rails.As[rails.CardEngineAdapter](railReg, models.RailStripe)
	if !ok {
		return stripeAuthentication{}, errors.New("Stripe payment resolver unavailable")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return stripeAuthentication{}, errors.New("Stripe payment account unavailable")
	}
	target := rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.RailStripe,
	}
	if p, perr := payments.DecodeNMISalePayload(in); perr == nil && p.ZeroVerify() {
		setupAdapter, ok := rails.As[rails.CardSetupAdapter](railReg, models.RailStripe)
		if !ok {
			return stripeAuthentication{}, errors.New("Stripe setup resolver unavailable")
		}
		setupParams, _, err := intents.StripeSetupParams(in)
		if err != nil {
			return stripeAuthentication{}, err
		}
		reference := intents.EvidenceString(in, stripeSetupIntentKey)
		if reference == "" {
			return stripeAuthentication{}, apperr.Conflictf("payment identity is still being recovered")
		}
		setup, found, err := setupAdapter.ReadCardSetup(ctx, target, setupParams, reference)
		if err != nil || !found || setup.Status != "requires_action" || setup.ClientSecret == "" {
			return stripeAuthentication{}, apperr.Conflictf("payment does not require customer authentication")
		}
		return stripeAuthentication{SetupIntentID: setup.ID, ClientSecret: setup.ClientSecret}, nil
	}
	params, err := intents.StripeEngineParams(in)
	if err != nil {
		return stripeAuthentication{}, err
	}
	reference := intents.EvidenceString(in, "stripe_payment_intent_id")
	if reference == "" {
		if candidate, found, err := intents.LoadCollectionCandidate(in); err != nil {
			return stripeAuthentication{}, err
		} else if found {
			reference = candidate.TransactionID
		}
	}
	if reference == "" {
		return stripeAuthentication{}, apperr.Conflictf("payment identity is still being recovered")
	}
	secret, err := engine.ReadEngineAuthenticationSecret(ctx, target, params, reference, params.CustomerID)
	if err != nil {
		return stripeAuthentication{}, apperr.Conflictf("payment does not require customer authentication")
	}
	return stripeAuthentication{PaymentIntentID: reference, ClientSecret: secret}, nil
}

// authenticateAction is the next action of a Stripe engine payment awaiting
// its customer's authentication; nil when none is outstanding.
func (s *Collector) authenticateAction(ctx context.Context, in gen.BillingAction, principal billingauth.Payer, railReg *rails.Registry) (*billing.NextAction, error) {
	auth, err := s.stripeAuthentication(ctx, in.ID, principal, railReg)
	if err != nil || auth.ClientSecret == "" {
		return nil, err
	}
	psp := billing.PSPID(uuidOrNil(in.PspID))
	payload := map[string]string{"client_secret": auth.ClientSecret}
	if auth.SetupIntentID != "" {
		payload["setup_intent_id"] = auth.SetupIntentID
	} else {
		payload["payment_intent_id"] = auth.PaymentIntentID
	}
	return &billing.NextAction{Type: "authenticate", PSPID: &psp, Transactions: []string{}, Payload: payload}, nil
}

// confirmStripeAuthentication ignores browser outcome assertions and drives
// the verifier against the original provider payment identity.
func (s *Collector) confirmStripeAuthentication(ctx context.Context, id uuid.UUID, principal billingauth.Payer) (gen.BillingAction, error) {
	in, err := s.ownedStripeEngineOperation(ctx, id, principal)
	if err != nil {
		return gen.BillingAction{}, err
	}
	if s.deps.intents == nil {
		return gen.BillingAction{}, errors.New("payment verifier unavailable")
	}
	return s.deps.intents.VerifyByID(ctx, in.ID)
}
