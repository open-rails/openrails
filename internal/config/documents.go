package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/providerkit"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/secretset"
	"github.com/open-rails/openrails/internal/shippingproviders"
	"github.com/open-rails/openrails/internal/taxproviders"
)

// A PSP or custodian document is flat: its rail's (or kind's) own fields sit
// beside rail, environment and archived, and only its credentials nest, under
// secrets. The rail or kind decides which fields exist; any other is refused.

// PSPDocument is a PSP as its document spells it.
type PSPDocument struct {
	Rail        string
	Environment string
	// AccountID is the PSP's account: its rail's account field (gateway_id,
	// account_id, client_accnum, treasury).
	AccountID string
	Custodian string
	Archived  bool
	// TakesNewPayments routes new checkouts to the PSP; off, it still renews,
	// refunds and takes webhooks. Absent from a document it is on.
	TakesNewPayments bool
	// Settings are the rail's other fields.
	Settings map[string]any
	Secrets  map[string]string
	// RetiringWebhookSecrets holds file-declared rotated-out webhook secrets
	// with individual expiries.
	RetiringWebhookSecrets []billing.RetiringSecret
	// WebhookSecretRing holds the full rotating webhook secret ring in Vault
	// documents.
	WebhookSecretRing *secretset.Ring
}

// PSPDocumentFields are the fields a PSP document on rail takes.
func PSPDocumentFields(rail models.Rail) []string {
	d, _ := rails.Lookup(rail)
	out := append([]string{"rail", "environment", "archived", "takes_new_payments"}, d.Fields...)
	out = append(out, d.SettingKeys...)
	if d.WebhookSecretKey != "" {
		out = append(out, "retiring_webhook_secrets", "webhook_secret_ring")
	}
	return append(out, "secrets")
}

// DecodePSPDocument reads a PSP document, refusing a field its rail does not
// take.
func DecodePSPDocument(fields map[string]any) (PSPDocument, error) {
	var d PSPDocument
	rail, err := documentString(fields, "rail")
	if err != nil {
		return d, err
	}
	desc, ok := rails.Lookup(models.Rail(rail))
	if !ok {
		names := make([]string, 0, 4)
		for _, r := range rails.All() {
			names = append(names, string(r.Rail))
		}
		slices.Sort(names)
		if strings.TrimSpace(rail) == "" {
			return d, fmt.Errorf("rail is required (%s)", strings.Join(names, ", "))
		}
		return d, fmt.Errorf("unknown rail %q (%s)", rail, strings.Join(names, ", "))
	}
	d.Rail = string(desc.Rail)
	d.TakesNewPayments = true
	var unknown []string
	account := map[string]string{}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		switch {
		case key == "rail":
		case key == "environment":
			d.Environment, err = documentString(fields, key)
		case key == "archived":
			d.Archived, err = documentBool(key, value)
		case key == "takes_new_payments":
			d.TakesNewPayments, err = documentBool(key, value)
		case key == "secrets":
			d.Secrets, err = documentSecrets(value)
		case key == "webhook_overlap_expires_at":
			return d, fmt.Errorf("webhook_overlap_expires_at was removed; declare rotated-out secrets under retiring_webhook_secrets")
		case key == "client_subacc":
			return d, fmt.Errorf("client_subacc was removed; CCBill PSPs are now one per client_accnum with subaccounts and default_subaccount")
		case key == "datalink_account_level":
			return d, fmt.Errorf("datalink_account_level was removed; CCBill DataLink now always uses an account-level (All subaccounts) user")
		case key == "retiring_webhook_secrets" && desc.WebhookSecretKey != "":
			d.RetiringWebhookSecrets, err = documentRetiringSecrets(value)
		case key == "webhook_secret_ring" && desc.WebhookSecretKey != "":
			d.WebhookSecretRing, err = documentSecretRing(value)
		case slices.Contains(desc.AccountFields, key):
			account[key], err = documentString(fields, key)
		case key == "custodian":
			return d, fmt.Errorf("custodian was renamed to card_vault")
		case key == "card_vault" && slices.Contains(desc.Fields, key):
			d.Custodian, err = documentString(fields, key)
		case slices.Contains(desc.SettingKeys, key):
			if d.Settings == nil {
				d.Settings = map[string]any{}
			}
			d.Settings[key] = value
		default:
			unknown = append(unknown, strconv.Quote(key))
		}
		if err != nil {
			return d, err
		}
	}
	if len(unknown) > 0 {
		return d, fmt.Errorf("a %s PSP has no %s (%s takes %s)", d.Rail, strings.Join(unknown, ", "), d.Rail, strings.Join(PSPDocumentFields(desc.Rail), ", "))
	}
	d.AccountID = rails.Account(desc.Rail, account)
	return d, nil
}

// Fields is the document's fields.
func (d PSPDocument) Fields() map[string]any {
	out := map[string]any{"rail": d.Rail}
	maps.Copy(out, d.Settings)
	if d.Environment != "" {
		out["environment"] = d.Environment
	}
	for name, value := range rails.AccountParts(models.Rail(d.Rail), d.AccountID) {
		if value != "" {
			out[name] = value
		}
	}
	if d.Custodian != "" {
		out["card_vault"] = d.Custodian
	}
	if d.Archived {
		out["archived"] = true
	}
	if !d.TakesNewPayments {
		out["takes_new_payments"] = false
	}
	if len(d.RetiringWebhookSecrets) > 0 {
		out["retiring_webhook_secrets"] = d.RetiringWebhookSecrets
	}
	if d.WebhookSecretRing != nil && !d.WebhookSecretRing.IsEmpty() {
		out["webhook_secret_ring"] = d.WebhookSecretRing
	}
	if len(d.Secrets) > 0 {
		out["secrets"] = d.Secrets
	}
	return out
}

// MarshalJSON writes the flat document.
func (d PSPDocument) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Fields())
}

// UnmarshalJSON reads the flat document, refusing a field its rail does not
// take.
func (d *PSPDocument) UnmarshalJSON(raw []byte) error {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	decoded, err := DecodePSPDocument(fields)
	if err != nil {
		return err
	}
	*d = decoded
	return nil
}

// The PSP and custodian types are flat documents in YAML: functions
// registered with the decoder, not methods on billing's types.
func init() {
	yaml.RegisterCustomUnmarshaler(decodePSPs)
	yaml.RegisterCustomUnmarshaler(decodeCustodians)
	yaml.RegisterCustomUnmarshaler(decodeTaxProviders)
	yaml.RegisterCustomUnmarshaler(decodeShippingProviders)
	yaml.RegisterCustomUnmarshaler(decodePSPConfig)
	yaml.RegisterCustomUnmarshaler(decodeCustodianConfig)
	yaml.RegisterCustomUnmarshaler(decodeTaxProviderConfig)
	yaml.RegisterCustomUnmarshaler(decodeShippingProviderConfig)
	yaml.RegisterCustomMarshaler(encodePSPConfig)
	yaml.RegisterCustomMarshaler(encodeCustodianConfig)
	yaml.RegisterCustomMarshaler(encodeTaxProviderConfig)
	yaml.RegisterCustomMarshaler(encodeShippingProviderConfig)
}

// decodePSPs reads each PSP's flat document, naming the PSP a refusal is
// about.
func decodePSPs(p *billing.PSPs, raw []byte) error {
	var docs map[string]map[string]any
	if err := yaml.Unmarshal(raw, &docs); err != nil {
		return err
	}
	out := make(billing.PSPs, len(docs))
	for _, key := range slices.Sorted(maps.Keys(docs)) {
		psp, err := pspFromDocument(docs[key])
		if err != nil {
			return fmt.Errorf("psps.%s: %w", key, err)
		}
		out[key] = psp
	}
	*p = out
	return nil
}

// decodeCustodians reads each card vault's flat document, naming the vault
// a refusal is about.
func decodeCustodians(c *billing.CardVaults, raw []byte) error {
	var docs map[string]map[string]any
	if err := yaml.Unmarshal(raw, &docs); err != nil {
		return err
	}
	out := make(billing.CardVaults, len(docs))
	for _, key := range slices.Sorted(maps.Keys(docs)) {
		d, err := DecodeCustodianDocument(docs[key])
		if err != nil {
			return fmt.Errorf("card_vaults.%s: %w", key, err)
		}
		out[key] = billing.CardVaultDeclaration{Kind: billing.CardVaultKind(d.Kind), Environment: billing.Environment(d.Environment), AccountID: d.AccountID, Archived: d.Archived, Settings: d.Settings, Secrets: d.Secrets}
	}
	*c = out
	return nil
}

func pspFromDocument(fields map[string]any) (billing.PSPConfig, error) {
	d, err := DecodePSPDocument(fields)
	if err != nil {
		return billing.PSPConfig{}, err
	}
	if d.WebhookSecretRing != nil {
		return billing.PSPConfig{}, fmt.Errorf("webhook_secret_ring is Vault-managed storage; declare rotated-out secrets under retiring_webhook_secrets")
	}
	var takes *bool
	if !d.TakesNewPayments {
		takes = &d.TakesNewPayments
	}
	return billing.PSPConfig{
		Rail:                   billing.Rail(d.Rail),
		Environment:            billing.Environment(d.Environment),
		AccountID:              d.AccountID,
		CardVault:              d.Custodian,
		Archived:               d.Archived,
		TakesNewPayments:       takes,
		Settings:               d.Settings,
		Secrets:                d.Secrets,
		RetiringWebhookSecrets: d.RetiringWebhookSecrets,
	}, nil
}

// decodePSPConfig reads a PSP's flat document.
func decodePSPConfig(p *billing.PSPConfig, raw []byte) error {
	var fields map[string]any
	if err := yaml.Unmarshal(raw, &fields); err != nil {
		return err
	}
	psp, err := pspFromDocument(fields)
	if err != nil {
		return err
	}
	*p = psp
	return nil
}

// encodePSPConfig writes a PSP's flat document.
func encodePSPConfig(p billing.PSPConfig) ([]byte, error) {
	first := append([]string{"rail", "environment"}, rails.AccountFields(models.Rail(p.Rail))...)
	return yaml.Marshal(orderedFields(PSPDocument{
		Rail:                   string(p.Rail),
		Environment:            string(p.Environment),
		AccountID:              p.AccountID,
		Custodian:              p.CardVault,
		Archived:               p.Archived,
		TakesNewPayments:       p.NewPayments(),
		Settings:               p.Settings,
		Secrets:                p.Secrets,
		RetiringWebhookSecrets: p.RetiringWebhookSecrets,
	}.Fields(), first...))
}

// CustodianDocument is a custodian as its document spells it.
type CustodianDocument struct {
	Kind string
	// Environment is the custodian's declared money class (live or test).
	Environment string
	AccountID   string
	Archived    bool
	// Settings are the kind's own fields.
	Settings map[string]any
	Secrets  map[string]string
}

// CustodianDocumentFields are the fields a custodian document of kind takes.
func CustodianDocumentFields(kind string) []string {
	out := []string{"kind", "environment", "account_id", "archived"}
	if d, ok := custodians.Get(kind); ok {
		out = append(out, d.SettingNames()...)
	}
	return append(out, "secrets")
}

// DecodeCustodianDocument reads a custodian document, refusing a field its
// kind does not take.
func DecodeCustodianDocument(fields map[string]any) (CustodianDocument, error) {
	var d CustodianDocument
	kind, err := documentString(fields, "kind")
	if err != nil {
		return d, err
	}
	desc, err := custodians.Require(kind)
	if err != nil {
		return d, err
	}
	d.Kind = desc.Kind
	var unknown []string
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		_, setting := desc.Setting(key)
		switch {
		case key == "kind":
		case key == "environment":
			d.Environment, err = documentString(fields, key)
		case key == "account_id":
			d.AccountID, err = documentString(fields, key)
		case key == "archived":
			d.Archived, err = documentBool(key, value)
		case key == "secrets":
			d.Secrets, err = documentSecrets(value)
		case setting && key == strings.ToLower(key):
			if d.Settings == nil {
				d.Settings = map[string]any{}
			}
			d.Settings[key] = value
		default:
			unknown = append(unknown, strconv.Quote(key))
		}
		if err != nil {
			return d, err
		}
	}
	if len(unknown) > 0 {
		return d, fmt.Errorf("a %s custodian has no %s (%s takes %s)", d.Kind, strings.Join(unknown, ", "), d.Kind, strings.Join(CustodianDocumentFields(d.Kind), ", "))
	}
	return d, nil
}

// Fields is the document's fields.
func (d CustodianDocument) Fields() map[string]any {
	out := map[string]any{"kind": d.Kind}
	maps.Copy(out, d.Settings)
	if d.Environment != "" {
		out["environment"] = d.Environment
	}
	if d.AccountID != "" {
		out["account_id"] = d.AccountID
	}
	if d.Archived {
		out["archived"] = true
	}
	if len(d.Secrets) > 0 {
		out["secrets"] = d.Secrets
	}
	return out
}

// MarshalJSON writes the flat document.
func (d CustodianDocument) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Fields())
}

// UnmarshalJSON reads the flat document, refusing a field its kind does not
// take.
func (d *CustodianDocument) UnmarshalJSON(raw []byte) error {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	decoded, err := DecodeCustodianDocument(fields)
	if err != nil {
		return err
	}
	*d = decoded
	return nil
}

// decodeCustodianConfig reads a card vault's flat document.
func decodeCustodianConfig(c *billing.CardVaultDeclaration, raw []byte) error {
	var fields map[string]any
	if err := yaml.Unmarshal(raw, &fields); err != nil {
		return err
	}
	d, err := DecodeCustodianDocument(fields)
	if err != nil {
		return err
	}
	*c = billing.CardVaultDeclaration{Kind: billing.CardVaultKind(d.Kind), Environment: billing.Environment(d.Environment), AccountID: d.AccountID, Archived: d.Archived, Settings: d.Settings, Secrets: d.Secrets}
	return nil
}

// encodeCustodianConfig writes a card vault's flat document.
func encodeCustodianConfig(c billing.CardVaultDeclaration) ([]byte, error) {
	return yaml.Marshal(orderedFields(CustodianDocument{Kind: string(c.Kind), Environment: string(c.Environment), AccountID: c.AccountID, Archived: c.Archived, Settings: c.Settings, Secrets: c.Secrets}.Fields(), "kind", "environment", "account_id"))
}

// TaxProviderDocument is an external tax provider as its flat document spells it.
type TaxProviderDocument providerkit.ProviderDocument

// TaxProviderDocumentFields are the fields a tax provider document of kind takes.
func TaxProviderDocumentFields(kind string) []string {
	return externalProviderDocumentFields(taxproviders.GetDescriptor, kind)
}

// DecodeTaxProviderDocument reads a flat tax provider document, refusing any
// field its kind does not take.
func DecodeTaxProviderDocument(fields map[string]any) (TaxProviderDocument, error) {
	d, err := decodeExternalProviderDocument("tax provider", taxproviders.RequireDescriptor, TaxProviderDocumentFields, fields)
	return TaxProviderDocument(d), err
}

// Fields is the flat tax provider document's fields.
func (d TaxProviderDocument) Fields() map[string]any {
	return providerkit.ProviderDocument(d).Fields()
}

// MarshalJSON writes the flat document.
func (d TaxProviderDocument) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Fields())
}

// UnmarshalJSON reads the flat document, refusing a field its kind does not
// take.
func (d *TaxProviderDocument) UnmarshalJSON(raw []byte) error {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	decoded, err := DecodeTaxProviderDocument(fields)
	if err != nil {
		return err
	}
	*d = decoded
	return nil
}

func decodeTaxProviders(tp *billing.TaxProviders, raw []byte) error {
	docs, err := decodeExternalProviderMap("tax_providers", "tax provider", taxproviders.RequireDescriptor, TaxProviderDocumentFields, raw)
	if err != nil {
		return err
	}
	out := make(billing.TaxProviders, len(docs))
	for key, d := range docs {
		out[key] = billing.TaxProviderDeclaration{
			Kind:        billing.TaxProviderKind(d.Kind),
			Environment: billing.Environment(d.Environment),
			Active:      d.Active,
			Archived:    d.Archived,
			Settings:    d.Settings,
			Secrets:     d.Secrets,
		}
	}
	*tp = out
	return nil
}

func decodeTaxProviderConfig(t *billing.TaxProviderDeclaration, raw []byte) error {
	d, err := decodeExternalProviderYAML("tax provider", taxproviders.RequireDescriptor, TaxProviderDocumentFields, raw)
	if err != nil {
		return err
	}
	*t = billing.TaxProviderDeclaration{
		Kind:        billing.TaxProviderKind(d.Kind),
		Environment: billing.Environment(d.Environment),
		Active:      d.Active,
		Archived:    d.Archived,
		Settings:    d.Settings,
		Secrets:     d.Secrets,
	}
	return nil
}

func encodeTaxProviderConfig(t billing.TaxProviderDeclaration) ([]byte, error) {
	return encodeExternalProviderYAML(providerkit.ProviderDocument{
		Kind:        string(t.Kind),
		Environment: string(t.Environment),
		Active:      t.Active,
		Archived:    t.Archived,
		Settings:    t.Settings,
		Secrets:     t.Secrets,
	})
}

// ShippingProviderDocument is an external shipping provider as its flat
// document spells it.
type ShippingProviderDocument providerkit.ProviderDocument

// ShippingProviderDocumentFields are the fields a shipping provider document of
// kind takes.
func ShippingProviderDocumentFields(kind string) []string {
	return externalProviderDocumentFields(shippingproviders.GetDescriptor, kind)
}

// DecodeShippingProviderDocument reads a flat shipping provider document,
// refusing any field its kind does not take.
func DecodeShippingProviderDocument(fields map[string]any) (ShippingProviderDocument, error) {
	d, err := decodeExternalProviderDocument("shipping provider", shippingproviders.RequireDescriptor, ShippingProviderDocumentFields, fields)
	return ShippingProviderDocument(d), err
}

// Fields is the flat shipping provider document's fields.
func (d ShippingProviderDocument) Fields() map[string]any {
	return providerkit.ProviderDocument(d).Fields()
}

// MarshalJSON writes the flat document.
func (d ShippingProviderDocument) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Fields())
}

// UnmarshalJSON reads the flat document, refusing a field its kind does not
// take.
func (d *ShippingProviderDocument) UnmarshalJSON(raw []byte) error {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	decoded, err := DecodeShippingProviderDocument(fields)
	if err != nil {
		return err
	}
	*d = decoded
	return nil
}

func decodeShippingProviders(sp *billing.ShippingProviders, raw []byte) error {
	docs, err := decodeExternalProviderMap("shipping_providers", "shipping provider", shippingproviders.RequireDescriptor, ShippingProviderDocumentFields, raw)
	if err != nil {
		return err
	}
	out := make(billing.ShippingProviders, len(docs))
	for key, d := range docs {
		out[key] = billing.ShippingProviderDeclaration{
			Kind:        billing.ShippingProviderKind(d.Kind),
			Environment: billing.Environment(d.Environment),
			Active:      d.Active,
			Archived:    d.Archived,
			Settings:    d.Settings,
			Secrets:     d.Secrets,
		}
	}
	*sp = out
	return nil
}

func decodeShippingProviderConfig(s *billing.ShippingProviderDeclaration, raw []byte) error {
	d, err := decodeExternalProviderYAML("shipping provider", shippingproviders.RequireDescriptor, ShippingProviderDocumentFields, raw)
	if err != nil {
		return err
	}
	*s = billing.ShippingProviderDeclaration{
		Kind:        billing.ShippingProviderKind(d.Kind),
		Environment: billing.Environment(d.Environment),
		Active:      d.Active,
		Archived:    d.Archived,
		Settings:    d.Settings,
		Secrets:     d.Secrets,
	}
	return nil
}

func encodeShippingProviderConfig(s billing.ShippingProviderDeclaration) ([]byte, error) {
	return encodeExternalProviderYAML(providerkit.ProviderDocument{
		Kind:        string(s.Kind),
		Environment: string(s.Environment),
		Active:      s.Active,
		Archived:    s.Archived,
		Settings:    s.Settings,
		Secrets:     s.Secrets,
	})
}

func externalProviderDocumentFields(get func(string) (providerkit.Descriptor, bool), kind string) []string {
	out := []string{"kind", "environment", "active", "archived"}
	if d, ok := get(kind); ok {
		out = append(out, d.SettingNames()...)
	}
	return append(out, "secrets")
}

func decodeExternalProviderDocument(domain string, require func(string) (providerkit.Descriptor, error), fieldsFn func(string) []string, fields map[string]any) (providerkit.ProviderDocument, error) {
	var d providerkit.ProviderDocument
	kind, err := documentString(fields, "kind")
	if err != nil {
		return d, err
	}
	desc, err := require(kind)
	if err != nil {
		return d, err
	}
	d.Kind = desc.Kind
	var unknown []string
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		_, setting := desc.Setting(key)
		switch {
		case key == "kind":
		case key == "environment":
			d.Environment, err = documentString(fields, key)
		case key == "active":
			d.Active, err = documentBool(key, value)
		case key == "archived":
			d.Archived, err = documentBool(key, value)
		case key == "secrets":
			d.Secrets, err = documentSecrets(value)
		case setting && key == strings.ToLower(key):
			if d.Settings == nil {
				d.Settings = map[string]any{}
			}
			d.Settings[key] = value
		default:
			unknown = append(unknown, strconv.Quote(key))
		}
		if err != nil {
			return d, err
		}
	}
	if len(unknown) > 0 {
		return d, fmt.Errorf("a %s %s has no %s (%s takes %s)", d.Kind, domain, strings.Join(unknown, ", "), d.Kind, strings.Join(fieldsFn(d.Kind), ", "))
	}
	return d, nil
}

func decodeExternalProviderMap(section, domain string, require func(string) (providerkit.Descriptor, error), fieldsFn func(string) []string, raw []byte) (map[string]providerkit.ProviderDocument, error) {
	var docs map[string]map[string]any
	if err := yaml.Unmarshal(raw, &docs); err != nil {
		return nil, err
	}
	out := make(map[string]providerkit.ProviderDocument, len(docs))
	for _, key := range slices.Sorted(maps.Keys(docs)) {
		d, err := decodeExternalProviderDocument(domain, require, fieldsFn, docs[key])
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", section, key, err)
		}
		out[key] = d
	}
	return out, nil
}

func decodeExternalProviderYAML(domain string, require func(string) (providerkit.Descriptor, error), fieldsFn func(string) []string, raw []byte) (providerkit.ProviderDocument, error) {
	var fields map[string]any
	if err := yaml.Unmarshal(raw, &fields); err != nil {
		return providerkit.ProviderDocument{}, err
	}
	return decodeExternalProviderDocument(domain, require, fieldsFn, fields)
}

func encodeExternalProviderYAML(d providerkit.ProviderDocument) ([]byte, error) {
	return yaml.Marshal(orderedFields(d.Fields(), "kind", "environment", "active", "archived"))
}

// orderedFields renders fields with first leading, the rest sorted and
// secrets last.
func orderedFields(fields map[string]any, first ...string) yaml.MapSlice {
	out := yaml.MapSlice{}
	for _, key := range first {
		if v, ok := fields[key]; ok {
			out = append(out, yaml.MapItem{Key: key, Value: v})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if slices.Contains(first, key) || key == "secrets" {
			continue
		}
		out = append(out, yaml.MapItem{Key: key, Value: fields[key]})
	}
	if v, ok := fields["secrets"]; ok {
		out = append(out, yaml.MapItem{Key: "secrets", Value: v})
	}
	return out
}

func documentString(fields map[string]any, key string) (string, error) {
	switch v := fields[key].(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	case int, int64, uint64, float64:
		return "", fmt.Errorf("%s must be a string: quote it (%s: \"%v\")", key, key, v)
	default:
		return "", fmt.Errorf("%s must be a string", key)
	}
}

func documentBool(key string, value any) (bool, error) {
	switch v := value.(type) {
	case nil:
		return false, nil
	case bool:
		return v, nil
	default:
		return false, fmt.Errorf("%s must be true or false", key)
	}
}

func documentSecrets(value any) (map[string]string, error) {
	if value == nil {
		return nil, nil
	}
	in, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("secrets must be a map of names to values")
	}
	out := make(map[string]string, len(in))
	for key, v := range in {
		switch s := v.(type) {
		case string:
			out[key] = s
		case nil:
		default:
			return nil, fmt.Errorf("secrets.%s must be a string", key)
		}
	}
	return out, nil
}

func documentRetiringSecrets(value any) ([]billing.RetiringSecret, error) {
	if value == nil {
		return nil, nil
	}
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("retiring_webhook_secrets must be a list of {value, expires_at} entries")
	}
	out := make([]billing.RetiringSecret, 0, len(list))
	for i, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("retiring_webhook_secrets[%d] must be an object with value and expires_at", i)
		}
		var val string
		var expires time.Time
		for _, k := range slices.Sorted(maps.Keys(entry)) {
			switch k {
			case "value":
				s, err := documentString(entry, "value")
				if err != nil {
					return nil, fmt.Errorf("retiring_webhook_secrets[%d].%w", i, err)
				}
				val = strings.TrimSpace(s)
			case "expires_at":
				switch raw := entry["expires_at"].(type) {
				case nil:
				case time.Time:
					if !raw.IsZero() {
						expires = raw.UTC().Truncate(time.Microsecond)
					}
				case string:
					raw = strings.TrimSpace(raw)
					if raw != "" {
						parsed, err := time.Parse(time.RFC3339, raw)
						if err != nil {
							return nil, fmt.Errorf("retiring_webhook_secrets[%d].expires_at must be RFC 3339", i)
						}
						expires = parsed.UTC().Truncate(time.Microsecond)
					}
				default:
					return nil, fmt.Errorf("retiring_webhook_secrets[%d].expires_at must be an RFC 3339 timestamp", i)
				}
			default:
				return nil, fmt.Errorf("retiring_webhook_secrets[%d] has unknown field %q (takes value, expires_at)", i, k)
			}
		}
		if val == "" && expires.IsZero() {
			continue
		}
		out = append(out, billing.RetiringSecret{Value: val, ExpiresAt: expires})
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func documentSecretRing(value any) (*secretset.Ring, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("webhook_secret_ring: %w", err)
	}
	var ring secretset.Ring
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ring); err != nil {
		return nil, fmt.Errorf("webhook_secret_ring: %w", err)
	}
	if ring.IsEmpty() {
		return nil, nil
	}
	return &ring, nil
}
