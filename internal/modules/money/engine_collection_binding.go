package money

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/payments/rails/nmidirect"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// engineCustodianID is the vault an engine collection is addressed to: a
// neutral vault, whose proxy carries the charge; none for a PSP's own.
func engineCustodianID(method gen.BillingPaymentMethod) uuid.UUID {
	if method.PspID != nil {
		return uuid.Nil
	}
	return method.CustodianID
}
func engineHyperSwitchPointer(custodian string, binding charge.HyperSwitchBinding) *charge.HyperSwitchBinding {
	if custodian == models.CustodianHyperSwitch {
		return &binding
	}
	return nil
}

// engineCollectionBinding checks psp, the account the charge goes through,
// against the card and freezes a custodian card's binding.
func engineCollectionBinding(ctx context.Context, q *gen.Queries, custody *merchants.Service, method gen.BillingPaymentMethod, psp uuid.UUID, deployment string) (charge.HyperSwitchBinding, error) {
	var binding charge.HyperSwitchBinding
	if err := charge.MayCharge(ctx, q, method, psp); err != nil {
		return binding, err
	}
	account, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: method.MerchantID, ID: psp})
	if err != nil {
		return binding, err
	}
	if account.Rail != method.Rail {
		return binding, errors.New("engine account is mismatched")
	}
	switch custodians.ProtocolOf(method.Custodian) {
	case custodians.ProtocolHyperSwitch:
		return charge.FreezeHyperSwitchBinding(ctx, q, custody, method, psp, deployment)
	case custodians.ProtocolBasisTheory:
		return binding, charge.ValidateEngineInstrument(method.Rail, charge.FreezeInstrument(method, psp), nil)
	case custodians.ProtocolPSP:
		return binding, nil
	}
	return binding, errors.New("engine card custody is unsupported")
}

type recurringNMICharger interface {
	ChargeInitialRecurring(context.Context, charge.Request) (charge.Result, *nmi.CustomerVaultError, error)
	ChargeRecurringMIT(context.Context, charge.Request) (charge.Result, *nmi.CustomerVaultError, error)
}

func prepareEngineNMICharge(ctx context.Context, resolver *MerchantCollectionAdapterBuilder, method gen.BillingPaymentMethod, psp uuid.UUID, binding charge.HyperSwitchBinding) (recurringNMICharger, error) {
	if resolver == nil {
		return nil, errors.New("engine NMI collection is unavailable")
	}
	if err := charge.MayCharge(ctx, resolver.DB.Gen(ctx), method, psp); err != nil {
		return nil, err
	}
	switch custodians.ProtocolOf(method.Custodian) {
	case custodians.ProtocolBasisTheory:
		return resolver.ResolveBasisTheoryNMICharge(ctx, method, psp)
	case custodians.ProtocolHyperSwitch:
		return PrepareHyperSwitchCharge(ctx, resolver, method, psp, binding)
	}
	if method.Custodian != models.CustodianNMI {
		return nil, errors.New("engine NMI custody unsupported")
	}
	client, armed, err := resolver.ResolveNMIClient(ctx, method.MerchantID, &psp)
	if err != nil {
		return nil, err
	}
	if !armed || client == nil {
		return nil, errors.New("engine NMI account unavailable")
	}
	if err := client.PrepareRecurringSale(ctx, models.DerefStr(method.RailCustomerRef), models.DerefStr(method.RailMethodRef)); err != nil {
		return nil, err
	}
	return nmidirect.New(client), nil
}

func (b *MerchantCollectionAdapterBuilder) ResolveStripeEngineService(ctx context.Context, mid uuid.UUID, psp *uuid.UUID) (*subscriptions.StripeService, bool, error) {
	if b == nil || b.DB == nil || b.merchants() == nil || psp == nil {
		return nil, false, nil
	}
	scoped, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	if scoped.UUID() != mid {
		return nil, false, errors.New("engine account merchant mismatch")
	}
	scope, ok, err := b.resolveScope(ctx, b.merchants(), scoped, "stripe", psp)
	if err != nil || !ok {
		return nil, ok, err
	}
	service, err := b.stripeService(ctx, b.merchants(), scoped, scope)
	return service, err == nil, err
}
