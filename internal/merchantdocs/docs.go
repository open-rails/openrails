// Package merchantdocs is a merchant's configuration: everything an operator
// sets, as one document per object. It lives in a file (read into memory,
// read-only) or in HashiCorp Vault KV v2 (read and written with
// check-and-set), never in Postgres, which keeps only the identities history
// points at.
package merchantdocs

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/secretset"
)

// Merchant is the merchant document: what an operator sets on the merchant
// itself.
type Merchant struct {
	DisplayName string `json:"display_name,omitempty"`
	// MerchantSettings are the merchant's settings, beside display_name.
	billing.MerchantSettings
	// Notifications is where its customers' notices and its incidents go;
	// its signing secret is a credential.
	Notifications *billing.NotificationsConfig `json:"notifications,omitempty"`
	// EventNotices is where its host is told its event log moved; its signing
	// secret is a credential.
	EventNotices *billing.EventNoticesConfig `json:"event_notices,omitempty"`
}

// readMerchantAmounts is a merchant document as Vault holds it, its amounts
// written with their currency, with major-unit decimals in their place
// (config.ReadMerchantAmounts): a tree transform before the walker and the
// strict decode, so the walker sees the document's own types.
func readMerchantAmounts(data []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var tree map[string]any
	if err := decoder.Decode(&tree); err != nil {
		return nil, err
	}
	if err := config.ReadMerchantAmounts(tree); err != nil {
		return nil, err
	}
	return json.Marshal(tree)
}

// writtenMerchant is the merchant document as Vault holds it: its amounts
// written with their currency (config.WriteMerchantAmounts).
func writtenMerchant(m Merchant) ([]byte, error) {
	native, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(native))
	decoder.UseNumber()
	var tree map[string]any
	if err := decoder.Decode(&tree); err != nil {
		return nil, err
	}
	if err := config.WriteMerchantAmounts(tree); err != nil {
		return nil, err
	}
	return json.Marshal(tree)
}

// PSP is one PSP document: the merchant's account on a rail. Its JSON is
// flat (config.PSPDocument): the rail's fields beside rail, environment and
// archived, credentials under secrets.
type PSP struct {
	Rail        string
	Environment string
	// AccountID is the rail's account field: account_id, or a Solana PSP's
	// treasury.
	AccountID string
	// Custodian is the key of the custodian holding this PSP's cards; ""
	// means the PSP holds its own.
	Custodian string
	Archived  bool
	// TakesNewPayments routes new checkouts to the PSP; off, it still renews,
	// refunds and takes webhooks.
	TakesNewPayments bool
	// Settings are the rail's other fields.
	Settings               map[string]any
	Secrets                map[string]string
	RetiringWebhookSecrets []billing.RetiringSecret
	WebhookSecretRing      *secretset.Ring
}

// MarshalJSON writes the flat document.
func (p PSP) MarshalJSON() ([]byte, error) {
	return json.Marshal(config.PSPDocument(p).Fields())
}

// UnmarshalJSON reads the flat document, refusing a field its rail does not
// take.
func (p *PSP) UnmarshalJSON(raw []byte) error {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	d, err := config.DecodePSPDocument(fields)
	if err != nil {
		return err
	}
	*p = PSP(d)
	return nil
}

// Custodian is one custodian document: the merchant's account with a card
// custodian. Its JSON is flat like a PSP's.
type Custodian struct {
	Kind string
	// Environment is the custodian's money class: live or test.
	Environment string
	AccountID   string
	Archived    bool
	// Settings are the kind's own fields.
	Settings map[string]any
	Secrets  map[string]string
}

// MarshalJSON writes the flat document.
func (c Custodian) MarshalJSON() ([]byte, error) {
	return json.Marshal(config.CustodianDocument(c).Fields())
}

// UnmarshalJSON reads the flat document, refusing a field its kind does not
// take.
func (c *Custodian) UnmarshalJSON(raw []byte) error {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	d, err := config.DecodeCustodianDocument(fields)
	if err != nil {
		return err
	}
	*c = Custodian(d)
	return nil
}

// TaxProvider is one external tax provider document: the merchant's account
// with an external tax calculation and remittance provider. Its JSON is flat
// like a PSP's or custodian's.
type TaxProvider struct {
	Kind string
	// Environment is the provider's money class: live or test.
	Environment string
	Active      bool
	Archived    bool
	// Settings are the kind's own non-secret fields.
	Settings map[string]any
	Secrets  map[string]string
}

// MarshalJSON writes the flat document.
func (t TaxProvider) MarshalJSON() ([]byte, error) {
	return json.Marshal(config.TaxProviderDocument(t).Fields())
}

// UnmarshalJSON reads the flat document, refusing a field its kind does not
// take.
func (t *TaxProvider) UnmarshalJSON(raw []byte) error {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	d, err := config.DecodeTaxProviderDocument(fields)
	if err != nil {
		return err
	}
	*t = TaxProvider(d)
	return nil
}

// ShippingProvider is one external shipping provider document: the merchant's
// account with an external shipping rate quoting provider. Its JSON is flat
// like a PSP's, custodian's, or tax provider's.
type ShippingProvider struct {
	Kind string
	// Environment is the provider's money class: live or test.
	Environment string
	Active      bool
	Archived    bool
	// Settings are the kind's own non-secret fields.
	Settings map[string]any
	Secrets  map[string]string
}

// MarshalJSON writes the flat document.
func (s ShippingProvider) MarshalJSON() ([]byte, error) {
	return json.Marshal(config.ShippingProviderDocument(s).Fields())
}

// UnmarshalJSON reads the flat document, refusing a field its kind does not
// take.
func (s *ShippingProvider) UnmarshalJSON(raw []byte) error {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	d, err := config.DecodeShippingProviderDocument(fields)
	if err != nil {
		return err
	}
	*s = ShippingProvider(d)
	return nil
}

// Doc is one document with its revision: its Vault KV version, 0 in a file.
type Doc[T any] struct {
	Value     T
	Revision  int64
	UpdatedAt time.Time
}

// Set is one merchant's configuration. A merchant with no merchant document
// has HasMerchant false, and one with no messages document HasMessages
// false.
type Set struct {
	Merchant          Doc[Merchant]
	HasMerchant       bool
	Messages          Doc[billing.MessageSettings]
	HasMessages       bool
	PSPs              map[string]Doc[PSP]
	Custodians        map[string]Doc[Custodian]
	TaxProviders      map[string]Doc[TaxProvider]
	ShippingProviders map[string]Doc[ShippingProvider]
	// Rejected names each document that loaded but is not served, with why.
	Rejected map[string]string
	// RefusedRevisions are the source revisions of the Rejected documents
	// that have one: only an edit naming its revision replaces one.
	RefusedRevisions map[string]int64
	// Undeclared names each account of the merchant no document declares
	// that still holds what only it can serve (cards in its vault,
	// subscriptions it bills), with what (UndeclaredAccount).
	Undeclared map[string]string
	// Ignored names each field a served document declares that OpenRails
	// does not read ("<document>: <path>"), with why: the document loads
	// without it.
	Ignored map[string]string
}

// RefusedDocument prefixes the config.invalid subject a merchant document the
// merchant does not serve opens, until it serves again.
const RefusedDocument = "not_served:"

// UndeclaredAccountSubject prefixes the config.invalid subject an account
// no document declares opens while it still holds cards in its vault or
// subscriptions renewing on it.
const UndeclaredAccountSubject = "undeclared_account:"

// IgnoredField prefixes the config.invalid subject a field the merchant's
// configuration declares and OpenRails does not read opens, while the
// document names it.
const IgnoredField = "ignored_field:"

// UndeclaredAccount names an undeclared account within a merchant's set.
func UndeclaredAccount(rail, accountID string) string { return "accounts/" + rail + "/" + accountID }

// Clone copies s deeply enough that the copy's maps can change.
func (s Set) Clone() Set {
	out := s
	out.PSPs = maps.Clone(s.PSPs)
	out.Custodians = maps.Clone(s.Custodians)
	out.TaxProviders = maps.Clone(s.TaxProviders)
	out.ShippingProviders = maps.Clone(s.ShippingProviders)
	out.Rejected = maps.Clone(s.Rejected)
	out.RefusedRevisions = maps.Clone(s.RefusedRevisions)
	out.Undeclared = maps.Clone(s.Undeclared)
	out.Ignored = maps.Clone(s.Ignored)
	if out.PSPs == nil {
		out.PSPs = map[string]Doc[PSP]{}
	}
	if out.Custodians == nil {
		out.Custodians = map[string]Doc[Custodian]{}
	}
	if out.TaxProviders == nil {
		out.TaxProviders = map[string]Doc[TaxProvider]{}
	}
	if out.ShippingProviders == nil {
		out.ShippingProviders = map[string]Doc[ShippingProvider]{}
	}
	return out
}

// PSPKeys are the set's PSP keys in order.
func (s Set) PSPKeys() []string { return slices.Sorted(maps.Keys(s.PSPs)) }

// DeclaredPSPKeys are the keys of every PSP document the set holds, served
// or refused, in order.
func (s Set) DeclaredPSPKeys() []string {
	keys := make(map[string]bool, len(s.PSPs))
	for key := range s.PSPs {
		keys[key] = true
	}
	for path := range s.Rejected {
		if psp, _ := ParseDoc(path); psp != "" {
			keys[psp] = true
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

// CustodianKeys are the set's custodian keys in order.
func (s Set) CustodianKeys() []string { return slices.Sorted(maps.Keys(s.Custodians)) }

// TaxProviderKeys are the set's tax provider keys in order.
func (s Set) TaxProviderKeys() []string { return slices.Sorted(maps.Keys(s.TaxProviders)) }

// ShippingProviderKeys are the set's shipping provider keys in order.
func (s Set) ShippingProviderKeys() []string { return slices.Sorted(maps.Keys(s.ShippingProviders)) }

// Revisions identifies the documents' versions, to tell a changed set from
// one loaded before.
func (s Set) Revisions() map[string]int64 {
	out := map[string]int64{}
	if s.HasMerchant {
		out[merchantDoc] = s.Merchant.Revision
	}
	if s.HasMessages {
		out[messagesDoc] = s.Messages.Revision
	}
	for key, doc := range s.PSPs {
		out[pspDir+key] = doc.Revision
	}
	for key, doc := range s.Custodians {
		out[custodianDir+key] = doc.Revision
	}
	for key, doc := range s.TaxProviders {
		out[taxProviderDir+key] = doc.Revision
	}
	for key, doc := range s.ShippingProviders {
		out[shippingProviderDir+key] = doc.Revision
	}
	return out
}

const (
	merchantDoc         = "merchant"
	messagesDoc         = "messages"
	pspDir              = "psps/"
	custodianDir        = "custodians/"
	taxProviderDir      = "tax_providers/"
	shippingProviderDir = "shipping_providers/"
)

// MerchantDoc names the merchant document within a merchant's set.
const MerchantDoc = merchantDoc

// MessagesDoc names the messages document within a merchant's set.
const MessagesDoc = messagesDoc

// PSPDoc names the PSP document under key within a merchant's set.
func PSPDoc(key string) string { return pspDir + key }

// CustodianDoc names the custodian document under key within a merchant's set.
func CustodianDoc(key string) string { return custodianDir + key }

// TaxProviderDoc names the tax provider document under key within a merchant's set.
func TaxProviderDoc(key string) string { return taxProviderDir + key }

// ParseTaxProviderDoc returns the key if name is a tax provider document path.
func ParseTaxProviderDoc(name string) (string, bool) {
	return strings.CutPrefix(name, taxProviderDir)
}

// ShippingProviderDoc names the shipping provider document under key within a merchant's set.
func ShippingProviderDoc(key string) string { return shippingProviderDir + key }

// ParseShippingProviderDoc returns the key if name is a shipping provider document path.
func ParseShippingProviderDoc(name string) (string, bool) {
	return strings.CutPrefix(name, shippingProviderDir)
}

// ParseDoc splits a document name into the PSP or custodian key it holds.
func ParseDoc(name string) (psp, custodian string) {
	if key, ok := strings.CutPrefix(name, pspDir); ok {
		return key, ""
	}
	if key, ok := strings.CutPrefix(name, custodianDir); ok {
		return "", key
	}
	return "", ""
}

// KeyShape is the shape of a PSP or custodian key.
var KeyShape = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

var (
	// ErrRevisionMismatch refuses a write naming a revision the document has
	// moved past (or a create of a document that exists).
	ErrRevisionMismatch = errors.New("merchantdocs: the document changed since the revision the write names")
	// ErrReadOnly refuses a write to configuration read from a file.
	ErrReadOnly = errors.New("merchantdocs: merchant configuration is read from a file and is read-only")
	// ErrUnavailable is an operational failure of the source (Vault
	// unreachable, sealed or refusing): retry, never read it as "absent".
	ErrUnavailable = errors.New("merchantdocs: merchant configuration is unavailable")
)
