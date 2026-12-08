package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingauth"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	billingservice "github.com/open-rails/openrails/internal/service"
	"github.com/open-rails/openrails/network"
)

// NetworkProfile is the public wire representation of a deployment-global
// customer profile in the opt-in network layer.
type NetworkProfile struct {
	ID                     network.ProfileID        `json:"id"`
	Issuer                 string                   `json:"issuer"`
	TenantID               uuid.UUID                `json:"tenant_id"`
	Subject                *uuid.UUID               `json:"subject,omitempty"`
	Email                  string                   `json:"email,omitempty"`
	Phone                  string                   `json:"phone,omitempty"`
	FullName               string                   `json:"full_name,omitempty"`
	DefaultAddressID       *network.AddressID       `json:"default_address_id,omitempty"`
	DefaultPaymentMethodID *network.PaymentMethodID `json:"default_payment_method_id,omitempty"`
	TermsVersion           string                   `json:"terms_version,omitempty"`
	ClaimedAt              *time.Time               `json:"claimed_at,omitempty"`
	Status                 network.ProfileStatus    `json:"status"`
	CreatedAt              time.Time                `json:"created_at"`
	UpdatedAt              time.Time                `json:"updated_at"`
}

// UpdateNetworkProfileParams updates contact details and/or default pointers on
// the authenticated caller's network profile.
type UpdateNetworkProfileParams struct {
	Email                  *string                  `json:"email,omitempty"`
	Phone                  *string                  `json:"phone,omitempty"`
	FullName               *string                  `json:"full_name,omitempty"`
	TermsVersion           *string                  `json:"terms_version,omitempty"`
	DefaultAddressID       *network.AddressID       `json:"default_address_id,omitempty"`
	DefaultPaymentMethodID *network.PaymentMethodID `json:"default_payment_method_id,omitempty"`
}

// NetworkAddress is a saved shipping/billing address on a claimed network profile.
type NetworkAddress struct {
	ID            network.AddressID      `json:"id"`
	ProfileID     network.ProfileID      `json:"profile_id"`
	Label         string                 `json:"label,omitempty"`
	RecipientName string                 `json:"recipient_name,omitempty"`
	Phone         string                 `json:"phone,omitempty"`
	Address       billing.BillingAddress `json:"address"`
	CreatedAt     time.Time              `json:"created_at"`
	UpdatedAt     time.Time              `json:"updated_at"`
}

// NetworkAddressList lists saved addresses alongside default_address_id.
type NetworkAddressList struct {
	Items            []NetworkAddress   `json:"items"`
	DefaultAddressID *network.AddressID `json:"default_address_id,omitempty"`
}

// CreateNetworkAddressParams saves a new address on a claimed network profile.
type CreateNetworkAddressParams struct {
	Label         string                 `json:"label,omitempty"`
	RecipientName string                 `json:"recipient_name,omitempty"`
	Phone         string                 `json:"phone,omitempty"`
	Address       billing.BillingAddress `json:"address"`
	SetDefault    bool                   `json:"set_default,omitempty"`
}

// UpdateNetworkAddressParams updates an existing saved address on a claimed network profile.
type UpdateNetworkAddressParams struct {
	Label         *string                 `json:"label,omitempty"`
	RecipientName *string                 `json:"recipient_name,omitempty"`
	Phone         *string                 `json:"phone,omitempty"`
	Address       *billing.BillingAddress `json:"address,omitempty"`
	SetDefault    *bool                   `json:"set_default,omitempty"`
}

// NetworkPaymentMethod is the public wire representation of a network-vaulted
// payment method. VaultTokenRef is intentionally absent so internal custody
// references never cross wire boundaries.
type NetworkPaymentMethod struct {
	ID             network.PaymentMethodID     `json:"id"`
	ProfileID      network.ProfileID           `json:"profile_id"`
	VaultNamespace string                      `json:"vault_namespace"`
	CardBrand      string                      `json:"card_brand,omitempty"`
	CardLast4      string                      `json:"card_last4,omitempty"`
	CardExpMonth   int                         `json:"card_exp_month,omitempty"`
	CardExpYear    int                         `json:"card_exp_year,omitempty"`
	Fingerprint    string                      `json:"fingerprint,omitempty"`
	BillingDetails *billing.BillingDetails     `json:"billing_details,omitempty"`
	TermsVersion   string                      `json:"terms_version,omitempty"`
	Status         network.PaymentMethodStatus `json:"status"`
	CreatedAt      time.Time                   `json:"created_at"`
	RemovedAt      *time.Time                  `json:"removed_at,omitempty"`
}

// NetworkPaymentMethodList lists non-removed network payment methods alongside
// default_payment_method_id.
type NetworkPaymentMethodList struct {
	Items                  []NetworkPaymentMethod   `json:"items"`
	DefaultPaymentMethodID *network.PaymentMethodID `json:"default_payment_method_id,omitempty"`
}

// SaveNetworkPaymentMethodParams stores a vaulted payment method reference on a
// claimed network profile.
type SaveNetworkPaymentMethodParams struct {
	VaultNamespace string                  `json:"vault_namespace,omitempty"`
	VaultTokenRef  string                  `json:"vault_token_ref"`
	CardBrand      string                  `json:"card_brand,omitempty"`
	CardLast4      string                  `json:"card_last4,omitempty"`
	CardExpMonth   int                     `json:"card_exp_month,omitempty"`
	CardExpYear    int                     `json:"card_exp_year,omitempty"`
	Fingerprint    string                  `json:"fingerprint,omitempty"`
	BillingDetails *billing.BillingDetails `json:"billing_details,omitempty"`
	TermsVersion   string                  `json:"terms_version,omitempty"`
	SetDefault     bool                    `json:"set_default,omitempty"`
}

// NetworkCustomerLink records a network profile's explicit consent link to a
// merchant-scoped random billing.CustomerID.
type NetworkCustomerLink struct {
	ID           network.LinkID        `json:"id"`
	ProfileID    network.ProfileID     `json:"profile_id"`
	MerchantID   billing.MerchantID    `json:"merchant_id"`
	CustomerID   billing.CustomerID    `json:"customer_id"`
	Method       network.LinkMethod    `json:"method"`
	TermsVersion string                `json:"terms_version,omitempty"`
	Status       network.LinkStatus    `json:"status"`
	LinkedAt     time.Time             `json:"linked_at"`
	RevokedAt    *time.Time            `json:"revoked_at,omitempty"`
	RevokedBy    network.LinkRevokedBy `json:"revoked_by,omitempty"`
}

// NetworkLinkList lists active per-merchant customer links for the caller's profile.
type NetworkLinkList struct {
	Items []NetworkCustomerLink `json:"items"`
}

func toNetworkProfile(p network.Profile) NetworkProfile {
	return NetworkProfile{
		ID:                     p.ID,
		Issuer:                 p.Issuer,
		TenantID:               p.TenantID,
		Subject:                p.Subject,
		Email:                  p.Email,
		Phone:                  p.Phone,
		FullName:               p.FullName,
		DefaultAddressID:       p.DefaultAddressID,
		DefaultPaymentMethodID: p.DefaultPaymentMethodID,
		TermsVersion:           p.TermsVersion,
		ClaimedAt:              p.ClaimedAt,
		Status:                 p.Status,
		CreatedAt:              p.CreatedAt,
		UpdatedAt:              p.UpdatedAt,
	}
}

func toNetworkAddress(a network.Address) NetworkAddress {
	return NetworkAddress{
		ID:            a.ID,
		ProfileID:     a.ProfileID,
		Label:         a.Label,
		RecipientName: a.RecipientName,
		Phone:         a.Phone,
		Address:       a.Address,
		CreatedAt:     a.CreatedAt,
		UpdatedAt:     a.UpdatedAt,
	}
}

func toNetworkAddressList(list network.AddressList) NetworkAddressList {
	items := make([]NetworkAddress, len(list.Items))
	for i, a := range list.Items {
		items[i] = toNetworkAddress(a)
	}
	return NetworkAddressList{
		Items:            items,
		DefaultAddressID: list.DefaultAddressID,
	}
}

func toNetworkPaymentMethod(pm network.PaymentMethod) NetworkPaymentMethod {
	return NetworkPaymentMethod{
		ID:             pm.ID,
		ProfileID:      pm.ProfileID,
		VaultNamespace: pm.VaultNamespace,
		CardBrand:      pm.CardBrand,
		CardLast4:      pm.CardLast4,
		CardExpMonth:   pm.CardExpMonth,
		CardExpYear:    pm.CardExpYear,
		Fingerprint:    pm.Fingerprint,
		BillingDetails: pm.BillingDetails,
		TermsVersion:   pm.TermsVersion,
		Status:         pm.Status,
		CreatedAt:      pm.CreatedAt,
		RemovedAt:      pm.RemovedAt,
	}
}

func toNetworkPaymentMethodList(list network.PaymentMethodList) NetworkPaymentMethodList {
	items := make([]NetworkPaymentMethod, len(list.Items))
	for i, pm := range list.Items {
		items[i] = toNetworkPaymentMethod(pm)
	}
	return NetworkPaymentMethodList{
		Items:                  items,
		DefaultPaymentMethodID: list.DefaultPaymentMethodID,
	}
}

func toNetworkLink(l network.CustomerLink) NetworkCustomerLink {
	return NetworkCustomerLink{
		ID:           l.ID,
		ProfileID:    l.ProfileID,
		MerchantID:   l.MerchantID,
		CustomerID:   l.CustomerID,
		Method:       l.Method,
		TermsVersion: l.TermsVersion,
		Status:       l.Status,
		LinkedAt:     l.LinkedAt,
		RevokedAt:    l.RevokedAt,
		RevokedBy:    l.RevokedBy,
	}
}

func networkService(r *httprequest.Request) *network.Service {
	if r.State == nil || !r.State.NetworkEnabled() {
		r.ErrorCode(billing.CodeRouteNotFound, "network profiles are not enabled")
		return nil
	}
	return r.State.Network
}

func networkTenantUUID(issuer, rawTenant string) uuid.UUID {
	rawTenant = strings.TrimSpace(rawTenant)
	if rawTenant != "" {
		if u, err := uuid.Parse(rawTenant); err == nil && u != uuid.Nil {
			return u
		}
		return uuid.NewSHA1(uuid.NameSpaceURL, []byte("openrails:network-tenant:"+issuer+"|"+rawTenant))
	}
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("openrails:network-tenant:"+issuer))
}

// resolveNetworkProfile loads or creates the claimed network profile for the
// authenticated interactive identity.
func resolveNetworkProfile(r *httprequest.Request) (network.Profile, *network.Service, bool) {
	svc := networkService(r)
	if svc == nil {
		return network.Profile{}, nil, false
	}
	id, ok := billingauth.IdentityFromContext(r.Request.Context())
	if !ok || strings.TrimSpace(id.Issuer) == "" || strings.TrimSpace(id.Subject) == "" {
		r.ErrorCode(billing.CodeAuthenticationRequired, "network authentication is required")
		return network.Profile{}, nil, false
	}
	subj, err := uuid.Parse(strings.TrimSpace(id.Subject))
	if err != nil || subj == uuid.Nil {
		r.ErrorCode(billing.CodeAuthenticationRequired, "network subject must be a valid UUID")
		return network.Profile{}, nil, false
	}
	email := ""
	if id.EmailVerified || strings.TrimSpace(id.Email) != "" {
		email = strings.TrimSpace(id.Email)
	}
	p, err := svc.GetOrCreateClaimedProfile(r.Request.Context(), network.ClaimedProfileInput{
		Issuer:   strings.TrimSpace(id.Issuer),
		TenantID: networkTenantUUID(strings.TrimSpace(id.Issuer), id.TenantID),
		Subject:  subj,
		Email:    email,
	})
	if err != nil {
		writeNetworkError(r, err, "network profile lookup failed")
		return network.Profile{}, nil, false
	}
	return p, svc, true
}

func writeNetworkError(r *httprequest.Request, err error, internalMsg string) {
	switch {
	case err == nil:
		return
	case errors.Is(err, network.ErrInvalid):
		r.APIError(api.Coded(billing.CodeInvalidParam, err.Error()))
	case errors.Is(err, network.ErrNotFound):
		r.APIError(api.Coded(billing.CodeResourceNotFound, err.Error()))
	case errors.Is(err, network.ErrConflict), errors.Is(err, network.ErrDuplicatePaymentMethod), errors.Is(err, network.ErrPaymentMethodNotActive):
		r.APIError(api.Coded(billing.CodeResourceConflict, err.Error()))
	case errors.Is(err, network.ErrAddressLimitReached):
		r.APIError(api.Coded(billing.CodeAddressLimitExceeded, err.Error()))
	case errors.Is(err, network.ErrProfileUnclaimed):
		r.APIError(api.Coded(billing.CodeNetworkProfileUnclaimed, err.Error()))
	case errors.Is(err, network.ErrProfileDeleting), errors.Is(err, network.ErrProfileDeleted):
		r.APIError(api.Coded(billing.CodeNetworkProfileDeleting, err.Error()))
	case errors.Is(err, network.ErrTermsNotAccepted):
		r.APIError(api.Coded(billing.CodeNetworkTermsRequired, err.Error()))
	case errors.Is(err, network.ErrVaultRequired):
		r.APIError(api.Coded(billing.CodeNetworkVaultUnavailable, err.Error()))
	default:
		writeRefusal(r, err, internalMsg)
	}
}

// networkCoreCardRemover returns a safe callback that deletes a provisioned
// merchant-scoped core card, skipping retired/deleted merchants and
// already-removed cards so card removal and GDPR purge never deadlock.
func networkCoreCardRemover(r *httprequest.Request) func(context.Context, network.ProvisionedMethod) error {
	return func(ctx context.Context, prov network.ProvisionedMethod) error {
		if r.State == nil || r.State.DB == nil {
			return nil
		}
		live, err := merchantIsLive(ctx, r.State, prov.MerchantID)
		if err != nil {
			return err
		}
		if !live {
			return nil
		}
		svc, err := billingservice.New(r.Log, r.State)
		if err != nil {
			return err
		}
		mctx := merchant.WithID(ctx, prov.MerchantID)
		err = svc.DeletePaymentMethod(mctx, prov.CustomerID, prov.PaymentMethodID)
		if err != nil {
			var apiErr *api.APIError
			if errors.As(err, &apiErr) && (apiErr.Code == billing.CodeResourceNotFound || apiErr.Code == billing.CodeMerchantUnresolved) {
				return nil
			}
			if errors.Is(err, billing.ErrNotFound) || errors.Is(err, billing.ErrMerchantNotFound) || errors.Is(err, billing.ErrMerchantUnresolved) {
				return nil
			}
			r.Log.WarnContext(ctx, "network: core provisioned card removal failed",
				logx.Err(err),
				"merchant_id", prov.MerchantID.String(),
				"customer_id", prov.CustomerID.String(),
				"payment_method_id", prov.PaymentMethodID.String(),
			)
			return err
		}
		return nil
	}
}

func GetNetworkProfile(r *httprequest.Request) {
	p, _, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, toNetworkProfile(p))
}

func UpdateNetworkProfile(r *httprequest.Request) {
	var body UpdateNetworkProfileParams
	if !r.BindJSON(&body) {
		return
	}
	if refuseCardNumber(r, body) {
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	ctx := r.Request.Context()
	if body.Email != nil || body.Phone != nil || body.FullName != nil || body.TermsVersion != nil {
		updated, err := svc.UpdateProfile(ctx, p.ID, network.UpdateProfileParams{
			Email:        body.Email,
			Phone:        body.Phone,
			FullName:     body.FullName,
			TermsVersion: body.TermsVersion,
		})
		if err != nil {
			writeNetworkError(r, err, "update network profile failed")
			return
		}
		p = updated
	}
	if body.DefaultAddressID != nil && !body.DefaultAddressID.IsZero() {
		if err := svc.SetDefaultAddress(ctx, p.ID, *body.DefaultAddressID); err != nil {
			writeNetworkError(r, err, "set default network address failed")
			return
		}
	}
	if body.DefaultPaymentMethodID != nil && !body.DefaultPaymentMethodID.IsZero() {
		if err := svc.SetDefaultPaymentMethod(ctx, p.ID, *body.DefaultPaymentMethodID); err != nil {
			writeNetworkError(r, err, "set default network payment method failed")
			return
		}
	}
	final, err := svc.GetProfile(ctx, p.ID)
	if err != nil {
		writeNetworkError(r, err, "reload network profile failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, toNetworkProfile(final))
}

func DeleteNetworkProfile(r *httprequest.Request) {
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	var deletedAt time.Time
	if r.State != nil && r.State.Clock != nil {
		deletedAt = r.State.Clock.Now().UTC()
	}
	if err := svc.PurgeProfile(r.Request.Context(), p.ID, deletedAt, networkCoreCardRemover(r)); err != nil {
		writeNetworkError(r, err, "purge network profile failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, billing.DeleteResult{Deleted: true})
}

func ListNetworkAddresses(r *httprequest.Request) {
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	list, err := svc.ListAddresses(r.Request.Context(), p.ID)
	if err != nil {
		writeNetworkError(r, err, "list network addresses failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, toNetworkAddressList(list))
}

func CreateNetworkAddress(r *httprequest.Request) {
	var body CreateNetworkAddressParams
	if !r.BindJSON(&body) {
		return
	}
	if refuseCardNumber(r, body) {
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	addr, err := svc.CreateAddress(r.Request.Context(), p.ID, network.CreateAddressParams{
		Label:         body.Label,
		RecipientName: body.RecipientName,
		Phone:         body.Phone,
		Address:       body.Address,
		SetDefault:    body.SetDefault,
	})
	if err != nil {
		writeNetworkError(r, err, "create network address failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusCreated, toNetworkAddress(addr))
}

func parseNetworkAddressIDParam(r *httprequest.Request) (network.AddressID, bool) {
	id, err := network.ParseAddressID(r.Param("address_id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "network address not found"))
		return network.AddressID{}, false
	}
	return id, true
}

func GetNetworkAddress(r *httprequest.Request) {
	addrID, ok := parseNetworkAddressIDParam(r)
	if !ok {
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	addr, err := svc.GetAddress(r.Request.Context(), p.ID, addrID)
	if err != nil {
		writeNetworkError(r, err, "get network address failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, toNetworkAddress(addr))
}

func UpdateNetworkAddress(r *httprequest.Request) {
	addrID, ok := parseNetworkAddressIDParam(r)
	if !ok {
		return
	}
	var body UpdateNetworkAddressParams
	if !r.BindJSON(&body) {
		return
	}
	if refuseCardNumber(r, body) {
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	addr, err := svc.UpdateAddress(r.Request.Context(), p.ID, addrID, network.UpdateAddressParams{
		Label:         body.Label,
		RecipientName: body.RecipientName,
		Phone:         body.Phone,
		Address:       body.Address,
		SetDefault:    body.SetDefault,
	})
	if err != nil {
		writeNetworkError(r, err, "update network address failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, toNetworkAddress(addr))
}

func DeleteNetworkAddress(r *httprequest.Request) {
	addrID, ok := parseNetworkAddressIDParam(r)
	if !ok {
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	if err := svc.DeleteAddress(r.Request.Context(), p.ID, addrID); err != nil {
		writeNetworkError(r, err, "delete network address failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, billing.DeleteResult{Deleted: true})
}

func SetDefaultNetworkAddress(r *httprequest.Request) {
	addrID, ok := parseNetworkAddressIDParam(r)
	if !ok {
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	if err := svc.SetDefaultAddress(r.Request.Context(), p.ID, addrID); err != nil {
		writeNetworkError(r, err, "set default network address failed")
		return
	}
	addr, err := svc.GetAddress(r.Request.Context(), p.ID, addrID)
	if err != nil {
		writeNetworkError(r, err, "get default network address failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, toNetworkAddress(addr))
}

func ListNetworkPaymentMethods(r *httprequest.Request) {
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	list, err := svc.ListPaymentMethods(r.Request.Context(), p.ID)
	if err != nil {
		writeNetworkError(r, err, "list network payment methods failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, toNetworkPaymentMethodList(list))
}

func SaveNetworkPaymentMethod(r *httprequest.Request) {
	var body SaveNetworkPaymentMethodParams
	if !r.BindJSON(&body) {
		return
	}
	if refuseCardNumber(r, body) {
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	pm, err := svc.SavePaymentMethod(r.Request.Context(), p.ID, network.SavePaymentMethodParams{
		VaultNamespace: body.VaultNamespace,
		VaultTokenRef:  body.VaultTokenRef,
		CardBrand:      body.CardBrand,
		CardLast4:      body.CardLast4,
		CardExpMonth:   body.CardExpMonth,
		CardExpYear:    body.CardExpYear,
		Fingerprint:    body.Fingerprint,
		BillingDetails: body.BillingDetails,
		TermsVersion:   body.TermsVersion,
		SetDefault:     body.SetDefault,
	})
	if err != nil {
		writeNetworkError(r, err, "save network payment method failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusCreated, toNetworkPaymentMethod(pm))
}

func parseNetworkPaymentMethodIDParam(r *httprequest.Request) (network.PaymentMethodID, bool) {
	id, err := network.ParsePaymentMethodID(r.Param("payment_method_id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "network payment method not found"))
		return network.PaymentMethodID{}, false
	}
	return id, true
}

func DeleteNetworkPaymentMethod(r *httprequest.Request) {
	pmID, ok := parseNetworkPaymentMethodIDParam(r)
	if !ok {
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	removed, err := svc.RemovePaymentMethod(r.Request.Context(), p.ID, pmID, networkCoreCardRemover(r))
	if err != nil {
		writeNetworkError(r, err, "remove network payment method failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, billing.DeleteResult{ID: removed.ID.String(), Deleted: true})
}

func SetDefaultNetworkPaymentMethod(r *httprequest.Request) {
	pmID, ok := parseNetworkPaymentMethodIDParam(r)
	if !ok {
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	if err := svc.SetDefaultPaymentMethod(r.Request.Context(), p.ID, pmID); err != nil {
		writeNetworkError(r, err, "set default network payment method failed")
		return
	}
	pm, err := svc.GetPaymentMethod(r.Request.Context(), p.ID, pmID)
	if err != nil {
		writeNetworkError(r, err, "get default network payment method failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, toNetworkPaymentMethod(pm))
}

func ListNetworkLinks(r *httprequest.Request) {
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	links, err := svc.ListActiveLinks(r.Request.Context(), p.ID)
	if err != nil {
		writeNetworkError(r, err, "list network links failed")
		return
	}
	items := make([]NetworkCustomerLink, len(links))
	for i, l := range links {
		items[i] = toNetworkLink(l)
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, NetworkLinkList{Items: items})
}

func DeleteNetworkLink(r *httprequest.Request) {
	linkID, err := network.ParseLinkID(r.Param("link_id"))
	if err != nil || linkID.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "network link not found"))
		return
	}
	p, svc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	revoked, err := svc.RevokeLink(r.Request.Context(), p.ID, linkID, network.LinkRevokedByCustomer)
	if err != nil {
		writeNetworkError(r, err, "revoke network link failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, billing.DeleteResult{ID: revoked.ID.String(), Deleted: true})
}
