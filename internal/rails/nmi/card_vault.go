package nmi

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/rails"
)

var _ rails.CardVaultAdapter = (*Rail)(nil)

func (r *Rail) nmiClientForTarget(ctx context.Context, target rails.PSPTarget) (*nmiint.NMIClient, error) {
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return nil, err
	}
	return r.armer().NMIClient(ctx, target.MerchantID, scope)
}

func nmiVaultDataFromBilling(b rails.CardVaultBilling, live bool) nmiint.CreateCustomerVaultData {
	// NMI sandbox accounts refuse any customer email that is not the account
	// owner's own address (403 E_ACCESS_DENIED), which fails vault creation
	// outright. The email is not needed to vault a card, so a non-live PSP
	// omits it rather than block every sandbox purchase.
	email := b.Email
	if !live {
		email = ""
	}
	return nmiint.CreateCustomerVaultData{
		PaymentToken: b.PaymentToken,
		FirstName:    b.FirstName,
		LastName:     b.LastName,
		Address1:     b.Address1,
		Address2:     b.Address2,
		City:         b.City,
		State:        b.State,
		Zip:          b.Zip,
		Country:      b.Country,
		Phone:        b.Phone,
		Email:        email,
		Company:      b.Company,
	}
}

// VaultedCard converts NMI's reported masked card data into a models.Card.
func VaultedCard(reported nmiint.V5BillingCardData) models.Card {
	brand := strings.TrimSpace(reported.CardType)
	if brand == "" {
		brand = nmiint.CardBrandFromMaskedPAN(reported.CardNumber)
	}
	return models.ParseCard(brand, reported.CardNumber, reported.CardExp)
}

func (r *Rail) CreateVaultedCard(ctx context.Context, target rails.PSPTarget, b rails.CardVaultBilling) (rails.VaultedCardResult, error) {
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return rails.VaultedCardResult{}, err
	}
	client, err := r.armer().NMIClient(ctx, target.MerchantID, scope)
	if err != nil {
		return rails.VaultedCardResult{}, err
	}
	resp, err := client.CreateCustomerVault(ctx, nmiVaultDataFromBilling(b, config.LiveEnvironment(scope.Rail, scope.Environment)))
	if err != nil {
		var v5 *nmiint.V5Error
		if errors.As(err, &v5) {
			refusal := &rails.CardRefusal{
				Rail:        "nmi",
				StatusCode:  v5.Status,
				Code:        v5.Code,
				Message:     "the payment provider refused the card",
				HardDecline: v5.CardRefused(),
			}
			if v5.CardRefused() {
				return rails.VaultedCardResult{}, errors.Join(err, refusal)
			}
		}
		return rails.VaultedCardResult{}, err
	}
	return rails.VaultedCardResult{
		CustomerRef: resp.CustomerVaultID,
		MethodRef:   resp.BillingID,
		Card:        VaultedCard(resp.Card),
		CardBIN:     nmiint.BINOf(resp.Card.CardNumber),
	}, nil
}

func (r *Rail) CreateVaultedCardFromCard(ctx context.Context, target rails.PSPTarget, vaultID, billingID string, b rails.CardVaultBilling, card *cardguard.Card) (rails.VaultedCardResult, error) {
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return rails.VaultedCardResult{}, err
	}
	client, err := r.armer().NMIClient(ctx, target.MerchantID, scope)
	if err != nil {
		return rails.VaultedCardResult{}, err
	}
	resp, err := client.CreateCustomerVaultFromCard(ctx, vaultID, billingID, nmiVaultDataFromBilling(b, config.LiveEnvironment(scope.Rail, scope.Environment)), card)
	if err != nil {
		return rails.VaultedCardResult{}, err
	}
	return rails.VaultedCardResult{
		CustomerRef: resp.CustomerVaultID,
		MethodRef:   billingID,
	}, nil
}

func (r *Rail) DeleteEphemeralVault(ctx context.Context, target rails.PSPTarget, customerRef string) error {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return err
	}
	return client.DeleteCustomerVault(ctx, nmiint.DeleteCustomerVaultData{CustomerVaultID: customerRef})
}

func (r *Rail) ReadVaultedCard(ctx context.Context, target rails.PSPTarget, customerRef string) (rails.VaultedCardResult, bool, error) {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return rails.VaultedCardResult{}, false, err
	}
	customer, found, err := client.GetCustomer(ctx, customerRef)
	if err != nil || !found {
		return rails.VaultedCardResult{}, false, err
	}
	entry := customer.PrimaryBilling()
	if entry == nil {
		return rails.VaultedCardResult{CustomerRef: customerRef}, true, nil
	}
	return rails.VaultedCardResult{
		HasCard:     true,
		CustomerRef: customerRef,
		MethodRef:   strings.TrimSpace(entry.ID),
		Card:        VaultedCard(entry.PaymentDetails),
		CardBIN:     nmiint.BINOf(entry.PaymentDetails.CardNumber),
	}, true, nil
}

func (r *Rail) VerifyStoredCredential(ctx context.Context, target rails.PSPTarget, customerRef, methodRef, orderRef string, recurring bool) (string, error) {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return "", fmt.Errorf("%w: %v", rails.ErrAccountNotArmed, err)
	}
	return client.VerifyStoredCredential(ctx, customerRef, methodRef, orderRef, recurring)
}

func (r *Rail) ReadVerificationEvidence(ctx context.Context, target rails.PSPTarget, orderRef, customerRef string) (rails.VerificationEvidence, error) {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return rails.VerificationEvidence{}, fmt.Errorf("%w: %v", rails.ErrAccountNotArmed, err)
	}
	ev, err := client.ReadVerificationEvidence(ctx, orderRef, customerRef)
	if err != nil {
		return rails.VerificationEvidence{}, err
	}
	return rails.VerificationEvidence{
		TransactionID: ev.TransactionID,
		ResponseCode:  ev.ResponseCode,
	}, nil
}

func (r *Rail) EditVaultedCard(ctx context.Context, target rails.PSPTarget, customerRef, methodRef string, expMonth, expYear int, details *billing.BillingDetails, _ string) error {
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return fmt.Errorf("%w: %v", rails.ErrAccountNotArmed, err)
	}
	trimStr := func(s *string) string {
		if s == nil {
			return ""
		}
		return strings.TrimSpace(*s)
	}
	update := nmiint.UpdateCustomerVaultData{
		CustomerVaultID: customerRef,
		BillingID:       methodRef,
	}
	if expMonth > 0 {
		update.CardExp = fmt.Sprintf("%02d%02d", expMonth, expYear%100)
	}
	if details != nil {
		update.FirstName, update.LastName = cardguard.CardholderNameParts(trimStr(details.Name), "", "")
		update.Email, update.Phone = trimStr(details.Email), trimStr(details.Phone)
		if a := details.Address; a != nil {
			update.Address1, update.Address2, update.City = trimStr(a.Line1), trimStr(a.Line2), trimStr(a.City)
			update.State, update.Zip, update.Country = trimStr(a.State), trimStr(a.PostalCode), trimStr(a.Country)
		}
	}
	return client.UpdateCustomerVault(ctx, update)
}
