package checkout

import (
	"context"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// prepareUnscheduledCollection gives every NMI transport the same immutable
// money and agreement posture. Custodian-specific authority stays in its adapter.
func prepareUnscheduledCollection(method gen.BillingPaymentMethod, req ChargeRequest, charger charge.Charger) (PreparedCharge, error) {
	currency := moneyutil.NormalizeCurrency(req.Currency)
	if err := moneyutil.RequireFiatCurrency(currency); err != nil {
		return nil, fmt.Errorf("collection: refusing to charge without an established currency: %w", err)
	}
	var posture charge.Context
	switch req.Initiator {
	case charge.InitiatorCustomer:
		posture = req.Instrument.Cites(charge.InitiatorCustomer, charge.AgreementCardOnFile)
	case charge.InitiatorMerchant:
		if m := req.Instrument.Mandate; m == nil || m.Kind != charge.AgreementUnscheduled {
			return nil, fmt.Errorf("collection requires the currency's active unscheduled mandate")
		}
		posture = req.Instrument.Cites(charge.InitiatorMerchant, charge.AgreementUnscheduled)
	default:
		return nil, fmt.Errorf("collection initiation is not established")
	}
	if req.AmountCents <= 0 {
		return nil, fmt.Errorf("amount_cents must be positive")
	}
	rail := normalizeRail(method.Rail)
	description := strings.TrimSpace(req.Description)
	if description == "" {
		description = "OpenRails invoice collection"
	}
	request := charge.Request{
		Instrument: charge.Instrument{
			PaymentMethodID: method.ID,
			Rail:            rail,
			CustomerRef:     strings.TrimSpace(models.DerefStr(method.RailCustomerRef)),
			MethodRef:       strings.TrimSpace(models.DerefStr(method.RailMethodRef)),
		},
		AmountMinor: req.AmountCents,
		Currency:    currency,
		Description: description,
		OrderRef:    strings.TrimSpace(req.IdempotencyKey),
		Context:     posture,
	}
	return PreparedCharge(func(ctx context.Context) (ChargeResult, error) {
		res, err := charger.Charge(ctx, request)
		if err != nil {
			return ChargeResult{}, err
		}
		return ChargeResult{
			Rail:           rail,
			TransactionID:  res.TransactionID,
			Declined:       res.Declined,
			FailureCode:    res.FailureCode,
			FailureMessage: res.FailureMessage,
		}, nil
	}), nil
}
