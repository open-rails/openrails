package checkout

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
)

var _ payments.AccountUpdaters = (*MerchantCollectionAdapterBuilder)(nil)

// AccountUpdater arms the real-time Account Updater for a card held by a
// custodian that implements custodians.AccountUpdaterProvider, when its vault
// arms it and the card network is covered. Every other holder updates its cards
// in place.
func (b *MerchantCollectionAdapterBuilder) AccountUpdater(ctx context.Context, m gen.BillingPaymentMethod) (payments.AccountUpdater, bool, error) {
	if !payments.AsksForUpdates(m) {
		return nil, false, nil
	}
	provider, ok := custodians.As[custodians.AccountUpdaterProvider](b.custodiansRegistry(), m.Custodian)
	if !ok {
		return nil, false, nil
	}
	ref := models.DerefStr(m.RailMethodRef)
	svc := b.merchants()
	if b == nil || svc == nil {
		return nil, false, errors.New("account updater: card vaults are not armed")
	}
	custody, creds, armed, err := b.custodianCredentials(ctx, svc, m)
	if err != nil {
		return nil, false, err
	}
	if !armed || !custody.AccountUpdater {
		return nil, false, nil
	}
	updater, err := provider.NewAccountUpdater(ctx, creds, ref)
	if err != nil {
		if errors.Is(err, custodians.ErrTestWireLiveRefused) {
			return nil, false, errors.New("account updater: card custody identity changed")
		}
		return nil, false, err
	}
	return custodianAccountUpdater{updater: updater}, true, nil
}

var _ payments.NetworkTokens = (*MerchantCollectionAdapterBuilder)(nil)

// NetworkToken provisions the network token of a card held by a custodian that
// implements custodians.NetworkTokenProvider, when its vault provisions them:
// from the stored token, no customer present.
func (b *MerchantCollectionAdapterBuilder) NetworkToken(ctx context.Context, m gen.BillingPaymentMethod, key string) (payments.Card, bool, error) {
	if b == nil || b.merchants() == nil || models.DerefStr(m.RailMethodRef) == "" {
		return payments.Card{}, false, nil
	}
	provider, ok := custodians.As[custodians.NetworkTokenProvider](b.custodiansRegistry(), m.Custodian)
	if !ok {
		return payments.Card{}, false, nil
	}
	svc := b.merchants()
	custody, creds, armed, err := b.custodianCredentials(ctx, svc, m)
	if err != nil {
		return payments.Card{}, false, err
	}
	if !armed || !custody.NetworkTokens {
		return payments.Card{}, false, nil
	}
	nt, err := provider.ProvisionNetworkToken(ctx, creds, models.DerefStr(m.RailMethodRef), key)
	if err != nil {
		if errors.Is(err, custodians.ErrTestWireLiveRefused) {
			return payments.Card{}, false, errors.New("network token: card custody identity changed")
		}
		return payments.Card{}, true, err
	}
	return payments.Card{NetworkTokenID: nt.ID, NetworkTokenStatus: nt.Status, NetworkTokenPAR: nt.PAR}, true, nil
}

func (b *MerchantCollectionAdapterBuilder) custodianCredentials(ctx context.Context, svc *merchants.Service, m gen.BillingPaymentMethod) (*config.ResolvedCustodian, custodians.Credentials, bool, error) {
	mid := billing.MerchantID(m.MerchantID)
	custody, err := svc.CustodianConfig(ctx, mid, m.CardVaultID)
	if errors.Is(err, merchants.ErrCustodianNotDeclared) || errors.Is(err, merchants.ErrPlatformVaultUnavailable) {
		return nil, custodians.Credentials{}, false, nil
	}
	if err != nil {
		return nil, custodians.Credentials{}, false, err
	}
	if custody.Custodian != m.Custodian {
		return nil, custodians.Credentials{}, false, errors.New("card custody identity changed")
	}
	transport, err := resolveCustodianTransport(b.CustodianTransports, custody)
	if err != nil {
		return nil, custodians.Credentials{}, false, errors.New("card custody identity changed")
	}
	readOnly := (controls.View{DB: b.DB}).Posture(ctx, m.MerchantID).ReadOnly()
	creds := custodians.Credentials{
		Kind:                    custody.Custodian,
		Environment:             custody.Environment,
		AccountID:               custody.AccountID,
		Secrets:                 map[string]string{custodians.SecretAPIKey: custody.APIKey},
		DeploymentURL:           custody.APIBaseURL,
		Container:               custody.Container,
		CollectionApplicationID: custody.CollectionApplicationID,
		Transport:               transport,
		ReadOnly:                readOnly,
	}
	return custody, creds, true, nil
}

type custodianAccountUpdater struct {
	updater custodians.CardAccountUpdater
}

func (u custodianAccountUpdater) Update(ctx context.Context, key string) (payments.AccountUpdate, error) {
	res, err := u.updater.Update(ctx, key)
	if err != nil {
		switch {
		case errors.Is(err, custodians.ErrAccountUpdaterUnauthorized):
			return payments.AccountUpdate{}, fmt.Errorf("%w: %w", payments.ErrAccountUpdaterUnauthorized, err)
		case errors.Is(err, custodians.ErrAccountUpdateRefused):
			return payments.AccountUpdate{}, fmt.Errorf("%w: %w", payments.ErrAccountUpdateRefused, err)
		default:
			return payments.AccountUpdate{}, err
		}
	}
	out := payments.AccountUpdate{
		ResultCode: res.ResultCode,
		NoUpdate:   res.NoUpdate,
	}
	if res.MethodRef != "" {
		out.Card = payments.Card{
			Card:          res.Card,
			Fingerprint:   res.Fingerprint,
			RailMethodRef: res.MethodRef,
		}
	}
	switch res.Advice {
	case custodians.AdviceClosed:
		out.Advice = payments.AdviceClosed
	case custodians.AdviceContactCardholder:
		out.Advice = payments.AdviceContactCardholder
	}
	return out, nil
}
