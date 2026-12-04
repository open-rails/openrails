package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
)

// HyperSwitchBinding freezes the custody policy of one accepted HyperSwitch
// operation. Credentials may rotate; account, profile and trusted deployment
// may not be silently replaced while recovering that operation.
type HyperSwitchBinding struct {
	AccountID  string `json:"account_id"`
	ProfileID  string `json:"profile_id"`
	APIBaseURL string `json:"api_base_url"`
}

// CanonicalHyperSwitchDeployment validates and normalizes a HyperSwitch
// deployment URL.
func CanonicalHyperSwitchDeployment(raw string) (string, error) {
	canonical := strings.TrimRight(raw, "/")
	u, err := url.Parse(canonical)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") || strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("%w: HyperSwitch deployment binding is invalid", custodians.ErrInvalidBinding)
	}
	return canonical, nil
}

// Validate checks that b names a canonical HyperSwitch account, profile, and
// deployment.
func (b HyperSwitchBinding) Validate() error {
	if b.AccountID == "" || b.ProfileID == "" || len(b.AccountID) > 256 || len(b.ProfileID) > 256 || strings.TrimSpace(b.AccountID) != b.AccountID || strings.TrimSpace(b.ProfileID) != b.ProfileID {
		return fmt.Errorf("%w: HyperSwitch account/profile binding is invalid", custodians.ErrInvalidBinding)
	}
	canonical, err := CanonicalHyperSwitchDeployment(b.APIBaseURL)
	if err != nil || canonical != b.APIBaseURL {
		return fmt.Errorf("%w: HyperSwitch deployment binding is not canonical", custodians.ErrInvalidBinding)
	}
	return nil
}

// ParseHyperSwitchBinding strictly decodes a frozen binding into a typed
// HyperSwitchBinding.
func ParseHyperSwitchBinding(raw custodians.FrozenBinding) (HyperSwitchBinding, error) {
	if custodians.BindingEmpty(raw) {
		return HyperSwitchBinding{}, fmt.Errorf("%w: HyperSwitch binding is empty", custodians.ErrInvalidBinding)
	}
	var b HyperSwitchBinding
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return HyperSwitchBinding{}, fmt.Errorf("%w: %w", custodians.ErrInvalidBinding, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return HyperSwitchBinding{}, fmt.Errorf("%w: trailing data in HyperSwitch binding", custodians.ErrInvalidBinding)
	}
	if err := b.Validate(); err != nil {
		return HyperSwitchBinding{}, err
	}
	return b, nil
}

// hyperSwitchBindingFreezer backs pure stateless decode/validation helpers
// when no *custodians.Registry is passed (reg == nil). Explicit registries
// always resolve their own registered BindingFreezer and fail closed if none
// is registered.
type hyperSwitchBindingFreezer struct{}

func (hyperSwitchBindingFreezer) FreezeBinding(creds custodians.Credentials) (custodians.FrozenBinding, error) {
	if kind := custodians.Normalize(creds.Kind); kind != "" && kind != models.CustodianHyperSwitch {
		return nil, fmt.Errorf("%w: unexpected custodian kind %q", custodians.ErrInvalidBinding, creds.Kind)
	}
	parsed, err := custodians.ParseSettings(models.CustodianHyperSwitch, creds.Settings)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", custodians.ErrInvalidBinding, err)
	}
	canonical, err := CanonicalHyperSwitchDeployment(creds.DeploymentURL)
	if err != nil {
		return nil, err
	}
	b := HyperSwitchBinding{
		AccountID:  creds.AccountID,
		ProfileID:  parsed.ProfileID,
		APIBaseURL: canonical,
	}
	if err := b.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", custodians.ErrInvalidBinding, err)
	}
	return custodians.FrozenBinding(raw), nil
}

func (hyperSwitchBindingFreezer) ValidateBinding(raw custodians.FrozenBinding) error {
	_, err := ParseHyperSwitchBinding(raw)
	return err
}

// FreezeHyperSwitchBinding reads the PSP and custodian identities under
// admission locks and returns the typed HyperSwitch binding.
func FreezeHyperSwitchBinding(ctx context.Context, q *gen.Queries, custody *merchants.Service, method gen.BillingPaymentMethod, psp uuid.UUID, deployment string) (HyperSwitchBinding, error) {
	raw, err := FreezeCustodianBinding(ctx, nil, q, custody, method, psp, deployment)
	if err != nil {
		return HyperSwitchBinding{}, err
	}
	return ParseHyperSwitchBinding(raw)
}

// HyperSwitchBindingFromAccount is the typed binding a HyperSwitch custodian's
// configuration names.
func HyperSwitchBindingFromAccount(custodian merchants.CustodianScope, deployment string) (HyperSwitchBinding, error) {
	raw, err := FreezeCustodianBindingFromScope(nil, custodian, deployment)
	if err != nil {
		return HyperSwitchBinding{}, err
	}
	return ParseHyperSwitchBinding(raw)
}

// CustodyOf is the custody configuration bound to d (db.MerchantConfig); nil
// when none is.
func CustodyOf(d *db.DB) *merchants.Service {
	custody, _ := d.MerchantConfig().(*merchants.Service)
	return custody
}
