package ccbill

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
)

var (
	_ rails.HostedCheckoutAdapter  = (*Rail)(nil)
	_ rails.RefundReadinessChecker = (*Rail)(nil)
)

// CheckRefundReady verifies that the CCBill PSP has an armed DataLink login.
func (r *Rail) CheckRefundReady(ctx context.Context, target rails.PSPTarget) error {
	if r == nil || r.deps.RailConfigsFn == nil {
		return fmt.Errorf("ccbill refunds are unavailable: the payment's PSP has no armed DataLink login: %w", rails.ErrAccountNotArmed)
	}
	if target.ID != uuid.Nil {
		ctx = db.WithPSPID(ctx, target.ID)
	}
	if err := intents.CCBillRefundsReady(ctx, r.deps.RailConfigsFn()); err != nil {
		return fmt.Errorf("ccbill refunds are unavailable: the payment's PSP has no armed DataLink login: %w", rails.ErrAccountNotArmed)
	}
	return nil
}

func (r *Rail) flexFormClient(ctx context.Context, target rails.PSPTarget, requestedSubacc string) (*ccbillint.CCBillClient, error) {
	svc := r.merchants()
	if svc == nil {
		return nil, errors.New("missing scoped merchant CCBill PSP resolver")
	}
	var scope merchants.PSPScope
	var ok bool
	var err error
	if target.ID != uuid.Nil {
		scope, ok, err = svc.PSPScopeByID(ctx, target.MerchantID, target.ID)
	} else {
		scope, ok, err = svc.ActivePSPScope(ctx, target.MerchantID, string(models.RailCCBill))
	}
	if err != nil {
		return nil, err
	}
	if !ok || scope.Rail != string(models.RailCCBill) {
		return nil, errors.New("missing scoped merchant CCBill PSP")
	}
	if scope.Archived {
		return nil, fmt.Errorf("CCBill PSP %s: %w: %w", scope.ID, railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
	}
	if err := config.ValidateRailAccountID(models.RailCCBill, scope.AccountID); err != nil {
		return nil, err
	}
	subaccounts, defaultSubacc, err := config.CCBillSubaccounts(scope.Settings)
	if err != nil {
		return nil, err
	}
	subacc := strings.TrimSpace(requestedSubacc)
	if subacc == "" {
		subacc = defaultSubacc
	}
	if !slices.Contains(subaccounts, subacc) {
		return nil, fmt.Errorf("CCBill subaccount %q is not configured on account %s", subacc, scope.AccountID)
	}
	readSecret := func(key string) (string, error) {
		ref, err := scope.SecretRef(key)
		if err != nil {
			return "", err
		}
		sec, err := merchants.ReadSecretRef(ctx, svc.Secrets(), target.MerchantID, ref)
		if errors.Is(err, merchants.ErrSecretNotFound) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("load merchant CCBill %s: %w", key, err)
		}
		return strings.TrimSpace(sec.Value), nil
	}
	salt, err := readSecret(rails.CCBillSubaccountSaltKey(subacc))
	if err != nil {
		return nil, err
	}
	if salt == "" {
		return nil, ccbillint.ErrMissingSalt
	}
	dlUser, err := readSecret("datalink_username")
	if err != nil {
		return nil, err
	}
	dlPass, err := readSecret("datalink_password")
	if err != nil {
		return nil, err
	}
	if (dlUser == "") != (dlPass == "") {
		return nil, errors.New("merchant CCBill DataLink requires both datalink_username and datalink_password")
	}
	cfg := &config.CCBillConfig{
		ClientAccNum:      strings.TrimSpace(scope.AccountID),
		Subaccounts:       subaccounts,
		DefaultSubaccount: defaultSubacc,
		Salts:             map[string]string{subacc: salt},
		DataLinkUsername:  dlUser,
		DataLinkPassword:  dlPass,
		Sandbox:           scope.Environment == config.EnvironmentSandbox,
	}
	client, err := ccbillint.NewClientForSubaccount(cfg, subacc)
	if err != nil {
		return nil, err
	}
	client.ReadOnly = r.deps.DB == nil || (controls.View{DB: r.deps.DB}).Posture(ctx, target.MerchantID.UUID()).ReadOnly()
	return client, nil
}

// CreateHostedCheckout signs a CCBill FlexForm URL for a subscription signup.
func (r *Rail) CreateHostedCheckout(ctx context.Context, target rails.PSPTarget, req rails.HostedCheckoutRequest) (rails.HostedCheckoutResult, error) {
	client, err := r.flexFormClient(ctx, target, req.Subaccount)
	if err != nil {
		return rails.HostedCheckoutResult{}, err
	}
	link, err := client.GenerateFlexFormURL(&ccbillint.GenerateFlexFormURLParams{
		Username:      strings.TrimSpace(req.CustomerUsername),
		Email:         strings.TrimSpace(req.CustomerEmail),
		FlexID:        req.FlexID,
		ReservationID: billing.ProviderOperationID(req.OperationID).String(),
		Currency:      req.Currency,
	})
	if err != nil {
		return rails.HostedCheckoutResult{}, err
	}
	return rails.HostedCheckoutResult{
		URL:        link.RedirectURL,
		Subaccount: client.Subaccount(),
		ExpiresAt:  req.ExpiresAt,
	}, nil
}

// CreateHostedUpgrade signs a CCBill FlexForm upgrade URL.
func (r *Rail) CreateHostedUpgrade(ctx context.Context, target rails.PSPTarget, req rails.HostedUpgradeRequest) (string, error) {
	client, err := r.flexFormClient(ctx, target, req.Subaccount)
	if err != nil {
		return "", err
	}
	resp, err := client.GenerateUpgradeFlexFormURL(&ccbillint.GenerateUpgradeFlexFormURLParams{
		Username:               req.Username,
		Email:                  req.Email,
		FlexID:                 req.FlexID,
		Currency:               req.Currency,
		OriginalSubscriptionID: req.ExistingSubscriptionRef,
	})
	if err != nil {
		return "", err
	}
	return resp.RedirectURL, nil
}

func (r *Rail) ReadHostedCheckout(context.Context, rails.PSPTarget, string) (rails.HostedCheckoutSession, error) {
	return rails.HostedCheckoutSession{}, errors.New("ccbill does not support hosted checkout session reads")
}

func (r *Rail) ExpireHostedCheckout(context.Context, rails.PSPTarget, string) (rails.HostedCheckoutSession, error) {
	return rails.HostedCheckoutSession{}, errors.New("ccbill does not support hosted checkout session expiration")
}

func (r *Rail) SaleSubscriptionMetadataKey() string {
	return ccbillint.SaleSubscriptionKey
}
