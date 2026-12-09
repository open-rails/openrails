package intents

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// StripeEngineParams derives all provider inputs from the accepted operation.
// A caller cannot substitute the current card, price or customer during recovery.
func StripeEngineParams(in gen.BillingAction) (rails.EnginePaymentParams, error) {
	var params rails.EnginePaymentParams
	if in.Rail != "stripe" || in.PspID == nil {
		return params, errors.New("operation is not Stripe engine payment")
	}
	params.MerchantID = in.MerchantID
	params.PSPID = *in.PspID
	params.OperationID = in.ID
	switch in.IntentType {
	case subscriptions.TypeInitialMembership:
		p, err := subscriptions.DecodeInitialMembershipPayload(in)
		if err != nil {
			return params, err
		}
		if p.Terms.CollectionPolicy != models.CollectionPolicyEngine {
			return params, errors.New("native membership cannot use engine payment")
		}
		if in.ID != InitialMembershipOperationID(in.MerchantID, *in.PspID, p.Terms.CustomerID, in.IdempotencyKey) {
			return params, errors.New("initial membership operation id does not name its obligation")
		}
		minor, err := moneyutil.NativeToRailMinorExact(p.Terms.Currency, p.Terms.Amount)
		if err != nil {
			return params, err
		}
		params.CustomerID = p.Terms.CustomerID
		params.Instrument = toEngineInstrument(p.Instrument)
		params.AmountMinor = minor
		params.Currency = p.Terms.Currency
		params.Initial = true
		params.MerchantInitiated = p.Staff != nil
	case payments.TypeCardSale:
		p, err := payments.DecodeNMISalePayload(in)
		if err != nil {
			return params, err
		}
		customer, err := uuid.Parse(p.UserID)
		if err != nil {
			return params, err
		}
		minor, err := moneyutil.NativeToRailMinorExact(p.Currency, p.Amount)
		if err != nil {
			return params, err
		}
		params.CustomerID = customer
		params.Instrument = toEngineInstrument(p.Instrument)
		params.AmountMinor = minor
		params.Currency = p.Currency
		// An invoice with a recurring line stores the card for its renewals; a
		// one-time invoice stores a new card the customer keeps.
		params.OneTime, params.Initial = !p.Recurring, p.Recurring
		params.SavesNewCard = !p.Recurring && p.SavesCard()
	case subscriptions.TypeSubscriptionCollection:
		p, err := subscriptions.DecodeSubscriptionCollectionPayload(in)
		if err != nil {
			return params, err
		}
		params.CustomerInitiated = p.Initiator == charge.InitiatorCustomer
		params.CustomerID = p.Renewal.CustomerID
		params.Instrument = toEngineInstrument(p.Instrument)
		params.AmountMinor = p.AmountMinor
		params.Currency = p.Renewal.Currency
		if in.ID != subscriptions.SubscriptionCollectionOperationID(in.MerchantID, *in.PspID, p) {
			return params, errors.New("renewal operation id does not name its obligation")
		}
		renewal, err := subscriptions.NewStripeRenewal(p)
		if err != nil {
			return params, err
		}
		params.Renewal = &renewal
	case TypeInvoiceCollection:
		p, err := DecodeInvoiceCollectionPayload(in)
		if err != nil {
			return params, err
		}
		if in.ID != InvoiceCollectionOperationID(in.MerchantID, *in.PspID, p.InvoiceID, in.IdempotencyKey) {
			return params, errors.New("invoice collection operation id does not name its obligation")
		}
		inst := toEngineInstrument(p.Instrument)
		if !inst.Proxied() {
			if inst.RailCustomerRef == "" {
				inst.RailCustomerRef = p.ProviderCustomerRef
			} else if p.ProviderCustomerRef != "" && inst.RailCustomerRef != p.ProviderCustomerRef {
				return params, errors.New("Stripe invoice collection customer ref contradicts frozen instrument")
			}
		}
		params.CustomerInitiated = p.Initiator == charge.InitiatorCustomer
		params.Unscheduled = true
		params.CustomerID = p.CustomerID
		params.Instrument = inst
		params.AmountMinor = p.AmountMinor
		params.Currency = p.Currency
	default:
		return params, errors.New("operation has no Stripe engine receipt contract")
	}
	return params, nil
}

// ReadStripeEngineReceipt qualifies provider readback; a submitted candidate or
// browser completion redirect can never create a payment/entitlement by itself.
func ReadStripeEngineReceipt(ctx context.Context, in gen.BillingAction, railReg *rails.Registry, reference string) (CollectedReceipt, bool, error) {
	binding, err := collectionBinding(in)
	if err != nil {
		return CollectedReceipt{}, false, err
	}
	params, err := StripeEngineParams(in)
	if err != nil {
		return CollectedReceipt{}, false, err
	}
	target, err := intentPSPTarget(in)
	if err != nil {
		return CollectedReceipt{}, false, err
	}
	engine, ok := rails.As[rails.CardEngineAdapter](railReg, target.Rail)
	if !ok {
		return CollectedReceipt{}, false, errors.New("Stripe engine receipt adapter unavailable")
	}
	result, found, err := engine.ReadEnginePayment(ctx, target, params, reference)
	if err != nil || !found {
		return CollectedReceipt{}, found, err
	}
	if result.State != rails.EnginePaymentSucceeded || result.Receipt == nil {
		return CollectedReceipt{}, false, nil
	}
	receipt := CollectedReceipt{data: collectedReceipt{Version: 1, Family: "collected_payment", Binding: binding, StripeEngine: result.Receipt}}
	return receipt, true, receipt.Validate(in)
}

// StripeEnginePaymentIntentID returns the qualified original payment identity,
// which is also the initial recurring agreement anchor. It is not a charge ID.
func (r CollectedReceipt) StripeEnginePaymentIntentID() string {
	if r.data.StripeEngine != nil {
		return r.data.StripeEngine.PaymentIntentID
	}
	return ""
}

func (r CollectedReceipt) ReversalKind() string {
	if r.data.StripeEngine != nil {
		return r.data.StripeEngine.ReversalKind()
	}
	return ""
}

func toEngineInstrument(in payments.FrozenInstrument) rails.EngineInstrument {
	return rails.EngineInstrument{
		PSPID:                in.PSPID,
		Custodian:            in.Custodian,
		CustodianID:          in.CustodianID,
		RailCustomerRef:      in.RailCustomerRef,
		RailMethodRef:        in.RailMethodRef,
		NetworkTransactionID: in.NetworkTransactionID,
		Mandate:              in.Mandate,
	}
}
