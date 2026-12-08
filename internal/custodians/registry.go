package custodians

import (
	"fmt"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/open-rails/openrails/internal/db/models"
)

// Browser flows a custodian can require of a payment page. Same vocabulary as
// a rail's flow: custody changes WHO the browser tokenizes against, not the
// shape of the interaction.
const FlowTokenize = "tokenize"

// ValueKind types a declared setting so one validator can parse every kind.
type ValueKind string

const (
	ValueString ValueKind = "string"
	ValueBool   ValueKind = "bool"
	ValueInt    ValueKind = "int"
)

// SecretKey is one slot in the merchant secret store, addressed as
// `custodians/<kind>/<environment>/<account_id>/<name>`.
type SecretKey struct {
	Name string
	// Required: the custodian cannot arm without it, so a missing value is a
	// fail-closed error and never a silent downgrade to "no custody".
	Required bool
	// MerchantWritable mirrors the rail credential registry: false marks
	// operator-only slots a merchant admin may neither write nor read back.
	MerchantWritable bool
}

// SettingKey is one declared NON-secret knob on a custodian entry.
type SettingKey struct {
	Name     string
	Kind     ValueKind
	Required bool
	// Public: safe to serve to a browser. This is the whitelist GET
	// /v1/me/config's payment section reads — a setting not marked here never
	// leaves the server.
	Public bool
	// PublicField is the wire name in the payment section (Public only).
	PublicField string
}

// Descriptor declares one custodian kind — both merchant-declarable neutral
// vaults (basis_theory, hyperswitch), the operator-configured hosted vault
// (platform), and PSP-bound vaults (nmi, stripe).
type Descriptor struct {
	// Kind is the declared value: the manifest's `custodians.<key>.<kind>`
	// block name, the custodians.kind column, and payment_methods.custodian.
	Kind string
	// DisplayName is the operator-facing name.
	DisplayName string
	// MerchantDeclarable marks custodian kinds that a merchant may declare in
	// its own configuration (basis_theory, hyperswitch). PSP vaults and the
	// operator-configured platform vault are false.
	MerchantDeclarable bool
	// Hosted marks the operator-configured hosted card vault shared across
	// merchants via tenant/container isolation (platform).
	Hosted bool
	// Bound reports a PSP's own vault: only the PSP it is bound to charges its
	// cards.
	Bound bool
	// PortableAcrossPSPs reports whether an engine recurring obligation paying
	// on a card in this vault may select another configured PSP account on the
	// same rail when its mandate permits.
	PortableAcrossPSPs bool
	// CaptureMode describes how browsers capture cards into this vault.
	CaptureMode CaptureMode
	// RequiresCustomerRef reports whether stored cards in this vault carry a
	// vendor customer reference in payment_methods.rail_customer_ref.
	RequiresCustomerRef bool
	// SupportsCustomerInitiatedCollection reports whether a customer may
	// directly initiate usage-invoice collection on a card held by this vault.
	SupportsCustomerInitiatedCollection bool
	// SupportsRecurringVerification reports whether this vault supports a
	// zero-dollar customer-present recurring verification to open a recurring
	// mandate on an NMI gateway account when moving a card.
	SupportsRecurringVerification bool
	// ProxyRails are the rails whose charge path can present an instrument
	// this custodian holds. A PSP on any other rail may not reference it —
	// the arrangement would have no way to charge.
	ProxyRails []models.Rail
	// DeleteOperation is the request-only operation that erases a card from
	// it; "" where OpenRails erases none.
	DeleteOperation string
	// AsksForUpdates reports a vault that must be asked whether a card was
	// reissued; every other updates its cards in place.
	AsksForUpdates bool
	// RequiresBinding reports whether charges through this custodian must freeze
	// and recheck an immutable custody policy binding via BindingFreezer.
	RequiresBinding bool
	// DefaultEndpoints maps environment class ("live", "test") to the vault's
	// default API base URL when not operator-configured.
	DefaultEndpoints map[string]string
	// WebhookPathAliases lists alternative URL rail path segments that route to
	// this custodian's WebhookSource (for example, "basistheory" -> "basis_theory").
	WebhookPathAliases []string
	Secrets            []SecretKey
	Settings           []SettingKey
	// WebhookSource is the event source this custodian's own webhooks arrive
	// as. "" = the custodian sends none.
	WebhookSource models.EventSource
	// BrowserFlow is how a payment page must drive it. "" = the browser never
	// talks to this custodian directly.
	BrowserFlow string
	// BrowserCSP declares the Content-Security-Policy origins this custodian's
	// browser tokenization fields load from.
	BrowserCSP CSPSources
	// CardChangeSource is the payment_methods.card_change_source value stamped
	// when this custodian's updater reports a card change.
	CardChangeSource string
}

// Basis Theory / HyperSwitch setting and secret names. They live INSIDE the
// custodian's own block, so they carry no `custodian_` prefix.
const (
	SettingPublicAPIKey  = "public_api_key"
	SettingProfileID     = "profile_id"
	SettingNetworkTokens = "network_tokens"
	// SettingAccountUpdater arms the real-time Account Updater for the cards
	// this vault holds. It is a contract flag, not a preference: the add-on is
	// priced separately and the API refuses without it, so an unarmed vault's
	// cards are never refreshed.
	SettingAccountUpdater = "account_updater"
	// SettingAccountUpdaterLookaheadDays is how far ahead of a renewal a card
	// is refreshed, and how long a refresh stays fresh: a card is looked up
	// once per cycle.
	SettingAccountUpdaterLookaheadDays = "account_updater_lookahead_days"
	SecretAPIKey                       = "api_key"
)

// DefaultAccountUpdaterLookaheadDays: shorter than a monthly period, so a card
// is checked once per cycle, and long before the renewal it protects.
const DefaultAccountUpdaterLookaheadDays = 14

// MaxAccountUpdaterLookaheadDays bounds the window, so the cross-merchant
// due-work query can select candidates without reading each configuration.
const MaxAccountUpdaterLookaheadDays = 120

var descriptors = []Descriptor{
	{
		Kind:                                models.CustodianNMI,
		DisplayName:                         "NMI",
		Bound:                               true,
		RequiresCustomerRef:                 true,
		SupportsCustomerInitiatedCollection: true,
		SupportsRecurringVerification:       true,
		ProxyRails:                          []models.Rail{models.RailNMI},
		DeleteOperation:                     DeleteMethod,
		CardChangeSource:                    "nmi_acu",
	},
	{
		Kind:                models.CustodianStripe,
		DisplayName:         "Stripe",
		Bound:               true,
		RequiresCustomerRef: true,
		ProxyRails:          []models.Rail{models.RailStripe},
		CardChangeSource:    "stripe_updater",
	},
	{
		Kind:                          models.CustodianBasisTheory,
		DisplayName:                   "Basis Theory",
		MerchantDeclarable:            true,
		CaptureMode:                   CaptureTokenIntent,
		SupportsRecurringVerification: true,
		ProxyRails:                    []models.Rail{models.RailNMI, models.RailStripe},
		DeleteOperation:               DeleteMethod,
		AsksForUpdates:                true,
		DefaultEndpoints: map[string]string{
			"live": "https://api.basistheory.com",
			"test": "https://api.test.basistheory.com",
		},
		WebhookPathAliases: []string{"basistheory"},
		Secrets: []SecretKey{
			// The PRIVATE application key. It authorizes detokenization —
			// never a charge on its own, which still needs the rail's own
			// gateway credentials.
			{Name: SecretAPIKey, Required: true, MerchantWritable: true},
		},
		Settings: []SettingKey{
			// The PUBLIC application key the payment page tokenizes with.
			{Name: SettingPublicAPIKey, Kind: ValueString, Required: true, Public: true, PublicField: "public_api_key"},
			// Network-token provisioning at instrument creation, and for the
			// renewing cards it holds once turned on (the $-add-on; never
			// load-bearing — a provisioning failure warns and the instrument
			// stays pan_proxy).
			{Name: SettingNetworkTokens, Kind: ValueBool},
			// Account Updater: the other priced add-on, and the one that
			// refreshes the card number NMI is charged with.
			{Name: SettingAccountUpdater, Kind: ValueBool},
			{Name: SettingAccountUpdaterLookaheadDays, Kind: ValueInt},
		},
		WebhookSource: models.EventSourceBasisTheory,
		BrowserFlow:   FlowTokenize,
		BrowserCSP: CSPSources{
			ScriptSrc:  []string{"https://*.basistheory.com"},
			FrameSrc:   []string{"https://*.basistheory.com"},
			ConnectSrc: []string{"https://*.basistheory.com"},
		},
		CardChangeSource: "basis_theory_updater",
	},
	{
		Kind:                                models.CustodianHyperSwitch,
		DisplayName:                         "HyperSwitch",
		MerchantDeclarable:                  true,
		CaptureMode:                         CaptureSession,
		RequiresCustomerRef:                 true,
		SupportsCustomerInitiatedCollection: true,
		ProxyRails:                          []models.Rail{models.RailNMI, models.RailStripe},
		DeleteOperation:                     DeleteMethod,
		RequiresBinding:                     true,
		Secrets:                             []SecretKey{{Name: SecretAPIKey, Required: true, MerchantWritable: true}},
		Settings: []SettingKey{
			{Name: SettingPublicAPIKey, Kind: ValueString, Required: true, Public: true, PublicField: "public_api_key"},
			{Name: SettingProfileID, Kind: ValueString, Required: true},
		},
		BrowserFlow:      FlowTokenize,
		CardChangeSource: "hyperswitch_updater",
	},
	{
		Kind:                          models.CustodianPlatform,
		DisplayName:                   "Platform",
		Hosted:                        true,
		PortableAcrossPSPs:            true,
		CaptureMode:                   CaptureTokenIntent,
		SupportsRecurringVerification: true,
		ProxyRails:                    []models.Rail{models.RailNMI, models.RailStripe},
		DeleteOperation:               DeleteMethod,
		AsksForUpdates:                true,
		DefaultEndpoints: map[string]string{
			"live": "https://api.basistheory.com",
			"test": "https://api.test.basistheory.com",
		},
		BrowserFlow: FlowTokenize,
		BrowserCSP: CSPSources{
			ScriptSrc:  []string{"https://*.basistheory.com"},
			FrameSrc:   []string{"https://*.basistheory.com"},
			ConnectSrc: []string{"https://*.basistheory.com"},
		},
		CardChangeSource: "basis_theory_updater",
	},
}

var descriptorByKind = func() map[string]Descriptor {
	m := make(map[string]Descriptor, len(descriptors))
	for _, d := range descriptors {
		if _, dup := m[d.Kind]; dup {
			panic(fmt.Sprintf("custodians: duplicate descriptor for kind %q", d.Kind))
		}
		m[d.Kind] = d
	}
	return m
}()

// Registry holds the process's registered custodian Adapters in declaration
// order and supports lookup by kind or webhook event source.
type Registry struct {
	order           []Adapter
	byKind          map[string]Adapter
	byWebhookSource map[models.EventSource]Adapter
	webhookAliases  map[string]string
}

// NewRegistry builds a Registry from list. Duplicate kinds, duplicate webhook
// sources, or nil entries panic at construction time.
func NewRegistry(list ...Adapter) *Registry {
	byKind := make(map[string]Adapter, len(list))
	bySource := make(map[models.EventSource]Adapter)
	aliases := make(map[string]string)
	order := make([]Adapter, 0, len(list))
	for _, a := range list {
		if a == nil {
			panic("custodians: nil adapter passed to NewRegistry")
		}
		kind := Normalize(a.Kind())
		if kind == "" {
			panic("custodians: empty kind passed to NewRegistry")
		}
		if _, dup := byKind[kind]; dup {
			panic(fmt.Sprintf("custodians: duplicate custodian %q in NewRegistry", kind))
		}
		byKind[kind] = a
		order = append(order, a)
		desc := a.Descriptor()
		if src := desc.WebhookSource; src != "" {
			if _, dup := bySource[src]; dup {
				panic(fmt.Sprintf("custodians: duplicate webhook source %q in NewRegistry", src))
			}
			bySource[src] = a
			for _, alias := range desc.WebhookPathAliases {
				norm := Normalize(alias)
				if norm != "" {
					aliases[norm] = string(src)
				}
			}
		}
	}
	return &Registry{order: order, byKind: byKind, byWebhookSource: bySource, webhookAliases: aliases}
}

var defaultStaticRegistry = func() *Registry {
	list := make([]Adapter, 0, len(descriptors))
	for _, d := range descriptors {
		list = append(list, NewStaticAdapter(d))
	}
	return NewRegistry(list...)
}()

var defaultRuntimeRegistry atomic.Pointer[Registry]

// DefaultStatic returns the static Registry backed by Descriptor metadata only.
func DefaultStatic() *Registry {
	return defaultStaticRegistry
}

// Default returns the process's runtime custodian Registry when registered by
// the composition root, or DefaultStatic() when none has been registered.
func Default() *Registry {
	if r := defaultRuntimeRegistry.Load(); r != nil {
		return r
	}
	return defaultStaticRegistry
}

// SetDefault registers r as the process default Registry used by stateless
// decoders and validators that do not receive an explicit *Registry. Passing
// nil restores the static fallback.
func SetDefault(r *Registry) {
	defaultRuntimeRegistry.Store(r)
}

// Lookup returns the Adapter for kind across all registered custodian kinds.
func (r *Registry) Lookup(kind string) (Adapter, bool) {
	if r == nil {
		return nil, false
	}
	a, ok := r.byKind[Normalize(kind)]
	return a, ok
}

// LookupByWebhookSource returns the Adapter whose WebhookSource matches source.
func (r *Registry) LookupByWebhookSource(source models.EventSource) (Adapter, bool) {
	if r == nil {
		return nil, false
	}
	a, ok := r.byWebhookSource[models.EventSource(Normalize(string(source)))]
	return a, ok
}

// CanonicalWebhookSource maps a webhook URL rail segment through any custodian
// WebhookPathAliases registered in r, returning segment unchanged if no alias
// matches.
func (r *Registry) CanonicalWebhookSource(segment string) string {
	norm := strings.Trim(strings.ToLower(segment), " /")
	if r == nil {
		r = DefaultStatic()
	}
	if canonical, ok := r.webhookAliases[norm]; ok {
		return canonical
	}
	return norm
}

// All returns every registered Adapter in declaration order.
func (r *Registry) All() []Adapter {
	if r == nil {
		return nil
	}
	out := make([]Adapter, len(r.order))
	copy(out, r.order)
	return out
}

// BrowserCSP aggregates the deduplicated Content-Security-Policy sources
// declared by every registered custodian in declaration order.
func (r *Registry) BrowserCSP() CSPSources {
	if r == nil {
		return CSPSources{}
	}
	appendUnique := func(dst *[]string, seen map[string]struct{}, items []string) {
		for _, item := range items {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			*dst = append(*dst, item)
		}
	}
	var out CSPSources
	seenScript := map[string]struct{}{}
	seenFrame := map[string]struct{}{}
	seenConnect := map[string]struct{}{}
	seenStyle := map[string]struct{}{}
	seenFont := map[string]struct{}{}
	for _, a := range r.order {
		csp := a.Descriptor().BrowserCSP
		appendUnique(&out.ScriptSrc, seenScript, csp.ScriptSrc)
		appendUnique(&out.FrameSrc, seenFrame, csp.FrameSrc)
		appendUnique(&out.ConnectSrc, seenConnect, csp.ConnectSrc)
		appendUnique(&out.StyleSrc, seenStyle, csp.StyleSrc)
		appendUnique(&out.FontSrc, seenFont, csp.FontSrc)
	}
	return out
}

// As looks up kind in r and asserts it to capability T.
func As[T any](r *Registry, kind string) (T, bool) {
	var zero T
	found, ok := r.Lookup(kind)
	if !ok {
		return zero, false
	}
	capVal, ok := found.(T)
	return capVal, ok
}

// DescriptorOf returns the Descriptor for any custodian kind (including PSP
// vaults and the hosted platform vault).
func DescriptorOf(kind string) (Descriptor, bool) {
	d, ok := descriptorByKind[Normalize(kind)]
	return d, ok
}

// Get returns the descriptor for a merchant-declarable kind.
func Get(kind string) (Descriptor, bool) {
	d, ok := descriptorByKind[Normalize(kind)]
	if !ok || !d.MerchantDeclarable {
		return Descriptor{}, false
	}
	return d, true
}

// Require returns the descriptor for a merchant-declarable kind or a loud error
// naming the known kinds: an unknown kind never silently degrades to "no
// custody".
func Require(kind string) (Descriptor, error) {
	d, ok := Get(kind)
	if !ok {
		return Descriptor{}, fmt.Errorf("unknown custodian kind %q (known: %s)", kind, strings.Join(Kinds(), ", "))
	}
	return d, nil
}

// Kinds lists the custodian kinds a merchant declares, in stable order. A
// PSP's own vault is not one: it is created with its PSP and needs no
// credentials of its own. Nor is models.CustodianPlatform: the operator
// configures that vault, not a merchant.
func Kinds() []string {
	var out []string
	for _, d := range descriptors {
		if d.MerchantDeclarable {
			out = append(out, d.Kind)
		}
	}
	sort.Strings(out)
	return out
}

// KindsAskingForUpdates lists every custodian kind whose cards must be polled
// for real-time account updates (Descriptor.AsksForUpdates), in stable order.
func KindsAskingForUpdates() []string {
	var out []string
	for _, d := range descriptors {
		if d.AsksForUpdates {
			out = append(out, d.Kind)
		}
	}
	sort.Strings(out)
	return out
}

// KindsByCaptureMode lists every custodian kind with the given CaptureMode, in
// stable order.
func KindsByCaptureMode(mode CaptureMode) []string {
	var out []string
	for _, d := range descriptors {
		if d.CaptureMode == mode {
			out = append(out, d.Kind)
		}
	}
	sort.Strings(out)
	return out
}

// HostedKinds lists every operator-hosted custodian kind (Descriptor.Hosted),
// in stable order.
func HostedKinds() []string {
	var out []string
	for _, d := range descriptors {
		if d.Hosted {
			out = append(out, d.Kind)
		}
	}
	sort.Strings(out)
	return out
}

// Normalize canonicalizes a declared kind.
func Normalize(kind string) string { return strings.ToLower(strings.TrimSpace(kind)) }

// DefaultEndpoint returns the descriptor's default API base URL for env
// ("live" or "test"), or "" if none is declared.
func (d Descriptor) DefaultEndpoint(env string) string {
	if len(d.DefaultEndpoints) == 0 {
		return ""
	}
	if u, ok := d.DefaultEndpoints[Normalize(env)]; ok {
		return u
	}
	return d.DefaultEndpoints["live"]
}

// SupportsRail reports whether this custodian's instruments can be charged
// through rail.
func (d Descriptor) SupportsRail(rail models.Rail) bool {
	want := models.Rail(strings.ToLower(strings.TrimSpace(string(rail))))
	for _, r := range d.ProxyRails {
		if r == want {
			return true
		}
	}
	return false
}

// RailNames renders ProxyRails for error messages.
func (d Descriptor) RailNames() string {
	names := make([]string, 0, len(d.ProxyRails))
	for _, r := range d.ProxyRails {
		names = append(names, string(r))
	}
	return strings.Join(names, ", ")
}

// Secret returns the named secret slot.
func (d Descriptor) Secret(name string) (SecretKey, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, s := range d.Secrets {
		if s.Name == name {
			return s, true
		}
	}
	return SecretKey{}, false
}

// Setting returns the named setting slot.
func (d Descriptor) Setting(name string) (SettingKey, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, s := range d.Settings {
		if s.Name == name {
			return s, true
		}
	}
	return SettingKey{}, false
}

// SettingNames lists declared setting names in declaration order.
func (d Descriptor) SettingNames() []string {
	out := make([]string, 0, len(d.Settings))
	for _, s := range d.Settings {
		out = append(out, s.Name)
	}
	return out
}

// SecretNames lists declared secret names in declaration order.
func (d Descriptor) SecretNames() []string {
	out := make([]string, 0, len(d.Secrets))
	for _, s := range d.Secrets {
		out = append(out, s.Name)
	}
	return out
}
