package hyperswitch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
)

// Binding freezes the HyperSwitch custody policy of one accepted operation.
// Credentials may rotate; account, profile and trusted deployment may not be
// silently replaced while recovering that operation.
type Binding struct {
	AccountID  string `json:"account_id"`
	ProfileID  string `json:"profile_id"`
	APIBaseURL string `json:"api_base_url"`
}

// CanonicalDeploymentURL validates and normalizes a HyperSwitch deployment base URL.
func CanonicalDeploymentURL(raw string) (string, error) {
	canonical := strings.TrimRight(raw, "/")
	u, err := url.Parse(canonical)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") || strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("%w: HyperSwitch deployment binding is invalid", custodians.ErrInvalidBinding)
	}
	return canonical, nil
}

// Validate checks that b names a canonical HyperSwitch account, profile, and deployment.
func (b Binding) Validate() error {
	if b.AccountID == "" || b.ProfileID == "" || len(b.AccountID) > 256 || len(b.ProfileID) > 256 || strings.TrimSpace(b.AccountID) != b.AccountID || strings.TrimSpace(b.ProfileID) != b.ProfileID {
		return fmt.Errorf("%w: HyperSwitch account/profile binding is invalid", custodians.ErrInvalidBinding)
	}
	canonical, err := CanonicalDeploymentURL(b.APIBaseURL)
	if err != nil || canonical != b.APIBaseURL {
		return fmt.Errorf("%w: HyperSwitch deployment binding is not canonical", custodians.ErrInvalidBinding)
	}
	return nil
}

// ParseBinding strictly decodes and validates raw as a HyperSwitch Binding.
func ParseBinding(raw custodians.FrozenBinding) (Binding, error) {
	if custodians.BindingEmpty(raw) {
		return Binding{}, fmt.Errorf("%w: HyperSwitch binding is empty", custodians.ErrInvalidBinding)
	}
	var b Binding
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return Binding{}, fmt.Errorf("%w: %w", custodians.ErrInvalidBinding, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return Binding{}, fmt.Errorf("%w: trailing data in HyperSwitch binding", custodians.ErrInvalidBinding)
	}
	if err := b.Validate(); err != nil {
		return Binding{}, err
	}
	return b, nil
}

// FreezeBinding implements custodians.BindingFreezer for HyperSwitch.
func (c *Custodian) FreezeBinding(creds custodians.Credentials) (custodians.FrozenBinding, error) {
	if kind := custodians.Normalize(creds.Kind); kind != "" && kind != models.CustodianHyperSwitch {
		return nil, fmt.Errorf("%w: unexpected custodian kind %q", custodians.ErrInvalidBinding, creds.Kind)
	}
	parsed, err := custodians.ParseSettings(models.CustodianHyperSwitch, creds.Settings)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", custodians.ErrInvalidBinding, err)
	}
	canonical, err := CanonicalDeploymentURL(creds.DeploymentURL)
	if err != nil {
		return nil, err
	}
	b := Binding{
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

// ValidateBinding implements custodians.BindingFreezer for HyperSwitch.
func (c *Custodian) ValidateBinding(raw custodians.FrozenBinding) error {
	_, err := ParseBinding(raw)
	return err
}

var _ custodians.BindingFreezer = (*Custodian)(nil)
