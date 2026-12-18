package rails

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// CSPSources declares Content-Security-Policy directive origins contributed by
// a rail's browser fields.
type CSPSources struct {
	ScriptSrc  []string
	FrameSrc   []string
	ConnectSrc []string
	StyleSrc   []string
	FontSrc    []string
}

// Empty reports whether no CSP origins are declared.
func (c CSPSources) Empty() bool {
	return len(c.ScriptSrc) == 0 && len(c.FrameSrc) == 0 && len(c.ConnectSrc) == 0 && len(c.StyleSrc) == 0 && len(c.FontSrc) == 0
}

var nmiCSPOrigins = []string{"https://secure.networkmerchants.com", "https://secure.nmi.com"}

// Browser purchase flows — how a frontend drives a rail.
const (
	BrowserFlowTokenize = "tokenize"
	BrowserFlowRedirect = "redirect"
	BrowserFlowWallet   = "wallet"
	BrowserFlowElements = "elements"
	BrowserFlowCard     = "card"
)

// DefaultNMICollectJSURL is the standard NMI Collect.js script URL.
const DefaultNMICollectJSURL = "https://secure.networkmerchants.com/token/Collect.js"

const nmiSandboxOrigin = "https://sandbox.nmi.com"
const nmiSandboxCollectJSURL = nmiSandboxOrigin + "/token/Collect.js"

// NMICollectJSURLAllowed accepts only NMI's own Collect.js script for the PSP's environment.
func NMICollectJSURLAllowed(environment billing.Environment, raw string) bool {
	if environment == billing.EnvironmentSandbox {
		return raw == nmiSandboxCollectJSURL
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/token/Collect.js" {
		return false
	}
	switch strings.ToLower(u.Host) {
	case "secure.networkmerchants.com", "secure.nmi.com":
		return true
	}
	return false
}

// CancelMode classifies how a subscriber-facing cancellation behaves on a rail.
type CancelMode string

const (
	// CancelModeReversible: cancellation can be undone in place before the paid
	// period ends (Stripe's cancel_at_period_end; Solana, whose renewals only
	// OpenRails pulls; NMI while a deferred delete is still pending).
	CancelModeReversible CancelMode = "reversible"

	// CancelModeDestructive: cancellation tears down the rail-side subscription
	// immediately and cannot be undone (NMI delete_subscription once executed).
	CancelModeDestructive CancelMode = "destructive"

	// CancelModeExternalPortal: the user cancels or resumes in the rail's own
	// consumer portal. No current rail; kept for the API vocabulary.
	CancelModeExternalPortal CancelMode = "external_portal"
)

// CredentialKey is one PSP secret slot on a rail.
// MerchantWritable=false marks operator-only secrets (e.g. the Solana signing
// key): merchant admins may neither write them nor see them in the redacted
// credential-status view.
type CredentialKey struct {
	Name             string
	MerchantWritable bool
	// Required: a PSP of this rail cannot be armed without it.
	Required bool
}

// Descriptor declares one rail's capabilities and metadata. Function fields
// carry per-rail behavior that is a fact of the rail, not deployment wiring.
type Descriptor struct {
	Rail models.Rail

	// Name is the provider's own name, for operators (logs).
	Name string

	// DisplayName is the subscriber-facing name (emails).
	DisplayName string

	// HasPSPs: the rail participates in the operator-declared
	// PSP catalog (billing.psps).
	HasPSPs bool

	// HasRemoteCustomer: the rail has a person-level remote customer object
	// worth a psp_customers row (Stripe cus_*). NMI vaults are minted per card,
	// CCBill keys on subscription_id and Solana on the wallet: none is a
	// customer.
	HasRemoteCustomer bool

	// SupportsChargeSavedMethod: invoice collection may charge a saved method
	// on this rail.
	SupportsChargeSavedMethod bool

	// SupportsPaymentMethodCRUD: OpenRails owns first-party payment-instrument
	// CRUD on this rail. NMI only: its customer vault is the one instrument
	// store OpenRails writes.
	SupportsPaymentMethodCRUD bool

	// OpenRailsDrivenDunning: an OpenRails worker owns the retry timing and
	// models grace access as entitlement windows (NMI, Solana). Stripe drives
	// its own dunning and emits webhooks.
	OpenRailsDrivenDunning bool

	// RemoteDeleteOnTerminalCancel: a terminal cancellation must durably queue
	// deletion of the rail-side recurring schedule or the provider keeps
	// rebilling it. NMI only.
	RemoteDeleteOnTerminalCancel bool

	// AutoBilled reports whether the provider rebills the subscription itself,
	// so the dunning worker must not rebill or terminate it: CCBill always, NMI
	// never. Stripe is false although it rebills itself: the dunning worker
	// never processes Stripe (OpenRailsDrivenDunning=false).
	AutoBilled func(sub *models.Subscription) bool

	// CancelMode classifies how canceling a subscription on this rail
	// behaves. It takes the subscription (never nil) because NMI is reversible
	// only while its deferred delete is pending. Never nil.
	CancelMode func(sub *models.Subscription, now time.Time) CancelMode

	// CancelPortalURL is the rail's external consumer portal for subscription
	// management, set only for CancelModeExternalPortal rails. "" = none.
	CancelPortalURL string

	// CredentialKeys are the rail's PSP secret slots, in display
	// order. Nil = the rail holds no PSP secrets.
	CredentialKeys []CredentialKey

	// SettingKeys are the rail's other non-secret PSP fields, flat beside
	// rail and environment in a PSP document. The typed declarations
	// (billing.NMIPSP, ...) cover exactly these, Fields and CredentialKeys.
	SettingKeys []string

	// OneOffSale: purchase can sell a one-time price on this rail.
	OneOffSale bool

	// NewSubscription is how purchase enrolls a NEW subscription on this rail.
	// Existing and imported agreements keep working regardless.
	NewSubscription NewSubscription

	// ServerCardEntry: the gateway has a server-side card submission path
	// (vault and sale), so non-custodial PSPs on this rail support direct-card
	// pass-through when deployment pci_compliance is saq_d.
	ServerCardEntry bool

	// Environments are the environments a PSP on the rail may declare. The
	// first moves real money and is the default; the rest move none.
	Environments []string

	// AccountFields are the PSP fields naming its account, in the rail's own
	// terms: NMI's gateway_id, Stripe's account_id, CCBill's client_accnum,
	// a Solana PSP's treasury. Joined with "-" they are its account, the
	// identity its id, webhook path and secrets are keyed by.
	AccountFields []string

	// Fields are the PSP's own fields beside rail, environment, archived,
	// secrets and SettingKeys: its account fields first.
	Fields []string

	// AccountCredentialKey is the credential slot that identifies a gateway
	// account for duplicate detection; "" when the rail has none.
	AccountCredentialKey string

	// WebhookSecretKey is the webhook secret slot retained during key rotation
	// as <key>_previous; "" when the rail keeps none.
	WebhookSecretKey string

	// APISettingKeys are the public settings accepted when creating or updating
	// a PSP through the merchant API.
	APISettingKeys []string

	// ValidationCredentialKeys are the credential slots probed when validating
	// a PSP with its provider.
	ValidationCredentialKeys []string

	// ClaimNeedsProof reports whether a merchant's first API claim of an
	// account requires live credential proof (rails whose inbound events route
	// by account id).
	ClaimNeedsProof bool

	// CatalogMissingRetires reports whether the provider answering it has no
	// such plan or price is evidence that it is retired.
	CatalogMissingRetires bool

	// QualifiedFinancialRecovery reports whether provider refresh enforces the
	// applied-watermark financial recovery contract with overlap re-reads and
	// unresolved-finding holds (NMI, Stripe).
	QualifiedFinancialRecovery bool

	// SupportsReversalsPullLane reports whether provider refresh runs a
	// dedicated reversals (refunds/disputes) lane ahead of the full event pull
	// (Stripe).
	SupportsReversalsPullLane bool

	// NormalizeRef canonicalizes a provider subscription identifier on the
	// rail. Nil leaves refs as spelled.
	NormalizeRef func(string) string

	// ValidateCredential applies rail-specific syntax rules to one non-empty
	// credential value. Nil accepts any non-empty value.
	ValidateCredential func(key, value string) error

	// BrowserProfile is the rail's browser-facing purchase contract.
	BrowserProfile *BrowserProfile

	// SellVia is the catalog sell_via channel that must be enabled for
	// non-provider-owned prices to sell on this rail ("" when not checked).
	SellVia catalog.SellVia

	// RequiresFiatCurrency reports whether prices sold on this rail must be
	// denominated in a fiat currency.
	RequiresFiatCurrency bool

	// SupportsCustomerAmount reports whether customer-selected deposit amounts
	// can be charged on this rail.
	SupportsCustomerAmount bool

	// SupportsCalendarMonths reports whether OpenRails-owned prices billed on
	// calendar-month cadences can be sold on this rail.
	SupportsCalendarMonths bool

	// ProviderOwnedOnly reports whether only provider-owned prices (never
	// OpenRails-owned prices) sell on this rail (CCBill).
	ProviderOwnedOnly bool

	// SupportsRecurringCreditGrant reports whether recurring prices carrying a
	// credit_grant can sell on this rail.
	SupportsRecurringCreditGrant bool

	// HostedOneOff reports whether one-off invoices/checkouts may open a
	// provider-hosted checkout page on this rail (Stripe Checkout).
	HostedOneOff bool

	// HostedSubscription reports whether subscriptions may open a
	// provider-hosted signup page on this rail (CCBill FlexForm).
	HostedSubscription bool

	// TierChangeProrationEstimate reports whether a provider-billed tier change
	// preview queries the provider for an estimated proration amount (Stripe).
	TierChangeProrationEstimate bool

	// SupportsCatalogSync reports whether provider prices on this rail can be
	// read back and checked for drift against the provider catalog.
	SupportsCatalogSync bool

	// IsCardRail reports whether this rail processes card-network payments
	// subject to card dispute monitoring programs (NMI, CCBill, Stripe).
	IsCardRail bool

	// BrowserCSP declares the Content-Security-Policy origins this rail's
	// browser fields load from.
	BrowserCSP CSPSources
}

// NewSubscription classifies new-subscription enrollment on a rail.
type NewSubscription string

const (
	// NewSubscriptionNone: the rail never enrolls new subscriptions.
	NewSubscriptionNone NewSubscription = ""
	// NewSubscriptionEngine: OpenRails collects on a saved method it charges.
	NewSubscriptionEngine NewSubscription = "engine"
	// NewSubscriptionOnChainPlan: the subscriber signs into the price's
	// published on-chain plan, which OpenRails then pulls.
	NewSubscriptionOnChainPlan NewSubscription = "on_chain_plan"
	// NewSubscriptionHostedForm: the subscriber signs up on the provider's
	// own payment form (a CCBill FlexForm), and the provider bills it.
	NewSubscriptionHostedForm NewSubscription = "hosted_form"
)

func autoBilledNever(*models.Subscription) bool  { return false }
func autoBilledAlways(*models.Subscription) bool { return true }

func cancelReversible(*models.Subscription, time.Time) CancelMode  { return CancelModeReversible }
func cancelDestructive(*models.Subscription, time.Time) CancelMode { return CancelModeDestructive }

// nmiCancelMode: reversible only while the subscription is canceled or
// scheduled to cancel at period end, its deferred delete_subscription has not
// executed (the River finalizer clears DeletionScheduledAt), and the paid
// period is still ahead.
func nmiCancelMode(sub *models.Subscription, now time.Time) CancelMode {
	if sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd {
		return CancelModeDestructive
	}
	if sub.DeletionScheduledAt == nil || sub.DeletionScheduledAt.IsZero() {
		return CancelModeDestructive
	}
	if sub.CurrentPeriodEndsAt == nil || sub.CurrentPeriodEndsAt.IsZero() || !sub.CurrentPeriodEndsAt.After(now) {
		return CancelModeDestructive
	}
	return CancelModeReversible
}

// stripeCancelMode: a paid-up (active) subscription's cancel sets
// cancel_at_period_end, which a resume undoes; any other's ends it at Stripe
// now, stopping the retries of its open invoice, and nothing undoes that.
func stripeCancelMode(sub *models.Subscription, _ time.Time) CancelMode {
	if sub.Status != models.StatusActive {
		return CancelModeDestructive
	}
	return CancelModeReversible
}

// nmiAutoBilled: NMI never retries a decline, so OpenRails dunning retries
// every NMI schedule. Engine subscriptions are excluded from this worker.
func nmiAutoBilled(sub *models.Subscription) bool {
	return sub == nil
}

func ccbillNormalizeRef(ref string) string {
	return strings.TrimLeft(ref, "0")
}

var ccbillWebhookTokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{32,}$`)

// ValidateCCBillWebhookToken refuses a webhook token shorter than 32
// characters or with any but A-Z, a-z, 0-9, _ and -.
func ValidateCCBillWebhookToken(token string) error {
	if !ccbillWebhookTokenShape.MatchString(token) {
		return errors.New("must be at least 32 characters of A-Z, a-z, 0-9, _ and -")
	}
	return nil
}

// CCBillSubaccountSaltKey returns the Vault secret key for one CCBill
// subaccount's FlexForm salt ("salt.<subacc>").
func CCBillSubaccountSaltKey(subacc string) string {
	return "salt." + strings.TrimSpace(subacc)
}

// ParseCCBillSubaccountSaltKey extracts the digits-only CCBill subaccount
// number from a "salt.<subacc>" secret key.
func ParseCCBillSubaccountSaltKey(key string) (string, bool) {
	key = strings.ToLower(strings.TrimSpace(key))
	subacc, ok := strings.CutPrefix(key, "salt.")
	if !ok || subacc == "" || strings.Trim(subacc, "0123456789") != "" {
		return "", false
	}
	return subacc, true
}

func ccbillValidateCredential(key, value string) error {
	if key == "webhook_token" {
		return ValidateCCBillWebhookToken(value)
	}
	return nil
}

func stripeValidateCredential(key, value string) error {
	switch key {
	case "secret_key":
		if !strings.HasPrefix(value, "sk_") && !strings.HasPrefix(value, "rk_") {
			return errors.New("invalid_format")
		}
	case "webhook_signing_secret", "webhook_signing_secret_thin":
		if !strings.HasPrefix(value, "whsec_") {
			return errors.New("invalid_format")
		}
	}
	return nil
}

// descriptors is the compile-time-complete registry: UNKEYED struct literals,
// so adding a Descriptor field fails to compile until every rail declares it.
// Order is stable and load-bearing (reconcile iterates All()).
var descriptors = []Descriptor{
	{
		models.RailNMI,
		"NMI",         // Name
		"Credit Card", // DisplayName
		true,          // HasPSPs
		false,         // HasRemoteCustomer (vault ids are per-card)
		true,          // SupportsChargeSavedMethod
		true,          // SupportsPaymentMethodCRUD (the customer vault)
		true,          // OpenRailsDrivenDunning
		true,          // RemoteDeleteOnTerminalCancel (or NMI keeps retrying the schedule forever)
		nmiAutoBilled,
		nmiCancelMode,
		"", // CancelPortalURL
		// A custodian's API key is not an NMI credential: it lives under
		// custodians/<kind>/<environment>/<account_id>/api_key.
		[]CredentialKey{{"security_key", true, true}, {"webhook_signing_secret", true, false}},
		[]string{"tokenization_key", "tokenization_url", "dispute_ratio_limit"},
		true,                                // OneOffSale (direct gateway sale)
		NewSubscriptionEngine,               // saved vault card charged by OpenRails
		true,                                // ServerCardEntry (Direct Post customer_vault=add_customer)
		[]string{"live", "test", "sandbox"}, // test: a gateway account in test mode; sandbox: sandbox.nmi.com
		[]string{"gateway_id"},              // the dashboard's Gateway ID
		[]string{"gateway_id", "card_vault"},
		"security_key",               // AccountCredentialKey
		"webhook_signing_secret",     // WebhookSecretKey
		[]string{"tokenization_key"}, // APISettingKeys
		[]string{"security_key"},     // ValidationCredentialKeys
		true,                         // ClaimNeedsProof
		false,                        // CatalogMissingRetires
		true,                         // QualifiedFinancialRecovery
		false,                        // SupportsReversalsPullLane
		nil,                          // NormalizeRef
		nil,                          // ValidateCredential
		&BrowserProfile{
			Flow: BrowserFlowTokenize,
			Settings: []BrowserPublicSetting{
				// The Collect.js browser key. Public by design: it can only mint
				// single-use tokens; charging needs the security_key, a secret
				// that lives in the secret store, not here.
				{Setting: "tokenization_key", Field: "tokenization_key", Required: true},
				{
					Setting: "tokenization_url",
					Field:   "tokenization_url",
					Default: func(environment billing.Environment) string {
						if environment == billing.EnvironmentSandbox {
							return nmiSandboxCollectJSURL
						}
						return DefaultNMICollectJSURL
					},
					Allowed: NMICollectJSURLAllowed,
				},
			},
		},
		catalog.SellViaCard, // SellVia
		true,                // RequiresFiatCurrency
		true,                // SupportsCustomerAmount
		true,                // SupportsCalendarMonths
		false,               // ProviderOwnedOnly
		true,                // SupportsRecurringCreditGrant
		false,               // HostedOneOff
		false,               // HostedSubscription
		false,               // TierChangeProrationEstimate
		true,                // SupportsCatalogSync
		true,                // IsCardRail
		CSPSources{
			ScriptSrc:  nmiCSPOrigins,
			FrameSrc:   nmiCSPOrigins,
			ConnectSrc: nmiCSPOrigins,
			StyleSrc:   nmiCSPOrigins,
			FontSrc:    nmiCSPOrigins,
		},
	},
	{
		models.RailCCBill,
		"CCBill",      // Name
		"Credit Card", // DisplayName
		true,          // HasPSPs
		false,         // HasRemoteCustomer (keys on subscription_id)
		false,         // SupportsChargeSavedMethod
		false,         // SupportsPaymentMethodCRUD (CCBill owns the vault)
		false,         // OpenRailsDrivenDunning (CCBill retries itself)
		false,         // RemoteDeleteOnTerminalCancel (CCBill drives its own lifecycle)
		autoBilledAlways,
		cancelDestructive, // DataLink SMS cancel: no resume API, access rides the paid runway
		"",                // CancelPortalURL (cancels happen on our site)
		// webhook_token is the webhook URL's last segment. Per-subaccount
		// FlexForm salts are stored under secrets["salt.<subacc>"].
		[]CredentialKey{{"datalink_username", true, false}, {"datalink_password", true, false}, {"webhook_token", true, false}},
		[]string{"subaccounts", "default_subaccount", "require_webhook_token", "dispute_ratio_limit"},
		false,                       // OneOffSale
		NewSubscriptionHostedForm,   // an invoice's FlexForm sale; CCBill bills it
		false,                       // ServerCardEntry (CCBill's own page takes the card)
		[]string{"live", "sandbox"}, // sandbox: sandbox-api.ccbill.com
		[]string{"client_accnum"},
		[]string{"client_accnum"},
		"",              // AccountCredentialKey
		"webhook_token", // WebhookSecretKey
		nil,             // APISettingKeys
		[]string{"datalink_username", "datalink_password"}, // ValidationCredentialKeys
		true,                     // ClaimNeedsProof
		true,                     // CatalogMissingRetires
		false,                    // QualifiedFinancialRecovery
		false,                    // SupportsReversalsPullLane
		ccbillNormalizeRef,       // NormalizeRef
		ccbillValidateCredential, // ValidateCredential
		&BrowserProfile{Flow: BrowserFlowRedirect, DisplayName: "CCBill"},
		"",           // SellVia (provider-owned only)
		true,         // RequiresFiatCurrency
		false,        // SupportsCustomerAmount
		false,        // SupportsCalendarMonths
		true,         // ProviderOwnedOnly
		false,        // SupportsRecurringCreditGrant
		false,        // HostedOneOff
		true,         // HostedSubscription
		false,        // TierChangeProrationEstimate
		false,        // SupportsCatalogSync
		true,         // IsCardRail
		CSPSources{}, // BrowserCSP
	},
	{
		models.RailStripe,
		"Stripe", // Name
		"Stripe", // DisplayName
		true,     // HasPSPs
		true,     // HasRemoteCustomer (cus_*)
		true,     // SupportsChargeSavedMethod
		false,    // SupportsPaymentMethodCRUD (Purchase / Billing Portal own instrument mutation)
		false,    // OpenRailsDrivenDunning (Stripe dunning + webhooks)
		false,    // RemoteDeleteOnTerminalCancel (Stripe cancels its own schedule)
		autoBilledNever,
		stripeCancelMode, // cancel_at_period_end while paid up, else ended now
		"",               // CancelPortalURL
		[]CredentialKey{{"secret_key", true, true}, {"webhook_signing_secret", true, true}, {"webhook_signing_secret_thin", true, false}},
		[]string{"publishable_key", "dispute_ratio_limit"},
		true,                     // OneOffSale
		NewSubscriptionEngine,    // saved PaymentMethod charged by OpenRails
		false,                    // ServerCardEntry (Stripe's own fields take the card)
		[]string{"live", "test"}, // test: sk_test_/rk_test_ keys
		[]string{"account_id"},   // acct_...
		[]string{"account_id", "card_vault"},
		"secret_key",                // AccountCredentialKey
		"webhook_signing_secret",    // WebhookSecretKey
		[]string{"publishable_key"}, // APISettingKeys
		[]string{"secret_key"},      // ValidationCredentialKeys
		true,                        // ClaimNeedsProof
		true,                        // CatalogMissingRetires
		true,                        // QualifiedFinancialRecovery
		true,                        // SupportsReversalsPullLane
		nil,                         // NormalizeRef
		stripeValidateCredential,    // ValidateCredential
		// Embedded Elements once its publishable key (public by design) is
		// declared; hosted Checkout redirect without one.
		&BrowserProfile{
			Flow:            BrowserFlowRedirect,
			EmbeddedFlow:    BrowserFlowElements,
			EmbeddedSetting: "publishable_key",
			Settings:        []BrowserPublicSetting{{Setting: "publishable_key", Field: "publishable_key"}},
		},
		catalog.SellViaCard, // SellVia
		true,                // RequiresFiatCurrency
		true,                // SupportsCustomerAmount
		true,                // SupportsCalendarMonths
		false,               // ProviderOwnedOnly
		true,                // SupportsRecurringCreditGrant
		true,                // HostedOneOff
		false,               // HostedSubscription
		true,                // TierChangeProrationEstimate
		true,                // SupportsCatalogSync
		true,                // IsCardRail
		CSPSources{
			ScriptSrc:  []string{"https://js.stripe.com", "https://*.js.stripe.com"},
			FrameSrc:   []string{"https://js.stripe.com", "https://*.js.stripe.com", "https://hooks.stripe.com"},
			ConnectSrc: []string{"https://api.stripe.com"},
		},
	},
	{
		models.RailSolana,
		"Solana", // Name
		"Solana", // DisplayName
		true,     // HasPSPs
		false,    // HasRemoteCustomer (keys on wallet address)
		false,    // SupportsChargeSavedMethod
		false,    // SupportsPaymentMethodCRUD (a wallet is not an instrument we hold)
		true,     // OpenRailsDrivenDunning (recurring pulled by our worker)
		false,    // RemoteDeleteOnTerminalCancel (local cancel cascade stops the cranker)
		autoBilledNever,
		cancelReversible, // OpenRails stops pulling; nothing changes on-chain
		"",               // CancelPortalURL
		// rpc_url: the operator's RPC endpoint, a secret because its URL carries
		// the provider's key. The deployment's cranker signs; no PSP holds a key.
		[]CredentialKey{{"rpc_url", false, false}},
		nil,
		true,                       // OneOffSale (Solana Pay transfer)
		NewSubscriptionOnChainPlan, // subscriber signs the price's on-chain plan
		false,                      // ServerCardEntry (no card)
		[]string{"mainnet", "devnet", "testnet"},
		[]string{"treasury"}, // the address every payment lands in
		[]string{"treasury"},
		"",    // AccountCredentialKey
		"",    // WebhookSecretKey
		nil,   // APISettingKeys
		nil,   // ValidationCredentialKeys
		false, // ClaimNeedsProof
		true,  // CatalogMissingRetires
		false, // QualifiedFinancialRecovery
		false, // SupportsReversalsPullLane
		nil,   // NormalizeRef
		nil,   // ValidateCredential
		// Its browser config (network, chain, mints) is served, fully derived,
		// by GET /solana/config; nothing on the PSP is public.
		&BrowserProfile{Flow: BrowserFlowWallet},
		catalog.SellViaSolana, // SellVia
		false,                 // RequiresFiatCurrency
		false,                 // SupportsCustomerAmount
		false,                 // SupportsCalendarMonths
		false,                 // ProviderOwnedOnly
		false,                 // SupportsRecurringCreditGrant
		false,                 // HostedOneOff
		false,                 // HostedSubscription
		false,                 // TierChangeProrationEstimate
		false,                 // SupportsCatalogSync
		false,                 // IsCardRail
		CSPSources{},          // BrowserCSP
	},
}

var descriptorByRail = func() map[models.Rail]Descriptor {
	m := make(map[models.Rail]Descriptor, len(descriptors))
	for _, d := range descriptors {
		if _, dup := m[d.Rail]; dup {
			panic(fmt.Sprintf("rails: duplicate descriptor for rail %q", d.Rail))
		}
		m[d.Rail] = d
	}
	return m
}()

// Lookup returns the descriptor for a rail. The rail value is normalized
// (lower-cased, trimmed) before matching; unknown rails return ok=false.
func Lookup(rail models.Rail) (Descriptor, bool) {
	d, ok := descriptorByRail[models.Rail(normalize.Lower(string(rail)))]
	return d, ok
}

// All returns every descriptor in stable declaration order.
func All() []Descriptor {
	out := make([]Descriptor, len(descriptors))
	copy(out, descriptors)
	return out
}

// IsNMI reports whether the rail is the NMI gateway.
func IsNMI(rail models.Rail) bool {
	return normalize.Lower(string(rail)) == string(models.RailNMI)
}

// SameRail reports whether two rail identifiers name the same rail.
func SameRail(a, b models.Rail) bool {
	left := normalize.Lower(string(a))
	right := normalize.Lower(string(b))
	return left != "" && left == right
}

// Environments are the environments a PSP on rail may declare, its
// real-money one first; nil for an unknown rail.
func Environments(rail models.Rail) []string {
	d, _ := Lookup(rail)
	return d.Environments
}

// DefaultEnvironment is the environment a PSP on rail declares by omitting
// one: its real-money one. "" for an unknown rail.
func DefaultEnvironment(rail models.Rail) string {
	if environments := Environments(rail); len(environments) > 0 {
		return environments[0]
	}
	return ""
}

// LiveEnvironment reports whether environment moves real money on rail.
func LiveEnvironment(rail models.Rail, environment string) bool {
	return environment != "" && environment == DefaultEnvironment(rail)
}

// Fields are the PSP's own fields on rail beside rail, environment, archived,
// secrets and its setting keys; nil for an unknown rail.
func Fields(rail models.Rail) []string {
	d, _ := Lookup(rail)
	return d.Fields
}

// AccountFields name the PSP fields making up its account on rail.
func AccountFields(rail models.Rail) []string {
	d, _ := Lookup(rail)
	return d.AccountFields
}

// Account joins a PSP's account fields into its account; "" when none is set.
func Account(rail models.Rail, fields map[string]string) string {
	names := AccountFields(rail)
	parts := make([]string, len(names))
	set := false
	for i, name := range names {
		parts[i] = strings.TrimSpace(fields[name])
		set = set || parts[i] != ""
	}
	if !set {
		return ""
	}
	return strings.Join(parts, "-")
}

// AccountParts splits a PSP's account into its account fields.
func AccountParts(rail models.Rail, account string) map[string]string {
	names := AccountFields(rail)
	out := make(map[string]string, len(names))
	if account == "" || len(names) == 0 {
		return out
	}
	for i, part := range strings.SplitN(account, "-", len(names)) {
		out[names[i]] = part
	}
	return out
}

// HasRemoteCustomer reports whether the rail exposes a card-independent remote
// customer object. Unknown rails: false.
func HasRemoteCustomer(rail models.Rail) bool {
	d, ok := Lookup(rail)
	return ok && d.HasRemoteCustomer
}

// IsCardRail reports whether rail processes card-network payments subject to
// card dispute monitoring programs. Unknown rails: false.
func IsCardRail(rail models.Rail) bool {
	d, ok := Lookup(rail)
	return ok && d.IsCardRail
}

// SupportsPSPs reports whether the rail participates in the
// PSP catalog. Unknown rails: false.
func SupportsPSPs(rail models.Rail) bool {
	d, ok := Lookup(rail)
	return ok && d.HasPSPs
}

// CanSellNew reports whether purchase can make a NEW sale of this kind on the
// rail: a one-time purchase, or a new subscription. Unknown rails: false.
func CanSellNew(rail models.Rail, recurring bool) bool {
	d, ok := Lookup(rail)
	if !ok {
		return false
	}
	if !recurring {
		return d.OneOffSale
	}
	return d.NewSubscription != NewSubscriptionNone
}

// SellsOnLocalTerms reports whether the rail charges OpenRails' own price
// terms, so a price needs no provider link to sell on it.
func SellsOnLocalTerms(rail models.Rail) bool {
	return NewSubscriptionFor(rail) == NewSubscriptionEngine
}

// SupportsRecurringCreditGrant reports whether recurring prices carrying a
// credit_grant can sell on the rail. Unknown rails: false.
func SupportsRecurringCreditGrant(rail models.Rail) bool {
	d, ok := Lookup(rail)
	return ok && d.SupportsRecurringCreditGrant
}

// SupportsServerCardEntry reports whether a PSP of this rail may take cards on
// the server. Unknown rails: false.
func SupportsServerCardEntry(rail models.Rail) bool {
	d, ok := Lookup(rail)
	return ok && d.ServerCardEntry
}

// NewSubscriptionFor returns how the rail enrolls new subscriptions.
func NewSubscriptionFor(rail models.Rail) NewSubscription {
	d, _ := Lookup(rail)
	return d.NewSubscription
}

// SupportsPaymentMethodCRUD reports whether OpenRails owns first-party
// payment-instrument CRUD on this rail. Unknown rails: false.
func SupportsPaymentMethodCRUD(rail models.Rail) bool {
	d, ok := Lookup(rail)
	return ok && d.SupportsPaymentMethodCRUD
}

// AutoBilled reports whether the provider rebills the subscription itself
// given its payment method (see Descriptor.AutoBilled). Unknown rails: false.
func AutoBilled(rail models.Rail, sub *models.Subscription) bool {
	d, ok := Lookup(rail)
	return ok && d.AutoBilled(sub)
}

// RemoteDeleteOnTerminalCancel reports whether a terminal cancellation on this
// rail must durably queue deletion of the rail-side recurring schedule.
// Unknown rails: false.
func RemoteDeleteOnTerminalCancel(rail models.Rail) bool {
	d, ok := Lookup(rail)
	return ok && d.RemoteDeleteOnTerminalCancel
}

// CancelModeFor returns the cancellation capability for a subscription. A
// final cancel (models.Subscription.CancelFinal), a nil subscription and an
// unknown rail yield destructive.
func CancelModeFor(sub *models.Subscription, now time.Time) CancelMode {
	if sub == nil || sub.CancelFinal() {
		return CancelModeDestructive
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine {
		return CancelModeReversible
	}
	if d, ok := Lookup(sub.Rail); ok {
		return d.CancelMode(sub, now)
	}
	return CancelModeDestructive
}

// CancelPortalURL returns the rail's external consumer-portal URL ("" = none).
func CancelPortalURL(rail models.Rail) string {
	d, _ := Lookup(rail)
	return d.CancelPortalURL
}

// Name returns the provider's own name for operators; an unknown rail is
// named as spelled.
func Name(rail models.Rail) string {
	if d, ok := Lookup(rail); ok {
		return d.Name
	}
	return string(rail)
}

// DisplayName returns the subscriber-facing rail name. Unknown non-empty rails
// fall back to the upper-cased value; empty stays empty.
func DisplayName(rail models.Rail) string {
	if d, ok := Lookup(rail); ok {
		return d.DisplayName
	}
	clean := strings.TrimSpace(string(rail))
	if clean == "" {
		return ""
	}
	return strings.ToUpper(clean)
}

// CredentialKeys returns the rail's full credential-key set (nil for none).
func CredentialKeys(rail models.Rail) []CredentialKey {
	d, ok := Lookup(rail)
	if !ok {
		return nil
	}
	return d.CredentialKeys
}

// MerchantCredentialKeyNames returns the merchant-writable credential key
// names in declaration order — the keys shown in the merchant-facing
// credential-status view. Nil when the rail has none.
func MerchantCredentialKeyNames(rail models.Rail) []string {
	var out []string
	for _, k := range CredentialKeys(rail) {
		if k.MerchantWritable {
			out = append(out, k.Name)
		}
	}
	return out
}

// CredentialKeyFor returns the rail's credential-key entry by name.
func CredentialKeyFor(rail models.Rail, key string) (CredentialKey, bool) {
	key = strings.ToLower(strings.TrimSpace(key))
	for _, k := range CredentialKeys(rail) {
		if k.Name == key {
			return k, true
		}
	}
	return CredentialKey{}, false
}
