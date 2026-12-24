package merchantdocs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"reflect"
	"sort"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/configdocument"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/logx"
)

// VaultSource keeps each merchant's configuration under
// <prefix>/merchants/<merchant_id>/: the merchant document at merchant, the
// messages document at messages, a PSP at psps/<key>, a custodian at
// custodians/<key>.
type VaultSource struct {
	kv     *vault.KVv2Adapter
	prefix string
	Log    *slog.Logger
}

// NewVaultSource keeps configuration in kv under prefix ("" is the default
// vault.scope_prefix).
func NewVaultSource(logger *slog.Logger, kv *vault.KVv2Adapter, prefix string) (*VaultSource, error) {
	if kv == nil {
		return nil, fmt.Errorf("merchantdocs: Vault source needs a KV client")
	}
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		prefix = billing.DefaultConfig().Vault.ScopePrefix
	}
	if path.Clean(prefix) != prefix || strings.Contains(prefix, "..") {
		return nil, fmt.Errorf("merchantdocs: invalid Vault path prefix %q", prefix)
	}
	return &VaultSource{kv: kv, prefix: prefix, Log: logger}, nil
}

// Prefix is where the source keeps documents under the KV mount.
func (v *VaultSource) Prefix() string { return v.prefix }

// MerchantPath is the merchant's subtree under the mount.
func (v *VaultSource) MerchantPath(id billing.MerchantID) string {
	return v.prefix + "/merchants/" + id.UUID().String()
}

func (v *VaultSource) Writable() bool { return true }

func (v *VaultSource) Load(ctx context.Context, id billing.MerchantID) (Set, error) {
	if id.IsZero() {
		return Set{}, fmt.Errorf("merchantdocs: a merchant is required")
	}
	set := Set{}.Clone()
	set.Rejected, set.RefusedRevisions, set.Ignored = map[string]string{}, map[string]int64{}, map[string]string{}
	base := v.MerchantPath(id) + "/"
	doc, err := v.kv.ReadDocument(ctx, base+merchantDoc)
	if err != nil {
		return Set{}, unavailable(err)
	}
	if doc.Found {
		var m Merchant
		data, err := readMerchantAmounts(doc.Data)
		if err == nil {
			err = set.decode(merchantDoc, merchantWalker, data, &m)
		}
		if err != nil {
			set.Rejected[merchantDoc] = err.Error()
			set.RefusedRevisions[merchantDoc] = doc.Version
		} else {
			set.Merchant, set.HasMerchant = Doc[Merchant]{Value: m, Revision: doc.Version, UpdatedAt: doc.Updated}, true
		}
	}
	doc, err = v.kv.ReadDocument(ctx, base+messagesDoc)
	if err != nil {
		return Set{}, unavailable(err)
	}
	if doc.Found {
		var m billing.MessageSettings
		if err := set.decode(messagesDoc, documentWalker, doc.Data, &m); err != nil {
			set.Rejected[messagesDoc] = err.Error()
			set.RefusedRevisions[messagesDoc] = doc.Version
		} else {
			set.Messages, set.HasMessages = Doc[billing.MessageSettings]{Value: m, Revision: doc.Version, UpdatedAt: doc.Updated}, true
		}
	}
	keys, err := v.keys(ctx, base+pspDir)
	if err != nil {
		return Set{}, err
	}
	for _, key := range keys {
		doc, err := v.kv.ReadDocument(ctx, base+pspDir+key)
		if err != nil {
			return Set{}, unavailable(err)
		}
		if !doc.Found {
			continue
		}
		var p PSP
		if err := set.decode(pspDir+key, documentWalker, doc.Data, &p); err != nil {
			set.Rejected[pspDir+key] = err.Error()
			set.RefusedRevisions[pspDir+key] = doc.Version
			continue
		}
		p.Environment = DefaultEnvironment(p.Rail, p.Environment)
		set.PSPs[key] = Doc[PSP]{Value: p, Revision: doc.Version, UpdatedAt: doc.Updated}
	}
	keys, err = v.keys(ctx, base+custodianDir)
	if err != nil {
		return Set{}, err
	}
	for _, key := range keys {
		doc, err := v.kv.ReadDocument(ctx, base+custodianDir+key)
		if err != nil {
			return Set{}, unavailable(err)
		}
		if !doc.Found {
			continue
		}
		var c Custodian
		if err := set.decode(custodianDir+key, documentWalker, doc.Data, &c); err != nil {
			set.Rejected[custodianDir+key] = err.Error()
			set.RefusedRevisions[custodianDir+key] = doc.Version
			continue
		}
		set.Custodians[key] = Doc[Custodian]{Value: c, Revision: doc.Version, UpdatedAt: doc.Updated}
	}
	keys, err = v.keys(ctx, base+taxProviderDir)
	if err != nil {
		return Set{}, err
	}
	for _, key := range keys {
		doc, err := v.kv.ReadDocument(ctx, base+taxProviderDir+key)
		if err != nil {
			return Set{}, unavailable(err)
		}
		if !doc.Found {
			continue
		}
		var tp TaxProvider
		if err := set.decode(taxProviderDir+key, documentWalker, doc.Data, &tp); err != nil {
			set.Rejected[taxProviderDir+key] = err.Error()
			set.RefusedRevisions[taxProviderDir+key] = doc.Version
			continue
		}
		set.TaxProviders[key] = Doc[TaxProvider]{Value: tp, Revision: doc.Version, UpdatedAt: doc.Updated}
	}
	keys, err = v.keys(ctx, base+shippingProviderDir)
	if err != nil {
		return Set{}, err
	}
	for _, key := range keys {
		doc, err := v.kv.ReadDocument(ctx, base+shippingProviderDir+key)
		if err != nil {
			return Set{}, unavailable(err)
		}
		if !doc.Found {
			continue
		}
		var sp ShippingProvider
		if err := set.decode(shippingProviderDir+key, documentWalker, doc.Data, &sp); err != nil {
			set.Rejected[shippingProviderDir+key] = err.Error()
			set.RefusedRevisions[shippingProviderDir+key] = doc.Version
			continue
		}
		set.ShippingProviders[key] = Doc[ShippingProvider]{Value: sp, Revision: doc.Version, UpdatedAt: doc.Updated}
	}
	if len(set.Rejected) == 0 {
		set.Rejected, set.RefusedRevisions = nil, nil
	}
	if len(set.Ignored) == 0 {
		set.Ignored = nil
	}
	return set, nil
}

// readVersion reads only the document revision named by a write attempt.
func (v *VaultSource) readVersion(ctx context.Context, id billing.MerchantID, name string, revision int64) (any, bool, bool, error) {
	rel := v.MerchantPath(id) + "/" + name
	doc, err := v.kv.ReadDocumentVersion(ctx, rel, revision)
	if err != nil || !doc.Found {
		return nil, false, doc.Version == revision, err
	}
	data := doc.Data
	var value any
	switch {
	case name == MerchantDoc:
		value = new(Merchant)
		data, err = readMerchantAmounts(data)
	case name == MessagesDoc:
		value = new(billing.MessageSettings)
	case strings.HasPrefix(name, pspDir):
		value = new(PSP)
	case strings.HasPrefix(name, custodianDir):
		value = new(Custodian)
	case strings.HasPrefix(name, taxProviderDir):
		value = new(TaxProvider)
	case strings.HasPrefix(name, shippingProviderDir):
		value = new(ShippingProvider)
	}
	if err != nil || decodeStrict(data, value) != nil {
		// This revision contains data that the attempted write could not produce.
		return nil, true, false, nil
	}
	return reflect.ValueOf(value).Elem().Interface(), true, false, nil
}

// badKeyNoted holds the Vault entries already logged as not keys.
var badKeyNoted logx.States

// keys lists the document keys under dir; a name that is not a key shape is
// ignored, loudly once per path.
func (v *VaultSource) keys(ctx context.Context, dir string) ([]string, error) {
	names, err := v.kv.ListDocuments(ctx, dir)
	if err != nil {
		return nil, unavailable(err)
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if !KeyShape.MatchString(name) {
			if !badKeyNoted.Changed(dir+name, "ignored") {
				continue
			}
			v.Log.WarnContext(ctx, "merchant config: a Vault entry that is not a key is ignored (keys are 1-63 lowercase letters, digits, - or _)", "path", dir+name)
			continue
		}
		out = append(out, name)
	}
	return out, nil
}

func (v *VaultSource) PutMerchant(ctx context.Context, id billing.MerchantID, doc Merchant, cas int64) (Doc[Merchant], error) {
	written, err := v.put(ctx, v.MerchantPath(id)+"/"+merchantDoc, doc, cas)
	return Doc[Merchant]{Value: doc, Revision: written.Version, UpdatedAt: written.Updated}, err
}

func (v *VaultSource) PutMessages(ctx context.Context, id billing.MerchantID, doc billing.MessageSettings, cas int64) (Doc[billing.MessageSettings], error) {
	written, err := v.put(ctx, v.MerchantPath(id)+"/"+messagesDoc, doc, cas)
	return Doc[billing.MessageSettings]{Value: doc, Revision: written.Version, UpdatedAt: written.Updated}, err
}

func (v *VaultSource) PutPSP(ctx context.Context, id billing.MerchantID, key string, doc PSP, cas int64) (Doc[PSP], error) {
	if !KeyShape.MatchString(key) {
		return Doc[PSP]{}, fmt.Errorf("merchantdocs: invalid PSP key %q", key)
	}
	written, err := v.put(ctx, v.MerchantPath(id)+"/"+pspDir+key, doc, cas)
	return Doc[PSP]{Value: doc, Revision: written.Version, UpdatedAt: written.Updated}, err
}

func (v *VaultSource) DeletePSP(ctx context.Context, id billing.MerchantID, key string) error {
	if !KeyShape.MatchString(key) {
		return fmt.Errorf("merchantdocs: invalid PSP key %q", key)
	}
	if err := v.kv.DeleteDocument(ctx, v.MerchantPath(id)+"/"+pspDir+key); err != nil {
		return unavailable(err)
	}
	return nil
}

func (v *VaultSource) PutCustodian(ctx context.Context, id billing.MerchantID, key string, doc Custodian, cas int64) (Doc[Custodian], error) {
	if !KeyShape.MatchString(key) {
		return Doc[Custodian]{}, fmt.Errorf("merchantdocs: invalid custodian key %q", key)
	}
	written, err := v.put(ctx, v.MerchantPath(id)+"/"+custodianDir+key, doc, cas)
	return Doc[Custodian]{Value: doc, Revision: written.Version, UpdatedAt: written.Updated}, err
}

func (v *VaultSource) PutTaxProvider(ctx context.Context, id billing.MerchantID, key string, doc TaxProvider, cas int64) (Doc[TaxProvider], error) {
	if !KeyShape.MatchString(key) {
		return Doc[TaxProvider]{}, fmt.Errorf("merchantdocs: invalid tax provider key %q", key)
	}
	written, err := v.put(ctx, v.MerchantPath(id)+"/"+taxProviderDir+key, doc, cas)
	return Doc[TaxProvider]{Value: doc, Revision: written.Version, UpdatedAt: written.Updated}, err
}

func (v *VaultSource) PutShippingProvider(ctx context.Context, id billing.MerchantID, key string, doc ShippingProvider, cas int64) (Doc[ShippingProvider], error) {
	if !KeyShape.MatchString(key) {
		return Doc[ShippingProvider]{}, fmt.Errorf("merchantdocs: invalid shipping provider key %q", key)
	}
	written, err := v.put(ctx, v.MerchantPath(id)+"/"+shippingProviderDir+key, doc, cas)
	return Doc[ShippingProvider]{Value: doc, Revision: written.Version, UpdatedAt: written.Updated}, err
}

func (v *VaultSource) put(ctx context.Context, rel string, doc any, cas int64) (vault.Document, error) {
	var data []byte
	var err error
	if m, ok := doc.(Merchant); ok {
		data, err = writtenMerchant(m)
	} else {
		data, err = json.Marshal(doc)
	}
	if err != nil {
		return vault.Document{}, err
	}
	written, err := v.kv.WriteDocument(ctx, rel, data, cas)
	switch {
	case errors.Is(err, vault.ErrCASMismatch):
		return vault.Document{}, ErrRevisionMismatch
	case err != nil:
		return vault.Document{}, unavailable(err)
	}
	return written, nil
}

// DocumentNames lists every document under the merchant's subtree, refused
// ones and names that are not keys included, relative to it and sorted.
func (v *VaultSource) DocumentNames(ctx context.Context, id billing.MerchantID) ([]string, error) {
	base := v.MerchantPath(id) + "/"
	names := []string{}
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := v.kv.ListDocuments(ctx, base+dir)
		if err != nil {
			return unavailable(err)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry, "/") {
				if err := walk(dir + entry); err != nil {
					return err
				}
				continue
			}
			names = append(names, dir+entry)
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// Delete removes the merchant's named documents, every version.
func (v *VaultSource) Delete(ctx context.Context, id billing.MerchantID, names []string) error {
	base := v.MerchantPath(id) + "/"
	for _, name := range names {
		if err := v.kv.DeleteDocument(ctx, base+name); err != nil {
			return unavailable(err)
		}
	}
	return nil
}

// FingerprintKey is the key credential fingerprints are kept under: random,
// created once in Vault, never in Postgres.
func (v *VaultSource) FingerprintKey(ctx context.Context) ([]byte, error) {
	rel := v.prefix + "/credential_fingerprint_key"
	for range 2 {
		doc, err := v.kv.ReadDocument(ctx, rel)
		if err != nil {
			return nil, unavailable(err)
		}
		if doc.Found {
			var held struct {
				Key string `json:"key"`
			}
			if err := json.Unmarshal(doc.Data, &held); err != nil {
				return nil, fmt.Errorf("merchantdocs: %s: %w", rel, err)
			}
			key, err := base64.StdEncoding.DecodeString(held.Key)
			if err != nil || len(key) != 32 {
				return nil, fmt.Errorf("merchantdocs: %s holds no 32-byte base64 key", rel)
			}
			return key, nil
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		data, _ := json.Marshal(map[string]string{"key": base64.StdEncoding.EncodeToString(key)})
		_, err = v.kv.WriteDocument(ctx, rel, data, doc.Version)
		if err == nil {
			return key, nil
		}
		if !errors.Is(err, vault.ErrCASMismatch) {
			return nil, unavailable(err)
		}
	}
	return nil, fmt.Errorf("merchantdocs: %s changed while it was created", rel)
}

func unavailable(err error) error {
	if errors.Is(err, ErrUnavailable) {
		return err
	}
	return errors.Join(ErrUnavailable, err)
}

// merchantWalker and documentWalker find the fields a document does not
// take; removed keys refuse the document naming what replaced them.
var (
	merchantWalker = configdocument.Walker{Tag: "json", Removed: config.RemovedMerchantKeys, Guarded: config.GuardedTypes}
	documentWalker = configdocument.Walker{
		Tag: "json",
		Removed: map[string]string{
			"custodian":                  "renamed card_vault",
			"card_entry":                 config.RemovedMerchantKeys["psps.*.card_entry"],
			"client_subacc":              config.RemovedMerchantKeys["psps.*.client_subacc"],
			"datalink_account_level":     config.RemovedMerchantKeys["psps.*.datalink_account_level"],
			"webhook_overlap_expires_at": config.RemovedMerchantKeys["psps.*.webhook_overlap_expires_at"],
		},
		Flat: flatDocument,
	}
)

// flatDocument are the keys a PSP, custodian, tax provider, or shipping
// provider document takes.
func flatDocument(t reflect.Type, object map[string]any) ([]string, bool) {
	switch t {
	case reflect.TypeFor[PSP]():
		return config.PSPKeys(object)
	case reflect.TypeFor[Custodian]():
		return config.CustodianKeys(object)
	case reflect.TypeFor[TaxProvider]():
		return config.TaxProviderKeys(object)
	case reflect.TypeFor[ShippingProvider]():
		return config.ShippingProviderKeys(object)
	}
	return nil, false
}

// decode reads the document name into into without the stale fields it does
// not take, noting each in s.Ignored. A field that looks like a typo refuses
// the document (its previous revision keeps serving), and so does one that
// still does not decode; neither notes a field.
func (s *Set) decode(name string, w configdocument.Walker, data []byte, into any) error {
	clean, ignored, err := w.StripJSON(data, reflect.TypeOf(into).Elem())
	if err != nil {
		return err
	}
	if err := configdocument.Refusal(ignored); err != nil {
		return err
	}
	if err := decodeStrict(clean, into); err != nil {
		return err
	}
	for _, field := range ignored {
		s.Ignored[name+": "+field.Path] = field.Reason()
	}
	return nil
}

// decodeStrict refuses what the walker left: a field a type that decodes
// itself does not take.
func decodeStrict(data []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}
