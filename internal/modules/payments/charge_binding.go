package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchants"
)

func custodiansOrDefault(reg *custodians.Registry) *custodians.Registry {
	if reg != nil {
		return reg
	}
	return custodians.Default()
}

// CustodyOf is the custody configuration bound to d (db.MerchantConfig); nil
// when none is.
func CustodyOf(d *db.DB) *merchants.Service {
	custody, _ := d.MerchantConfig().(*merchants.Service)
	return custody
}

// RequiresCustodianBinding reports whether custodianKind's descriptor requires
// an immutable custody policy binding.
func RequiresCustodianBinding(reg *custodians.Registry, custodianKind string) bool {
	adapter, ok := custodiansOrDefault(reg).Lookup(custodianKind)
	if !ok {
		return false
	}
	return adapter.Descriptor().RequiresBinding
}

// resolveBindingFreezer resolves the BindingFreezer for custodianKind. Whether
// a binding is required is always decided from the custodian's Descriptor
// (RequiresBinding). Static/incomplete registries without a registered
// BindingFreezer fail closed rather than silently waiving the requirement.
func resolveBindingFreezer(reg *custodians.Registry, custodianKind string) (custodians.BindingFreezer, bool, error) {
	r := custodiansOrDefault(reg)
	adapter, ok := r.Lookup(custodianKind)
	if !ok || !adapter.Descriptor().RequiresBinding {
		return nil, false, nil
	}
	freezer, ok := custodians.As[custodians.BindingFreezer](r, custodianKind)
	if !ok {
		return nil, true, fmt.Errorf("custodian %s requires a binding freezer", custodianKind)
	}
	return freezer, true, nil
}

// ValidateCustodianBinding checks that binding matches custodianKind's
// descriptor requirement and BindingFreezer contract: required and valid when
// RequiresBinding is true (failing closed if no freezer is registered), and
// empty otherwise.
func ValidateCustodianBinding(reg *custodians.Registry, custodianKind string, binding custodians.FrozenBinding) error {
	freezer, needsBinding, err := resolveBindingFreezer(reg, custodianKind)
	if err != nil {
		return err
	}
	if !needsBinding {
		if !custodians.BindingEmpty(binding) {
			return errors.New("non-binding custodian carries foreign custody policy")
		}
		return nil
	}
	if custodians.BindingEmpty(binding) {
		return fmt.Errorf("custodian %s requires an accepted custody binding", custodianKind)
	}
	return freezer.ValidateBinding(binding)
}

// FreezeCustodianBinding reads the PSP and custodian identities under admission
// locks and freezes the custodian's immutable policy binding via its
// BindingFreezer capability. For custodians whose descriptor does not require a
// binding, it returns (nil, nil).
func FreezeCustodianBinding(ctx context.Context, reg *custodians.Registry, q *gen.Queries, custody *merchants.Service, method gen.BillingPaymentMethod, psp uuid.UUID, deploymentURL string) (custodians.FrozenBinding, error) {
	if reg == nil && custody != nil {
		reg = custody.Custodians()
	}
	freezer, needsBinding, err := resolveBindingFreezer(reg, method.Custodian)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInstrumentChanged, err)
	}
	if !needsBinding {
		return nil, nil
	}
	if custody == nil {
		return nil, fmt.Errorf("%w: custodian %s is not configured", ErrInstrumentChanged, method.Custodian)
	}
	accounts, err := q.GetCollectionCustodianAccountsForShare(ctx, gen.GetCollectionCustodianAccountsForShareParams{
		MerchantID:  method.MerchantID,
		PspID:       psp,
		CardVaultID: method.CardVaultID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInstrumentChanged
	}
	if err != nil {
		return nil, err
	}
	row := accounts.BillingCardVault
	if accounts.BillingPsp.Rail != method.Rail || row.Kind != method.Custodian || row.Environment == nil || *row.Environment != config.EnvironmentClass(accounts.BillingPsp.Rail, accounts.BillingPsp.Environment) {
		return nil, ErrInstrumentChanged
	}
	scope, ok, err := custody.CustodianScopeByID(ctx, billing.MerchantID(method.MerchantID), row.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrInstrumentChanged
	}
	return freezeWithFreezer(freezer, scope, deploymentURL)
}

// FreezeCustodianBindingFromScope freezes a custodian's policy binding from an
// already-loaded CustodianScope.
func FreezeCustodianBindingFromScope(reg *custodians.Registry, scope merchants.CustodianScope, deploymentURL string) (custodians.FrozenBinding, error) {
	freezer, needsBinding, err := resolveBindingFreezer(reg, scope.Kind)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInstrumentChanged, err)
	}
	if !needsBinding {
		return nil, nil
	}
	return freezeWithFreezer(freezer, scope, deploymentURL)
}

func freezeWithFreezer(freezer custodians.BindingFreezer, scope merchants.CustodianScope, deploymentURL string) (custodians.FrozenBinding, error) {
	raw, err := freezer.FreezeBinding(custodians.Credentials{
		Kind:          scope.Kind,
		Environment:   scope.Environment,
		AccountID:     scope.AccountID,
		Settings:      scope.Settings,
		DeploymentURL: deploymentURL,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInstrumentChanged, err)
	}
	return raw, nil
}

// RecheckCustodianBinding verifies under admission/submission locks that the
// custodian's current policy binding still equals accepted. When deploymentURL
// is empty (a lock-only check without runtime deployment config), the accepted
// binding's own deployment URL is preserved while account and profile identity
// are re-verified from the database and configuration store.
func RecheckCustodianBinding(ctx context.Context, reg *custodians.Registry, q *gen.Queries, custody *merchants.Service, method gen.BillingPaymentMethod, psp uuid.UUID, deploymentURL string, accepted custodians.FrozenBinding) error {
	if reg == nil && custody != nil {
		reg = custody.Custodians()
	}
	if !RequiresCustodianBinding(reg, method.Custodian) {
		if !custodians.BindingEmpty(accepted) {
			return ErrInstrumentChanged
		}
		return nil
	}
	if custodians.BindingEmpty(accepted) {
		return ErrInstrumentChanged
	}
	if deploymentURL == "" {
		var meta struct {
			APIBaseURL string `json:"api_base_url"`
		}
		if err := json.Unmarshal(accepted, &meta); err == nil {
			deploymentURL = meta.APIBaseURL
		}
	}
	current, err := FreezeCustodianBinding(ctx, reg, q, custody, method, psp, deploymentURL)
	if err != nil {
		return err
	}
	if !custodians.BindingEqual(current, accepted) {
		return ErrInstrumentChanged
	}
	return nil
}
