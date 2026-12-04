package money

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/nmiproxy"
	"github.com/open-rails/openrails/internal/railresolve"
)

// ResolveBasisTheoryNMICharge arms a saved vendor card on its accepted account.
// The caller owns the recurring agreement and durable submission fence.
func (b *MerchantCollectionAdapterBuilder) ResolveBasisTheoryNMICharge(ctx context.Context, method gen.BillingPaymentMethod, psp uuid.UUID) (*nmiproxy.Charger, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if mid.UUID() != method.MerchantID || custodians.ProtocolOf(method.Custodian) != custodians.ProtocolBasisTheory {
		return nil, payments.ErrInstrumentChanged
	}
	if err := payments.ValidateEngineInstrument(method.Rail, payments.FreezeInstrument(method, psp), nil); err != nil {
		return nil, err
	}
	svc := b.merchants()
	if svc == nil || b.Config == nil {
		return nil, errors.New("platform collection is unavailable")
	}
	if p := (controls.View{DB: b.DB}).Posture(ctx, mid.UUID()); p.ReadOnly() {
		return nil, fmt.Errorf("platform collection is unavailable: %s", p.Reason)
	}
	scope, ok, err := b.resolveScope(ctx, svc, mid, method.Rail, &psp)
	if err != nil {
		return nil, err
	}
	if !ok || !scope.Declared || scope.Archived {
		return nil, errors.New("platform collection account is unavailable")
	}
	custody, err := svc.BasisTheoryCustodianConfig(ctx, mid, method.CustodianID)
	if err != nil {
		return nil, err
	}
	transport := b.custodianTransport(custody.Custodian)
	if custody.Custodian != method.Custodian || transport != nil && custody.Environment != config.ClassTest {
		return nil, payments.ErrInstrumentChanged
	}
	bt, err := railresolve.BasisTheoryClient(ctx, controls.View{DB: b.DB}, mid, basistheory.Config{APIKey: custody.APIKey, BaseURL: custody.APIBaseURL, Transport: transport})
	if err != nil {
		return nil, err
	}
	token, err := bt.GetToken(ctx, *method.RailMethodRef)
	if err != nil {
		return nil, err
	}
	if token.ID != *method.RailMethodRef || token.Type != "card" || token.TenantID != custody.AccountID || custody.Container != "" && (len(token.Containers) != 1 || token.Containers[0] != custody.Container) {
		return nil, errors.New("platform card is outside the merchant's vault container")
	}
	posture, err := b.nmiProxyPosture(ctx, svc, mid, scope)
	if err != nil {
		return nil, err
	}
	return nmiproxy.New(b.Log, bt, nmiproxy.GatewayConfig{SecurityKey: posture.SecurityKey, DirectPostURL: posture.DirectPostURL, Posture: posture}).WithSource(nmiproxy.Source{TokenID: token.ID}), nil
}

// platformRenewalAccount selects an account for a new attempt, not a retry of
// an accepted operation: one the card's record lets charge it (payments.MayCharge)
// that can use the recurring reference, which the rail decides.
func platformRenewalAccount(ctx context.Context, q *gen.Queries, configuration *merchants.Service, method gen.BillingPaymentMethod, agreement gen.BillingMandate) (uuid.UUID, error) {
	mid := billing.MerchantID(method.MerchantID)
	accounts, err := configuration.ActivePSPScopesForRail(ctx, mid, method.Rail)
	if err != nil {
		return uuid.Nil, err
	}
	for _, account := range accounts {
		if !account.Declared || account.DuplicateAccount {
			continue
		}
		if err := payments.MayCharge(ctx, q, method, account.ID); errors.Is(err, payments.ErrPSPCannotCharge) {
			continue
		} else if err != nil {
			return uuid.Nil, err
		}
		switch account.Rail {
		case string(models.RailNMI):
			if agreement.Rail != account.Rail || nmiproxy.ValidateRecurringAccount(agreement.PspID, account.ID) != nil || account.Secret("security_key") == "" {
				continue
			}
			return account.ID, nil
		}
	}
	return uuid.Nil, fmt.Errorf("%w: no configured account can use the recurring reference from account %s", payments.ErrNoRoute, agreement.PspID)
}
