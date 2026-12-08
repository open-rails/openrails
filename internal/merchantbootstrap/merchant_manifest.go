package merchantbootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/configdocument"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/messages"
)

const DefaultMerchantConfigManifestPath = "/etc/openrails/merchants.yaml"

// Manifest is a merchant config manifest. M is its entry: the engine's
// declaration, or one embedding it with keys only its reader takes.
type Manifest[M any] struct {
	Version   int          `yaml:"version"`
	Merchants map[string]M `yaml:"merchants"`
	// Ignored are the fields the manifest declares and OpenRails does not
	// read, by merchant key ("" for the manifest's own): it loads without
	// them.
	Ignored map[string][]configdocument.Ignored `yaml:"-"`
}

// BillingConfig is the manifest as the engine reads it.
type BillingConfig = Manifest[billing.MerchantDocument]

// LoadManifestFile loads the merchant config manifest at path (LoadManifest).
func LoadManifestFile[M any](path string, check func(slug string, entry M) error) (*Manifest[M], error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("read merchant config manifest: no path given")
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied manifest path
	if err != nil {
		return nil, fmt.Errorf("read merchant config manifest %s: %w", path, err)
	}
	return LoadManifest(raw, check)
}

// LoadManifest parses a merchant config manifest; check vets each entry
// under its normalized slug. A field it does not take, a misplaced one
// included, is dropped and named in Ignored. The engine reads no env or files.
func LoadManifest[M any](raw []byte, check func(slug string, entry M) error) (*Manifest[M], error) {
	digests, err := entryDigests[M](raw)
	if err != nil {
		return nil, fmt.Errorf("load merchant config manifest: %w", err)
	}
	raw, ignored, err := stripManifest[M](raw)
	if err != nil {
		return nil, err
	}
	var manifest Manifest[M]
	if err := yaml.UnmarshalWithOptions(raw, &manifest, yaml.DisallowUnknownField()); err != nil {
		return nil, fmt.Errorf("load merchant config manifest: %w", err)
	}
	manifest.Ignored = ignored
	for key, entry := range manifest.Merchants {
		manifest.Merchants[key] = withSourceDigest(entry, digests[key])
	}
	if len(manifest.Merchants) == 0 {
		return nil, fmt.Errorf("merchant config manifest must declare at least one merchant")
	}
	if manifest.Version != BootstrapManifestVersion {
		return nil, fmt.Errorf("merchant bootstrap: manifest version must be %d", BootstrapManifestVersion)
	}
	for _, rawSlug := range slices.Sorted(maps.Keys(manifest.Merchants)) {
		slug := strings.ToLower(strings.TrimSpace(rawSlug))
		if slug == "" {
			return nil, fmt.Errorf("merchant key is required")
		}
		if err := check(slug, manifest.Merchants[rawSlug]); err != nil {
			return nil, err
		}
	}
	return &manifest, nil
}

// entryDigests are each entry's SourceDigest by merchant key: its merchant
// document as declared, as config.ParseMerchantDocument digests one, without
// the slug and the keys only M reads beside the document. A standalone server
// and an embedded host declaring one document report one fingerprint.
func entryDigests[M any](raw []byte) (map[string]string, error) {
	var tree map[string]any
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		return nil, err
	}
	merchants, _ := tree["merchants"].(map[string]any)
	beside := besideDocument(reflect.TypeFor[M]())
	out := make(map[string]string, len(merchants))
	for key, value := range merchants {
		entry, _ := value.(map[string]any)
		declared := map[string]any{}
		for k, v := range entry {
			if k != "slug" && !slices.Contains(beside, k) {
				declared[k] = v
			}
		}
		digest, err := config.DocumentDigest(declared)
		if err != nil {
			return nil, err
		}
		out[key] = digest
	}
	return out, nil
}

// besideDocument are the keys an entry of type t reads beside its embedded
// merchant document; none when t is the document.
func besideDocument(t reflect.Type) []string {
	doc := reflect.TypeFor[billing.MerchantDocument]()
	if t == doc || t.Kind() != reflect.Struct {
		return nil
	}
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous && f.Type == doc {
			continue
		}
		if name, _, _ := strings.Cut(f.Tag.Get("yaml"), ","); name != "" && name != "-" {
			out = append(out, name)
		}
	}
	return out
}

// withSourceDigest is entry with its merchant document's SourceDigest set.
func withSourceDigest[M any](entry M, digest string) M {
	if v := reflect.ValueOf(&entry).Elem(); v.Kind() == reflect.Struct {
		if f := v.FieldByName("SourceDigest"); f.IsValid() && f.Kind() == reflect.String && f.CanSet() {
			f.SetString(digest)
		}
	}
	return entry
}

// misplacedManifestKeys are manifest keys that belong elsewhere, with where.
var misplacedManifestKeys = map[string]string{
	"auth":        "belongs in the AuthKit bootstrap file (openrails push-auth-bootstrap)",
	"users":       "belongs in the AuthKit bootstrap file (openrails push-auth-bootstrap)",
	"groups":      "belongs in the AuthKit bootstrap file (openrails push-auth-bootstrap)",
	"roles":       "belongs in the AuthKit bootstrap file (openrails push-auth-bootstrap)",
	"permissions": "belongs in the AuthKit bootstrap file (openrails push-auth-bootstrap)",
	"catalogs":    "belongs in a catalog document (openrails catalog apply)",
	"products":    "belongs in a catalog document (openrails catalog apply)",
}

// stripManifest is raw without the fields OpenRails does not read, and those
// fields by merchant key ("" for the manifest's own); raw itself when there
// are none. A misplaced key names where it belongs, a retired one what
// replaced it; an entry's slug is its key, never a field.
func stripManifest[M any](raw []byte) ([]byte, map[string][]configdocument.Ignored, error) {
	var tree map[string]any
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		return nil, nil, fmt.Errorf("load merchant config manifest: %w", err)
	}
	if tree == nil {
		return raw, nil, nil
	}
	out := map[string][]configdocument.Ignored{}
	for _, key := range slices.Sorted(maps.Keys(tree)) {
		if key != "version" && key != "merchants" {
			delete(tree, key)
			out[""] = append(out[""], configdocument.Ignored{Path: key, Hint: misplacedManifestKeys[key]})
		}
	}
	merchants, _ := tree["merchants"].(map[string]any)
	w := configdocument.Walker{Tag: "yaml", Retired: config.RetiredMerchantKeys, Removed: config.RemovedMerchantKeys, Flat: config.DocumentKeys, Guarded: config.GuardedTypes}
	for _, key := range slices.Sorted(maps.Keys(merchants)) {
		var ignored []configdocument.Ignored
		if entry, ok := merchants[key].(map[string]any); ok {
			if _, named := entry["slug"]; named {
				delete(entry, "slug")
				ignored = append(ignored, configdocument.Ignored{Path: "slug", Hint: "the entry's key is its slug"})
			}
		}
		if ignored = append(ignored, w.Strip(merchants[key], reflect.TypeFor[M]())...); len(ignored) > 0 {
			out[key] = ignored
		}
		if entry, ok := merchants[key].(map[string]any); ok {
			if err := config.ReadMerchantAmounts(entry); err != nil {
				return nil, nil, fmt.Errorf("load merchant config manifest: merchants.%s.%w", key, err)
			}
		}
	}
	if len(out) == 0 {
		out = nil
	}
	clean, err := yaml.Marshal(tree)
	return clean, out, err
}

// IgnoredFields are a merchant's stale manifest fields as its configuration
// set names them, with why.
func IgnoredFields(key string, ignored []configdocument.Ignored) map[string]string {
	stale := configdocument.Stale(ignored)
	if len(stale) == 0 {
		return nil
	}
	out := make(map[string]string, len(stale))
	for _, field := range stale {
		out["merchants."+key+"."+field.Path] = field.Reason()
	}
	return out
}

// RefusedDocuments are the documents of a manifest entry a typo-like field
// refuses, with why: a PSP's or custodian's field refuses that document, a
// messages field the messages document, any other the merchant's.
func RefusedDocuments(ignored []configdocument.Ignored) map[string]string {
	out := map[string]string{}
	for _, field := range ignored {
		if !field.Refuses() {
			continue
		}
		doc := merchantdocs.MerchantDoc
		switch parts := strings.SplitN(field.Path, ".", 3); {
		case len(parts) == 3 && parts[0] == "psps":
			doc = merchantdocs.PSPDoc(strings.ToLower(strings.TrimSpace(parts[1])))
		case len(parts) == 3 && parts[0] == "custodians":
			doc = merchantdocs.CustodianDoc(strings.ToLower(strings.TrimSpace(parts[1])))
		case len(parts) == 3 && parts[0] == "tax_providers":
			doc = merchantdocs.TaxProviderDoc(strings.ToLower(strings.TrimSpace(parts[1])))
		case len(parts) == 3 && parts[0] == "shipping_providers":
			doc = merchantdocs.ShippingProviderDoc(strings.ToLower(strings.TrimSpace(parts[1])))
		case parts[0] == "messages":
			doc = merchantdocs.MessagesDoc
		}
		why := field.Path + ": " + field.Reason()
		if prior, ok := out[doc]; ok {
			why = prior + "; " + why
		}
		out[doc] = why
	}
	return out
}

// withoutRefused is mt without the documents refused names, and every
// document so refused: the merchant document takes its PSPs and custodians
// with it, as ScopeDeclaration does.
func withoutRefused(mt billing.MerchantDocument, refused map[string]string) (billing.MerchantDocument, map[string]string) {
	out := maps.Clone(refused)
	if len(out) == 0 {
		return mt, map[string]string{}
	}
	mt.PSPs, mt.CardVaults, mt.TaxProviders, mt.ShippingProviders = maps.Clone(mt.PSPs), maps.Clone(mt.CardVaults), maps.Clone(mt.TaxProviders), maps.Clone(mt.ShippingProviders)
	_, merchantRefused := out[merchantdocs.MerchantDoc]
	for key := range mt.PSPs {
		doc := merchantdocs.PSPDoc(strings.ToLower(strings.TrimSpace(key)))
		if _, ok := out[doc]; ok || merchantRefused {
			if !ok {
				out[doc] = "the merchant document is not served"
			}
			delete(mt.PSPs, key)
		}
	}
	for key := range mt.CardVaults {
		doc := merchantdocs.CustodianDoc(strings.ToLower(strings.TrimSpace(key)))
		if _, ok := out[doc]; ok || merchantRefused {
			if !ok {
				out[doc] = "the merchant document is not served"
			}
			delete(mt.CardVaults, key)
		}
	}
	for key := range mt.TaxProviders {
		doc := merchantdocs.TaxProviderDoc(strings.ToLower(strings.TrimSpace(key)))
		if _, ok := out[doc]; ok || merchantRefused {
			if !ok {
				out[doc] = "the merchant document is not served"
			}
			delete(mt.TaxProviders, key)
		}
	}
	for key := range mt.ShippingProviders {
		doc := merchantdocs.ShippingProviderDoc(strings.ToLower(strings.TrimSpace(key)))
		if _, ok := out[doc]; ok || merchantRefused {
			if !ok {
				out[doc] = "the merchant document is not served"
			}
			delete(mt.ShippingProviders, key)
		}
	}
	if _, ok := out[merchantdocs.MessagesDoc]; ok {
		mt.Messages = nil
	}
	return mt, out
}

// ProvisionMerchantParams provisions one declared merchant. Standalone
// calls it with the control plane's merchant already registered; embedded
// calls it with Insert, registering an ownerless merchant row.
type ProvisionMerchantParams struct {
	// MerchantID is the merchant the standalone control plane resolved; zero
	// finds it by slug.
	MerchantID billing.MerchantID
	Config     *billing.Config
	Database   *db.DB
	// Merchants is the merchants service over the configuration cache the
	// declaration fills (a file) or seeds (Vault).
	Merchants *merchants.Service
	Slug      string
	Merchant  billing.MerchantDocument
	// Ignored are the fields its manifest entry names and OpenRails does not
	// read: the configuration set notes the stale ones (IgnoredFields), and a
	// typo-like one refuses its document (RefusedDocuments).
	Ignored []configdocument.Ignored
	// Insert registers the merchant when it is missing.
	Insert bool
}

// ProvisionMerchant registers a declared merchant and, with a file as the
// source, puts its declaration in place: the declaration IS the
// configuration. A document it cannot serve is refused alone and named in
// refused, with why; the merchant serves the rest. With Vault as the source a
// declaration names only the merchant (its slug); Vault alone holds its
// configuration.
func ProvisionMerchant(ctx context.Context, req ProvisionMerchantParams) (_ *merchants.Merchant, refused map[string]string, _ error) {
	slug := billing.NormalizeMerchantSlug(req.Slug)
	mt := req.Merchant
	env, err := billing.NormalizeMerchantEnvironment(mt.Environment)
	if err != nil {
		return nil, nil, fmt.Errorf("merchant bootstrap: %q: %w", slug, err)
	}
	mt.Environment = env
	if err := config.RefuseDeclarationBesideVault(req.Config, slug, mt); err != nil {
		return nil, nil, err
	}
	if req.Database == nil || req.Merchants == nil || req.Merchants.Config() == nil {
		return nil, nil, fmt.Errorf("merchant provisioning requires the database and the merchant configuration")
	}
	directory := req.Merchants
	var tn *merchants.Merchant
	if !req.MerchantID.IsZero() {
		tn, err = directory.Get(ctx, req.MerchantID)
		if err == nil {
			tn.Slug = slug
			mt.Environment = tn.Environment
		}
	} else {
		tn, err = directory.GetBySlugAndEnvironment(ctx, slug, env)
	}
	switch {
	case errors.Is(err, billing.ErrMerchantNotFound) && req.MerchantID.IsZero() && req.Insert:
		id, err := db.RegisterUnboundMerchant(ctx, req.Database.Qx(ctx), db.RegisterUnboundMerchantOptions{Slug: slug, Environment: env})
		if err != nil {
			return nil, nil, err
		}
		if tn, err = directory.Get(ctx, id); err != nil {
			return nil, nil, err
		}
	case errors.Is(err, billing.ErrMerchantNotFound) && req.MerchantID.IsZero():
		return nil, nil, fmt.Errorf("merchant bootstrap: merchant %q is missing; rerun with --insert to create it", slug)
	case err != nil:
		return nil, nil, fmt.Errorf("merchant bootstrap: lookup %q: %w", slug, err)
	}
	if req.Insert && req.MerchantID.IsZero() && tn.PermissionGroupID != "" {
		return nil, nil, fmt.Errorf("merchant bootstrap: %q belongs to a control plane's permission group; a declaration does not adopt it", slug)
	}
	if refused, err = PutDeclaration(ctx, req, tn.ID, mt); err != nil {
		return nil, nil, fmt.Errorf("merchant bootstrap: configure %q: %w", slug, err)
	}
	return tn, refused, nil
}

// PutDeclaration puts a merchant's declared configuration in place when a
// file is the source and returns each document the merchant does not serve,
// with why: what its own checks refuse (ScopeDeclaration) and what the
// configuration's reconciliation rejects. One refused document never refuses the others. With Vault as the
// source there is nothing to put: a declaration naming configuration was
// refused before.
func PutDeclaration(ctx context.Context, req ProvisionMerchantParams, id billing.MerchantID, mt billing.MerchantDocument) (map[string]string, error) {
	cache := req.Merchants.Config()
	source, ok := cache.Source().(*merchantdocs.FileSource)
	if !ok {
		return nil, config.RefuseDeclarationBesideVault(req.Config, mt.Slug, mt)
	}
	mt, typos := withoutRefused(mt, RefusedDocuments(req.Ignored))
	mt, refused := ScopeDeclaration(req.Config, mt)
	maps.Copy(refused, typos)
	logIgnoredPreviousWebhookSecrets(ctx, req.Merchants.Log, mt)
	set := merchantdocs.Declared(id, mt, time.Now().UTC())
	if _, ok := refused[merchantdocs.MerchantDoc]; ok {
		set.Merchant, set.HasMerchant = merchantdocs.Doc[merchantdocs.Merchant]{}, false
	}
	if len(refused) > 0 {
		set.Rejected = refused
	}
	set.Ignored = IgnoredFields(cmp.Or(req.Slug, mt.Slug), req.Ignored)
	source.Put(id, set)
	set, err := cache.Reload(ctx, id)
	if err != nil {
		return nil, err
	}
	return set.Rejected, nil
}

// logIgnoredPreviousWebhookSecrets logs each served PSP that declares a previous webhook secret without a valid webhook_overlap_expires_at: the PSP serves and the previous secret is ignored.
func logIgnoredPreviousWebhookSecrets(ctx context.Context, logger *slog.Logger, mt billing.MerchantDocument) {
	for key, account := range mt.PSPs {
		for name, secret := range account.Secrets {
			previous := strings.ToLower(strings.TrimSpace(name))
			if slices.Contains(merchants.PreviousWebhookSecretKeys, previous) && strings.TrimSpace(secret) != "" {
				raw, _ := account.Settings[merchants.WebhookOverlapExpiresKey].(string)
				if _, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err != nil {
					logger.ErrorContext(ctx, fmt.Sprintf("psps.%s.webhook_overlap_expires_at (RFC 3339) is required with secrets.%s; the previous secret is ignored", key, previous))
				}
			}
		}
	}
}

// ScopeDeclaration is mt without what it cannot serve, and each document it
// refused, with why: a PSP whose declaration does not check refuses that PSP
// alone, and so does a messages document whose templates do not render. Settings that do not normalize, or a card custody the deployment
// cannot serve, refuse the merchant document and with it every PSP and
// custodian, which never serve without their merchant's settings.
func ScopeDeclaration(cfg *billing.Config, mt billing.MerchantDocument) (billing.MerchantDocument, map[string]string) {
	refused := map[string]string{}
	mt.PSPs, mt.CardVaults, mt.TaxProviders, mt.ShippingProviders = maps.Clone(mt.PSPs), maps.Clone(mt.CardVaults), maps.Clone(mt.TaxProviders), maps.Clone(mt.ShippingProviders)
	if mt.Messages != nil {
		if err := messages.Check(*mt.Messages); err != nil {
			refused[merchantdocs.MessagesDoc] = err.Error()
			mt.Messages = nil
		}
	}
	if err := validateMerchantDocument(mt); err != nil {
		refused[merchantdocs.MerchantDoc] = err.Error()
		for key := range mt.PSPs {
			refused[merchantdocs.PSPDoc(strings.ToLower(strings.TrimSpace(key)))] = "the merchant document is not served"
		}
		for key := range mt.CardVaults {
			refused[merchantdocs.CustodianDoc(strings.ToLower(strings.TrimSpace(key)))] = "the merchant document is not served"
		}
		for key := range mt.TaxProviders {
			refused[merchantdocs.TaxProviderDoc(strings.ToLower(strings.TrimSpace(key)))] = "the merchant document is not served"
		}
		for key := range mt.ShippingProviders {
			refused[merchantdocs.ShippingProviderDoc(strings.ToLower(strings.TrimSpace(key)))] = "the merchant document is not served"
		}
		mt.PSPs, mt.CardVaults, mt.TaxProviders, mt.ShippingProviders = nil, nil, nil, nil
		return mt, refused
	}
	merchantEnv, _ := billing.NormalizeMerchantEnvironment(mt.Environment)
	for key, account := range mt.PSPs {
		normalized, err := validatePSPDeclaration(key, account)
		if err == nil {
			err = config.ValidatePSPMerchantEnvironment(merchantEnv, string(normalized.Rail), string(normalized.Environment))
		}
		if err == nil {
			err = validatePSPCustody(cfg, mt, key)
		}
		if err != nil {
			refused[merchantdocs.PSPDoc(strings.ToLower(strings.TrimSpace(key)))] = err.Error()
			delete(mt.PSPs, key)
			continue
		}
		mt.PSPs[key] = normalized
	}
	return mt, refused
}

// Rejected is the error an operator command answers for documents a
// declaration does not serve.
func Rejected(why map[string]string) error { return rejected(why) }

func rejected(why map[string]string) error {
	paths := make([]string, 0, len(why))
	for path := range why {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	parts := make([]string, 0, len(paths))
	for _, path := range paths {
		parts = append(parts, path+": "+why[path])
	}
	return fmt.Errorf("declared configuration is not served: %s", strings.Join(parts, "; "))
}

func NormalizeManifestRail(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// ValidateMerchantDeclaration refuses a declaration any of whose documents
// ScopeDeclaration would refuse: an operator command applies all of it or
// nothing.
func ValidateMerchantDeclaration(cfg *billing.Config, mt billing.MerchantDocument) error {
	if _, refused := ScopeDeclaration(cfg, mt); len(refused) > 0 {
		if why, ok := refused[merchantdocs.MerchantDoc]; ok {
			return errors.New(why)
		}
		return rejected(refused)
	}
	if err := checkFallbackPSPs(mt); err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	return nil
}

// checkFallbackPSPs refuses checkout.fallbacks naming a PSP mt does not
// declare. The configuration's reconciliation checks it again on every load.
func checkFallbackPSPs(mt billing.MerchantDocument) error {
	if mt.Checkout == nil {
		return nil
	}
	return merchantconfig.CheckCheckoutFallbackPSPs(mt.Checkout.Fallbacks, slices.Collect(maps.Keys(mt.PSPs)))
}

// validateMerchantDocument checks the merchant document a declaration names
// before it is served.
func validateMerchantDocument(mt billing.MerchantDocument) error {
	if _, err := billing.NormalizeMerchantEnvironment(mt.Environment); err != nil {
		return err
	}
	if _, err := merchantconfig.Normalize(mt.DisplayName, mt.MerchantSettings); err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	return nil
}

// validatePSPCustody refuses a declared PSP storing its cards in a hosted
// vault the deployment does not have or cannot reach its rail from.
func validatePSPCustody(cfg *billing.Config, mt billing.MerchantDocument, key string) error {
	var vault *billing.CardVaultConfig
	if cfg != nil && cfg.CardVault != (billing.CardVaultConfig{}) {
		vault = &cfg.CardVault
	}
	declared := merchantdocs.Declared(billing.MerchantID{}, billing.MerchantDocument{PSPs: billing.PSPs{key: mt.PSPs[key]}}, time.Time{})
	return merchants.PlatformCustodyRefusal(vault, declared.PSPs)
}

// validatePSPDeclaration checks one declared PSP and returns it in its
// declared environment: its rail, fields and environment, a CCBill account's
// FlexForm salt and a Stripe publishable key's environment.
func validatePSPDeclaration(key string, account billing.PSPConfig) (billing.PSPConfig, error) {
	account, err := config.NormalizePSPDeclaration(key, account)
	if err != nil {
		return account, err
	}
	rail := NormalizeManifestRail(string(account.Rail))
	// A CCBill account with inline credentials must sign its FlexForm links.
	if rail == string(models.RailCCBill) && len(account.Secrets) > 0 && strings.TrimSpace(account.Secrets["salt"]) == "" {
		return account, fmt.Errorf("psps.%s.secrets.salt is required", key)
	}
	if rail == string(models.RailStripe) {
		if raw, ok := account.Settings["publishable_key"]; ok {
			value, _ := raw.(string)
			if err := config.ValidateStripePublishableKeyEnvironment(string(account.Environment), value); err != nil {
				return account, fmt.Errorf("psps.%s.publishable_key: %w", key, err)
			}
		}
	}
	return account, nil
}
