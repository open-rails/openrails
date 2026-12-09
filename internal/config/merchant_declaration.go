package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/internal/disputerules"

	"github.com/goccy/go-yaml"
	"github.com/google/uuid"

	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/helpers/notify/webhook"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/configdocument"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// NormalizePSPDeclaration refuses a declared PSP whose fields, keys or
// environment its rail does not take, and returns it in its declared
// environment (the rail's real-money one when omitted).
func NormalizePSPDeclaration(psp string, p billing.PSPConfig) (billing.PSPConfig, error) {
	if err := ValidatePSPKeys(psp, p); err != nil {
		return p, err
	}
	if err := ValidatePSPFields(psp, string(p.Rail), map[string]bool{"card_vault": strings.TrimSpace(p.CardVault) != ""}); err != nil {
		return p, err
	}
	if err := ValidatePSPAccount(psp, string(p.Rail), p.AccountID); err != nil {
		return p, err
	}
	environment, err := ResolvePSPEnvironment(psp, string(p.Rail), string(p.Environment))
	if err != nil {
		return p, err
	}
	p.Environment = billing.Environment(environment)
	if rpcURL := strings.TrimSpace(p.Secrets[SolanaSecretRPCURL]); p.Rail == billing.Rail(models.RailSolana) && rpcURL != "" {
		if err := ValidateSolanaRPCURL(environment, rpcURL); err != nil {
			return p, fmt.Errorf("psps.%s.%w", psp, err)
		}
	}
	return p, nil
}

// ValidatePSPFields refuses a PSP field its rail does not take: present names
// each field the PSP sets.
func ValidatePSPFields(psp, rail string, present map[string]bool) error {
	rail = strings.ToLower(strings.TrimSpace(rail))
	takes := rails.Fields(models.Rail(rail))
	for _, field := range slices.Sorted(maps.Keys(present)) {
		if present[field] && !slices.Contains(takes, field) {
			return fmt.Errorf("psps.%s.%s: a %s PSP has no %s (%s takes %s)", psp, field, rail, field, rail, strings.Join(PSPDocumentFields(models.Rail(rail)), ", "))
		}
	}
	return nil
}

// ValidatePSPKeys refuses a rail that does not exist and a settings or
// secrets key the rail does not take, naming the PSP and the keys it does: a
// misspelled key would otherwise be stored inert. Secret keys match as the
// secret store reads them (case and surrounding space ignored), settings
// exactly.
func ValidatePSPKeys(psp string, p billing.PSPConfig) error {
	d, ok := rails.Lookup(models.Rail(p.Rail))
	if !ok {
		all := rails.All()
		names := make([]string, 0, len(all))
		for _, r := range all {
			names = append(names, string(r.Rail))
		}
		slices.Sort(names)
		if strings.TrimSpace(string(p.Rail)) == "" {
			return fmt.Errorf("psps.%s.rail is required (%s)", psp, strings.Join(names, ", "))
		}
		return fmt.Errorf("psps.%s.rail: unknown rail %q (%s)", psp, p.Rail, strings.Join(names, ", "))
	}
	var unknown []string
	for _, key := range slices.Sorted(maps.Keys(p.Settings)) {
		switch key {
		case "client_subacc":
			return fmt.Errorf("psps.%s.client_subacc was removed; CCBill PSPs are now one per client_accnum with subaccounts and default_subaccount", psp)
		case "datalink_account_level":
			return fmt.Errorf("psps.%s.datalink_account_level was removed; CCBill DataLink now always uses an account-level (All subaccounts) user", psp)
		}
		if !slices.Contains(d.SettingKeys, key) {
			unknown = append(unknown, strconv.Quote(key))
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("psps.%s: a %s PSP has no %s (%s takes %s)", psp, d.Rail, strings.Join(unknown, ", "), d.Rail, strings.Join(PSPDocumentFields(d.Rail), ", "))
	}
	if limit, ok := p.Settings["dispute_ratio_limit"]; ok {
		if _, err := disputerules.ParseRatioLimit(limit); err != nil {
			return fmt.Errorf("psps.%s: %w", psp, err)
		}
	}
	if raw, ok := p.Settings[RequireWebhookTokenKey]; ok && raw != "" {
		if _, isBool := raw.(bool); !isBool {
			return fmt.Errorf("psps.%s.settings.%s must be true or false", psp, RequireWebhookTokenKey)
		}
	}
	var ccbillSubaccounts []string
	if d.Rail == models.RailCCBill {
		var err error
		ccbillSubaccounts, _, err = CCBillSubaccounts(p.Settings)
		if err != nil {
			return fmt.Errorf("psps.%s: %w", psp, err)
		}
	}
	for name, value := range p.Secrets {
		value = strings.TrimSpace(value)
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "webhook_token_previous" || key == "webhook_signing_secret_previous" {
			return fmt.Errorf("psps.%s.secrets.%s was removed; declare rotated-out secrets under retiring_webhook_secrets", psp, key)
		}
		if d.Rail == models.RailCCBill {
			if key == "salt" {
				return fmt.Errorf("psps.%s.secrets.salt was removed; declare per-subaccount salts as secrets.salt.<subaccount>", psp)
			}
			if strings.HasPrefix(key, "salt.") {
				subacc, ok := rails.ParseCCBillSubaccountSaltKey(key)
				if !ok {
					return fmt.Errorf("psps.%s.secrets.%s: CCBill subaccount must be digits only", psp, key)
				}
				if !slices.Contains(ccbillSubaccounts, subacc) {
					return fmt.Errorf("psps.%s.secrets.%s names subaccount %q which is not in subaccounts (%s)", psp, key, subacc, strings.Join(ccbillSubaccounts, ", "))
				}
			}
			if value != "" && key == "webhook_token" {
				if err := rails.ValidateCCBillWebhookToken(value); err != nil {
					return fmt.Errorf("psps.%s.secrets.%s %w", psp, key, err)
				}
			}
		}
	}
	if len(p.RetiringWebhookSecrets) > 0 {
		if d.WebhookSecretKey == "" {
			return fmt.Errorf("psps.%s: a %s PSP has no retiring_webhook_secrets", psp, d.Rail)
		}
		for i, r := range p.RetiringWebhookSecrets {
			val := strings.TrimSpace(r.Value)
			if val == "" {
				return fmt.Errorf("psps.%s.retiring_webhook_secrets[%d].value is required", psp, i)
			}
			if r.ExpiresAt.IsZero() {
				return fmt.Errorf("psps.%s.retiring_webhook_secrets[%d].expires_at (RFC 3339) is required", psp, i)
			}
			if d.ValidateCredential != nil {
				if err := d.ValidateCredential(d.WebhookSecretKey, val); err != nil {
					return fmt.Errorf("psps.%s.retiring_webhook_secrets[%d].value %w", psp, i, err)
				}
			}
		}
	}
	secrets := make([]string, 0, len(d.CredentialKeys))
	for _, k := range d.CredentialKeys {
		secrets = append(secrets, k.Name)
	}
	unknown = nil
	for _, key := range slices.Sorted(maps.Keys(p.Secrets)) {
		norm := strings.ToLower(strings.TrimSpace(key))
		if d.Rail == models.RailCCBill {
			if _, ok := rails.ParseCCBillSubaccountSaltKey(norm); ok {
				continue
			}
		}
		if !slices.Contains(secrets, norm) {
			unknown = append(unknown, strconv.Quote(key))
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	field, takes := "field", "no secrets"
	if len(unknown) > 1 {
		field = "fields"
	}
	if len(secrets) > 0 {
		allowed := slices.Sorted(slices.Values(secrets))
		if d.Rail == models.RailCCBill {
			allowed = append(allowed, "salt.<subaccount>")
		}
		takes = strings.Join(allowed, ", ")
	}
	return fmt.Errorf("psps.%s.secrets: unknown %s %s (%s takes %s)", psp, field, strings.Join(unknown, ", "), d.Rail, takes)
}

// RequireWebhookTokenKey is the CCBill PSP setting that, false, still admits
// a delivery to the tokenless webhook URL; unset or "" is true.
const RequireWebhookTokenKey = "require_webhook_token"

// CCBillSubaccountsKey is the CCBill PSP setting listing the subaccount numbers
// managed under client_accnum.
const CCBillSubaccountsKey = "subaccounts"

// CCBillDefaultSubaccountKey is the CCBill PSP setting naming the subaccount
// used for new FlexForm checkouts.
const CCBillDefaultSubaccountKey = "default_subaccount"

// documentRetired are the keys a merchant document no longer takes, or never
// held, with what replaced them or where they belong.
var documentRetired = func() map[string]string {
	out := maps.Clone(RetiredMerchantKeys)
	out["issuer"] = "belongs in the host's code (MerchantDeclaration.Issuer)"
	return out
}()

// ParseMerchantDocument parses one merchant YAML or JSON document, which names
// its merchant with a required slug. Duplicate fields, multiple documents,
// anchors, aliases, merge keys and tags are refused. A stale or retired field
// is dropped and named in ignored ("path: why") for the host to log. A field
// that nearly spells a key at its level, or whose drop would empty a
// psp_routing rule's match, refuses the document, so a typo fails loudly
// instead of declaring a merchant with no PSPs.
func ParseMerchantDocument(raw []byte) (_ billing.MerchantDocument, ignored []string, _ error) {
	body, err := configdocument.YAMLToJSON(raw, billing.MaxMerchantConfigurationBytes)
	if err != nil {
		return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
	}
	if err := configdocument.GuardJSON(body, billing.MaxMerchantConfigurationBytes); err != nil {
		return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
	}
	var tree map[string]any
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
	}
	// As declared, before this build strips or decodes it; the slug is the
	// document's key.
	declared := maps.Clone(tree)
	delete(declared, "slug")
	digest, err := DocumentDigest(declared)
	if err != nil {
		return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
	}
	if tree != nil {
		w := configdocument.Walker{Tag: "yaml", Retired: documentRetired, Removed: RemovedMerchantKeys, Flat: DocumentKeys, Guarded: GuardedTypes}
		fields := w.Strip(tree, reflect.TypeFor[billing.MerchantDocument]())
		if err := configdocument.Refusal(fields); err != nil {
			return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
		}
		for _, field := range fields {
			ignored = append(ignored, field.Path+": "+field.Reason())
		}
		if err := ReadMerchantAmounts(tree); err != nil {
			return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
		}
		clean, err := yaml.Marshal(tree)
		if err != nil {
			return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
		}
		raw = clean
	}
	var m billing.MerchantDocument
	if err := yaml.UnmarshalWithOptions(raw, &m, yaml.DisallowUnknownField()); err != nil {
		return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
	}
	if strings.TrimSpace(m.Slug) == "" {
		return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: slug is required")
	}
	if err := billing.ValidateMerchantSlug(m.Slug); err != nil {
		return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
	}
	for _, key := range slices.Sorted(maps.Keys(m.PSPs)) {
		p, err := NormalizePSPDeclaration(key, m.PSPs[key])
		if err != nil {
			return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
		}
		m.PSPs[key] = p
	}
	if err := ValidateNotifications(m.Notifications); err != nil {
		return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
	}
	if err := ValidateEventNotices(m.EventNotices); err != nil {
		return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: %w", err)
	}
	if m.Tax != nil {
		mode := billing.TaxMode(strings.ToLower(strings.TrimSpace(string(m.Tax.Mode))))
		if mode == "manual" {
			return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: tax.mode %q was retired; OpenRails no longer supports built-in manual tax rates — configure %q or %q with an external tax provider", mode, billing.TaxModeNone, billing.TaxModeExternal)
		}
		if mode != "" && !mode.Valid() {
			return billing.MerchantDocument{}, nil, fmt.Errorf("parse merchant document: tax.mode must be %q or %q", billing.TaxModeNone, billing.TaxModeExternal)
		}
	}
	m.Slug = billing.NormalizeMerchantSlug(m.Slug)
	m.SourceDigest = digest
	return m, ignored, nil
}

// DocumentDigest is a SHA-256 of a decoded document's canonical JSON: its
// mappings' keys sorted, so equal documents digest alike whatever their
// order or which build reads them.
func DocumentDigest(tree any) (string, error) {
	raw, err := json.Marshal(canonical(tree))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// canonical turns every mapping into one keyed by strings, which JSON sorts.
func canonical(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = canonical(e)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[fmt.Sprint(k)] = canonical(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = canonical(e)
		}
		return out
	}
	return v
}

// ConfigurationFields names what m sets beyond its merchant's slug: what
// Vault holds when it is the source.
func ConfigurationFields(m billing.MerchantDocument) []string {
	var out []string
	if strings.TrimSpace(m.DisplayName) != "" {
		out = append(out, "display_name")
	}
	if len(m.PSPs) > 0 {
		out = append(out, "psps")
	}
	if len(m.CardVaults) > 0 {
		out = append(out, "card_vaults")
	}
	if len(m.TaxProviders) > 0 {
		out = append(out, "tax_providers")
	}
	if len(m.ShippingProviders) > 0 {
		out = append(out, "shipping_providers")
	}
	settings := reflect.ValueOf(m.MerchantSettings)
	for i := range settings.NumField() {
		if !settings.Field(i).IsZero() {
			name, _, _ := strings.Cut(settings.Type().Field(i).Tag.Get("json"), ",")
			out = append(out, name)
		}
	}
	if m.Notifications != nil {
		out = append(out, "notifications")
	}
	if m.EventNotices != nil {
		out = append(out, "event_notices")
	}
	return out
}

// ErrDeclarationBesideVault refuses a file declaring merchant configuration
// while Vault holds it.
var ErrDeclarationBesideVault = errors.New("Vault holds merchant configuration (vault.kv_mount); a merchant declaration names only its slug")

// RefuseDeclarationBesideVault refuses m when Vault is the source and m
// declares configuration, naming its fields.
func RefuseDeclarationBesideVault(cfg *billing.Config, slug string, m billing.MerchantDocument) error {
	if MerchantConfigKVMount(cfg) == "" {
		return nil
	}
	if fields := ConfigurationFields(m); len(fields) > 0 {
		return fmt.Errorf("merchant %q declares %s: %w", slug, strings.Join(fields, ", "), ErrDeclarationBesideVault)
	}
	return nil
}

// ValidateIssuers refuses a declaration set whose issuers do not pick one
// merchant each: a tenant that is not a canonical UUID or names no Issuer,
// one issuer and tenant two merchants name, or an issuer several merchants
// declare where one names no Tenants (it would take every tenant's users).
// It reads every entry, so one refused for another reason never leaves its
// tenants' users to another merchant.
func ValidateIssuers(merchants []billing.MerchantDeclaration) error {
	name := func(i int) string {
		if slug := billing.NormalizeMerchantSlug(merchants[i].Slug); slug != "" {
			return "merchants." + slug
		}
		return fmt.Sprintf("merchants[%d]", i)
	}
	byIssuer := map[string][]int{}
	everyTenant := map[string]int{}
	byTenant := map[[2]string]int{}
	for i, m := range merchants {
		issuer, tenants := issuerKey(m.Issuer), declaredTenants(m.Tenants)
		for _, tenant := range tenants {
			if issuer == "" {
				return fmt.Errorf("openrails: %s names tenant %q without an issuer", name(i), tenant)
			}
			if id, err := uuid.Parse(tenant); err != nil || id == uuid.Nil || id.String() != tenant {
				return fmt.Errorf("openrails: %s: tenant %q is not a canonical UUID", name(i), tenant)
			}
			if other, taken := byTenant[[2]string{issuer, tenant}]; taken {
				return fmt.Errorf("openrails: %s and %s both name tenant %s of issuer %q", name(other), name(i), tenant, issuer)
			}
			byTenant[[2]string{issuer, tenant}] = i
		}
		if issuer == "" {
			continue
		}
		byIssuer[issuer] = append(byIssuer[issuer], i)
		if len(tenants) == 0 {
			everyTenant[issuer] = i
		}
	}
	for _, issuer := range slices.Sorted(maps.Keys(everyTenant)) {
		if all := byIssuer[issuer]; len(all) > 1 {
			names := make([]string, len(all))
			for k, i := range all {
				names[k] = name(i)
			}
			return fmt.Errorf("openrails: %s declare issuer %q and %s names no tenants, so it would take every tenant's users: merchants sharing an issuer each name their own", strings.Join(names, ", "), issuer, name(everyTenant[issuer]))
		}
	}
	return nil
}

// declaredTenants are tenants trimmed, sorted and each once.
func declaredTenants(tenants []string) []string {
	out := make([]string, 0, len(tenants))
	for _, t := range tenants {
		out = append(out, strings.TrimSpace(t))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// DeclaredMerchants is cfg.Merchants in slug order, after the checks that
// need no database and ValidateIssuers. One entry's mistake refuses that
// entry alone, reported in refused: a slug that is not one refuses the
// merchant, and a slug declared twice refuses every entry declaring it; an
// Issuer that is not an absolute https URL (http on a loopback host) is bound
// to no merchant. Each PSP is checked as its merchant is provisioned.
func DeclaredMerchants(cfg *billing.Config) (out []billing.MerchantDeclaration, refused []Degradation) {
	type key struct {
		slug string
		env  billing.MerchantEnvironment
	}
	byKey := map[key][]int{}
	for i, m := range cfg.Merchants {
		if err := billing.ValidateMerchantSlug(m.Slug); err != nil {
			refused = append(refused, Degradation{Field: fmt.Sprintf("merchants[%d]", i), Err: fmt.Errorf("%w; the merchant is not provisioned", err)})
			continue
		}
		env, err := billing.NormalizeMerchantEnvironment(m.Environment)
		if err != nil {
			refused = append(refused, Degradation{Field: fmt.Sprintf("merchants[%d].environment", i), Err: fmt.Errorf("%w; the merchant is not provisioned", err)})
			continue
		}
		slug := billing.NormalizeMerchantSlug(m.Slug)
		k := key{slug: slug, env: env}
		byKey[k] = append(byKey[k], i)
	}
	keys := slices.SortedFunc(maps.Keys(byKey), func(a, b key) int {
		if c := strings.Compare(a.slug, b.slug); c != 0 {
			return c
		}
		return strings.Compare(string(a.env), string(b.env))
	})
	for _, k := range keys {
		if entries := byKey[k]; len(entries) > 1 {
			names := make([]string, len(entries))
			for j, i := range entries {
				names[j] = strconv.Itoa(i)
			}
			field := "merchants." + k.slug
			refused = append(refused, Degradation{Field: field, Err: fmt.Errorf("declared by merchants[%s]: a slug names one merchant, so none is provisioned", strings.Join(names, "], merchants["))})
			continue
		}
		m := cfg.Merchants[byKey[k][0]]
		m.Slug = k.slug
		m.Environment = k.env
		m.Issuer, m.Tenants = strings.TrimSpace(m.Issuer), declaredTenants(m.Tenants)
		if m.Issuer != "" {
			if err := validateIssuer(m.Issuer); err != nil {
				refused = append(refused, Degradation{Field: "merchants." + k.slug + ".issuer", Err: fmt.Errorf("%w; no credential is bound to the merchant by issuer", err)})
				m.Issuer, m.Tenants = "", nil
			}
		}
		// A PSP's omitted environment is its rail's real-money one. One that
		// does not check is refused alone as its merchant is provisioned.
		if m.PSPs != nil {
			psps := make(map[string]billing.PSPConfig, len(m.PSPs))
			for _, psp := range slices.Sorted(maps.Keys(m.PSPs)) {
				p := m.PSPs[psp]
				if normalized, err := NormalizePSPDeclaration(psp, p); err == nil {
					p = normalized
				}
				psps[psp] = p
			}
			m.PSPs = psps
		}
		out = append(out, m)
	}
	return out, refused
}

// ValidateNotifications checks a merchant's notice endpoints: the default
// and each issuer's, an https URL (http on a loopback host) whose host is no
// private, link-local or metadata address (EndpointPolicy), a producer name the receiving
// inbox takes when one is named and a signing secret Standard Webhooks
// takes; issuers named once each; operators that are inbox user IDs. Nil is
// none.
func ValidateNotifications(n *billing.NotificationsConfig) error {
	if n == nil {
		return nil
	}
	if n.URL != "" {
		if err := validateNotificationEndpoint("notifications", n.URL, n.Producer, n.Secrets.SigningSecret); err != nil {
			return err
		}
	} else if n.Producer != "" || n.Secrets.SigningSecret != "" {
		return errors.New("notifications: a producer or signing secret names no url")
	}
	seen := map[string]bool{}
	for i, e := range n.Issuers {
		field := fmt.Sprintf("notifications.issuers[%d]", i)
		if err := validateIssuer(e.Issuer); err != nil {
			return fmt.Errorf("%s.issuer: %w", field, err)
		}
		if seen[e.Issuer] {
			return fmt.Errorf("%s.issuer: %q is named twice", field, e.Issuer)
		}
		seen[e.Issuer] = true
		if err := validateNotificationEndpoint(field, e.URL, e.Producer, e.Secrets.SigningSecret); err != nil {
			return err
		}
	}
	for _, op := range n.Operators {
		if _, err := notify.CanonicalID(op); err != nil {
			return fmt.Errorf("notifications.operators %q: an inbox user ID (a UUID)", op)
		}
	}
	return nil
}

func validateNotificationEndpoint(field, endpoint, producer, secret string) error {
	if err := validateIssuer(endpoint); err != nil {
		return fmt.Errorf("%s.url: %w", field, err)
	}
	if err := EndpointPolicy.ValidateURL(endpoint); err != nil {
		return fmt.Errorf("%s.url: %w", field, err)
	}
	if producer != "" && !webhook.ValidProducerName(producer) {
		return fmt.Errorf("%s.producer %q: 1-64 of a-z, 0-9, '-' and '_', starting with a letter", field, producer)
	}
	if _, err := webhook.ParseSecret(secret); err != nil {
		return fmt.Errorf("%s.secrets.signing_secret: %w", field, err)
	}
	return nil
}

// EndpointPolicy is what a notice endpoint may reach: a public address, or
// loopback for a receiver on the same host, as http is allowed there.
var EndpointPolicy = httpx.Policy{Allow: func(ip net.IP) bool { return ip.IsLoopback() }}

// ValidateEventNotices checks a merchant's event notice destination: an https
// URL (http on a loopback host) whose host is no private, link-local or
// metadata address (EndpointPolicy), and a signing secret Standard Webhooks
// takes.
// Nil is none.
func ValidateEventNotices(n *billing.EventNoticesConfig) error {
	if n == nil {
		return nil
	}
	if err := validateIssuer(n.URL); err != nil {
		return fmt.Errorf("event_notices.url: %w", err)
	}
	if err := EndpointPolicy.ValidateURL(n.URL); err != nil {
		return fmt.Errorf("event_notices.url: %w", err)
	}
	if _, err := webhook.ParseSecret(n.Secrets.SigningSecret); err != nil {
		return fmt.Errorf("event_notices.secrets.signing_secret: %w", err)
	}
	return nil
}

// issuerKey is the form ValidateIssuers compares issuers in, so spellings a
// token could match either way (host case, a trailing slash) collide.
func issuerKey(issuer string) string {
	issuer = strings.TrimSpace(issuer)
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return issuer
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.EscapedPath(), "/")
}

// validateIssuer accepts an issuer identifier as tokens carry it (RFC 8414
// §2): an absolute https URL without query or fragment, or http on a
// loopback host.
func validateIssuer(issuer string) error {
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(issuer, "#") {
		return fmt.Errorf("%q is not an absolute URL without query or fragment", issuer)
	}
	host := u.Hostname()
	loopback := host == "localhost" || net.ParseIP(host).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return fmt.Errorf("%q must be https (http only on a loopback host)", issuer)
	}
	return nil
}
