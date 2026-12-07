package network

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
)

// Store is the persistence contract implemented by network/postgres.Store.
type Store interface {
	Schema() string

	GetOrCreateClaimedProfile(ctx context.Context, in ClaimedProfileInput) (Profile, error)
	GetOrCreateUnclaimedGuest(ctx context.Context, in UnclaimedGuestInput) (Profile, error)
	ClaimGuestProfile(ctx context.Context, in ClaimGuestProfileInput) (Profile, error)
	GetProfile(ctx context.Context, id ProfileID) (Profile, error)
	UpdateProfile(ctx context.Context, id ProfileID, params UpdateProfileParams) (Profile, error)
	PurgeProfile(ctx context.Context, profileID ProfileID, deletedAt time.Time, removeCoreCard func(ctx context.Context, pm ProvisionedMethod) error) error

	ListAddresses(ctx context.Context, profileID ProfileID) (AddressList, error)
	GetAddress(ctx context.Context, profileID ProfileID, addressID AddressID) (Address, error)
	CreateAddress(ctx context.Context, profileID ProfileID, params CreateAddressParams) (Address, error)
	UpdateAddress(ctx context.Context, profileID ProfileID, addressID AddressID, params UpdateAddressParams) (Address, error)
	DeleteAddress(ctx context.Context, profileID ProfileID, addressID AddressID) error
	SetDefaultAddress(ctx context.Context, profileID ProfileID, addressID AddressID) error

	ListPaymentMethods(ctx context.Context, profileID ProfileID) (PaymentMethodList, error)
	GetPaymentMethod(ctx context.Context, profileID ProfileID, pmID PaymentMethodID) (PaymentMethod, error)
	SavePaymentMethod(ctx context.Context, profileID ProfileID, params SavePaymentMethodParams) (PaymentMethod, error)
	SetDefaultPaymentMethod(ctx context.Context, profileID ProfileID, pmID PaymentMethodID) error
	RemovePaymentMethod(ctx context.Context, profileID ProfileID, pmID PaymentMethodID, removeCoreCard func(ctx context.Context, pm ProvisionedMethod) error) (PaymentMethod, error)

	RecordProvisionedMethod(ctx context.Context, in ProvisionedMethod) (ProvisionedMethod, error)
	ListActiveProvisionedMethods(ctx context.Context, profileID ProfileID, pmID PaymentMethodID) ([]ProvisionedMethod, error)
	MarkProvisionedMethodRemoved(ctx context.Context, profileID ProfileID, pmID PaymentMethodID, merchantID billing.MerchantID, corePMID billing.PaymentMethodID) error

	EnsureLink(ctx context.Context, params EnsureLinkParams) (CustomerLink, error)
	ListActiveLinks(ctx context.Context, profileID ProfileID) ([]CustomerLink, error)
	GetActiveLink(ctx context.Context, profileID ProfileID, merchantID billing.MerchantID) (CustomerLink, error)
	GetLink(ctx context.Context, profileID ProfileID, linkID LinkID) (CustomerLink, error)
	RevokeLink(ctx context.Context, profileID ProfileID, linkID LinkID, revokedBy LinkRevokedBy) (CustomerLink, error)

	HandleMerchantRetired(ctx context.Context, merchantID billing.MerchantID) (MerchantRetirementResult, error)
	HandleMerchantCustomerErased(ctx context.Context, merchantID billing.MerchantID, customerID billing.CustomerID) (CustomerErasureResult, error)
}

// ServiceOptions configures a network Service.
type ServiceOptions struct {
	Store Store
	Vault VaultProvider
	Terms TermsGate
	Now   func() time.Time
}

// Service coordinates opt-in deployment-global customer profiles, saved
// addresses, vaulted payment methods, per-merchant links, and lifecycle hygiene
// without coupling to any merchant-scoped internal/modules package.
type Service struct {
	store Store
	vault VaultProvider
	terms TermsGate
	nowFn func() time.Time
}

// NewService constructs a network Service over a Store and optional vendor-neutral
// VaultProvider and TermsGate ports.
func NewService(opts ServiceOptions) (*Service, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalid)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store: opts.Store,
		vault: opts.Vault,
		terms: opts.Terms,
		nowFn: nowFn,
	}, nil
}

// Schema returns the PostgreSQL sibling schema managed by the underlying store.
func (s *Service) Schema() string { return s.store.Schema() }

// Store returns the underlying persistence store.
func (s *Service) Store() Store { return s.store }

// Vault returns the configured VaultProvider, or nil if none was supplied.
func (s *Service) Vault() VaultProvider { return s.vault }

// Terms returns the configured TermsGate, or nil if none was supplied.
func (s *Service) Terms() TermsGate { return s.terms }

func (s *Service) now() time.Time { return s.nowFn().UTC().Truncate(time.Microsecond) }

func (s *Service) checkTerms(ctx context.Context, p Profile, version string) error {
	if s.terms == nil {
		return nil
	}
	version = strings.TrimSpace(version)
	if version == "" {
		version = strings.TrimSpace(p.TermsVersion)
	}
	if version == "" {
		return nil
	}
	if p.Subject == nil {
		return ErrProfileUnclaimed
	}
	accepted, err := s.terms.Accepted(ctx, Actor{
		Issuer:    p.Issuer,
		TenantID:  p.TenantID,
		Subject:   *p.Subject,
		ProfileID: p.ID,
	}, version)
	if err != nil {
		return err
	}
	if !accepted {
		return fmt.Errorf("%w: terms version %q not accepted", ErrTermsNotAccepted, version)
	}
	return nil
}

func (s *Service) GetOrCreateClaimedProfile(ctx context.Context, in ClaimedProfileInput) (Profile, error) {
	return s.store.GetOrCreateClaimedProfile(ctx, in)
}

func (s *Service) GetOrCreateUnclaimedGuest(ctx context.Context, in UnclaimedGuestInput) (Profile, error) {
	return s.store.GetOrCreateUnclaimedGuest(ctx, in)
}

func (s *Service) ClaimGuestProfile(ctx context.Context, in ClaimGuestProfileInput) (Profile, error) {
	return s.store.ClaimGuestProfile(ctx, in)
}

func (s *Service) GetProfile(ctx context.Context, id ProfileID) (Profile, error) {
	return s.store.GetProfile(ctx, id)
}

func (s *Service) UpdateProfile(ctx context.Context, id ProfileID, params UpdateProfileParams) (Profile, error) {
	return s.store.UpdateProfile(ctx, id, params)
}

// PurgeProfile performs safe, idempotent GDPR profile deletion without holding
// DB transactions across outbound vault or merchant card removals.
func (s *Service) PurgeProfile(
	ctx context.Context,
	profileID ProfileID,
	deletedAt time.Time,
	removeCoreCard func(ctx context.Context, pm ProvisionedMethod) error,
) error {
	if deletedAt.IsZero() {
		deletedAt = s.now()
	}
	return s.store.PurgeProfile(ctx, profileID, deletedAt, removeCoreCard)
}

func (s *Service) ListAddresses(ctx context.Context, profileID ProfileID) (AddressList, error) {
	return s.store.ListAddresses(ctx, profileID)
}

func (s *Service) GetAddress(ctx context.Context, profileID ProfileID, addressID AddressID) (Address, error) {
	return s.store.GetAddress(ctx, profileID, addressID)
}

func (s *Service) CreateAddress(ctx context.Context, profileID ProfileID, params CreateAddressParams) (Address, error) {
	return s.store.CreateAddress(ctx, profileID, params)
}

func (s *Service) UpdateAddress(ctx context.Context, profileID ProfileID, addressID AddressID, params UpdateAddressParams) (Address, error) {
	return s.store.UpdateAddress(ctx, profileID, addressID, params)
}

func (s *Service) DeleteAddress(ctx context.Context, profileID ProfileID, addressID AddressID) error {
	return s.store.DeleteAddress(ctx, profileID, addressID)
}

func (s *Service) SetDefaultAddress(ctx context.Context, profileID ProfileID, addressID AddressID) error {
	return s.store.SetDefaultAddress(ctx, profileID, addressID)
}

func (s *Service) ListPaymentMethods(ctx context.Context, profileID ProfileID) (PaymentMethodList, error) {
	return s.store.ListPaymentMethods(ctx, profileID)
}

func (s *Service) GetPaymentMethod(ctx context.Context, profileID ProfileID, pmID PaymentMethodID) (PaymentMethod, error) {
	return s.store.GetPaymentMethod(ctx, profileID, pmID)
}

func (s *Service) SavePaymentMethod(ctx context.Context, profileID ProfileID, params SavePaymentMethodParams) (PaymentMethod, error) {
	if strings.TrimSpace(params.VaultNamespace) == "" && s.vault != nil {
		params.VaultNamespace = strings.TrimSpace(s.vault.Namespace())
	}
	if s.terms != nil {
		p, err := s.store.GetProfile(ctx, profileID)
		if err != nil {
			return PaymentMethod{}, err
		}
		if err := s.checkTerms(ctx, p, params.TermsVersion); err != nil {
			return PaymentMethod{}, err
		}
	}
	return s.store.SavePaymentMethod(ctx, profileID, params)
}

func (s *Service) SetDefaultPaymentMethod(ctx context.Context, profileID ProfileID, pmID PaymentMethodID) error {
	return s.store.SetDefaultPaymentMethod(ctx, profileID, pmID)
}

func (s *Service) RemovePaymentMethod(
	ctx context.Context,
	profileID ProfileID,
	pmID PaymentMethodID,
	removeCoreCard func(ctx context.Context, pm ProvisionedMethod) error,
) (PaymentMethod, error) {
	return s.store.RemovePaymentMethod(ctx, profileID, pmID, removeCoreCard)
}

func (s *Service) RecordProvisionedMethod(ctx context.Context, in ProvisionedMethod) (ProvisionedMethod, error) {
	return s.store.RecordProvisionedMethod(ctx, in)
}

func (s *Service) ListActiveProvisionedMethods(ctx context.Context, profileID ProfileID, pmID PaymentMethodID) ([]ProvisionedMethod, error) {
	return s.store.ListActiveProvisionedMethods(ctx, profileID, pmID)
}

func (s *Service) MarkProvisionedMethodRemoved(ctx context.Context, profileID ProfileID, pmID PaymentMethodID, merchantID billing.MerchantID, corePMID billing.PaymentMethodID) error {
	return s.store.MarkProvisionedMethodRemoved(ctx, profileID, pmID, merchantID, corePMID)
}

func (s *Service) EnsureLink(ctx context.Context, params EnsureLinkParams) (CustomerLink, error) {
	if s.terms != nil {
		p, err := s.store.GetProfile(ctx, params.ProfileID)
		if err != nil {
			return CustomerLink{}, err
		}
		if err := s.checkTerms(ctx, p, params.TermsVersion); err != nil {
			return CustomerLink{}, err
		}
	}
	return s.store.EnsureLink(ctx, params)
}

func (s *Service) ListActiveLinks(ctx context.Context, profileID ProfileID) ([]CustomerLink, error) {
	return s.store.ListActiveLinks(ctx, profileID)
}

func (s *Service) GetActiveLink(ctx context.Context, profileID ProfileID, merchantID billing.MerchantID) (CustomerLink, error) {
	return s.store.GetActiveLink(ctx, profileID, merchantID)
}

func (s *Service) GetLink(ctx context.Context, profileID ProfileID, linkID LinkID) (CustomerLink, error) {
	return s.store.GetLink(ctx, profileID, linkID)
}

func (s *Service) RevokeLink(ctx context.Context, profileID ProfileID, linkID LinkID, revokedBy LinkRevokedBy) (CustomerLink, error) {
	return s.store.RevokeLink(ctx, profileID, linkID, revokedBy)
}

// AuthorizeCheckout validates the saved network payment method and asks the
// configured VaultProvider to mint a merchant-scoped payment token outside any
// database transaction.
func (s *Service) AuthorizeCheckout(
	ctx context.Context,
	profileID ProfileID,
	pmID PaymentMethodID,
	merchantID billing.MerchantID,
	customerID billing.CustomerID,
	reusable bool,
	idempotencyKey string,
) (PaymentMethod, AuthorizeCheckoutResult, error) {
	if s.vault == nil {
		return PaymentMethod{}, AuthorizeCheckoutResult{}, ErrVaultRequired
	}
	pm, err := s.store.GetPaymentMethod(ctx, profileID, pmID)
	if err != nil {
		return PaymentMethod{}, AuthorizeCheckoutResult{}, err
	}
	if pm.Status != PaymentMethodStatusActive || pm.VaultTokenRef == "" {
		return PaymentMethod{}, AuthorizeCheckoutResult{}, ErrPaymentMethodNotActive
	}
	res, err := s.vault.AuthorizeCheckout(ctx, AuthorizeCheckoutRequest{
		ProfileID:       profileID,
		PaymentMethodID: pm.ID,
		VaultNamespace:  pm.VaultNamespace,
		VaultTokenRef:   pm.VaultTokenRef,
		MerchantID:      merchantID,
		CustomerID:      customerID,
		Reusable:        reusable,
		IdempotencyKey:  idempotencyKey,
	})
	if err != nil {
		return PaymentMethod{}, AuthorizeCheckoutResult{}, err
	}
	return pm, res, nil
}

func (s *Service) HandleMerchantRetired(ctx context.Context, merchantID billing.MerchantID) (MerchantRetirementResult, error) {
	return s.store.HandleMerchantRetired(ctx, merchantID)
}

func (s *Service) HandleMerchantCustomerErased(ctx context.Context, merchantID billing.MerchantID, customerID billing.CustomerID) (CustomerErasureResult, error) {
	return s.store.HandleMerchantCustomerErased(ctx, merchantID, customerID)
}
