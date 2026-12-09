package billing

import (
	"time"
)

// Rail is a gateway kind: the technology a PSP runs on.
type Rail string

const (
	RailNMI    Rail = "nmi"
	RailCCBill Rail = "ccbill"
	RailStripe Rail = "stripe"
	RailSolana Rail = "solana"
)

// Environment is a PSP's environment, its rail's own (RailDefinition.Environments);
// omitted, it is the rail's real-money one.
type Environment string

const (
	// EnvironmentLive moves real money on nmi, stripe and ccbill.
	EnvironmentLive Environment = "live"
	// EnvironmentTest is the provider's own system moving no money: an NMI
	// account in test mode, Stripe test keys.
	EnvironmentTest Environment = "test"
	// EnvironmentSandbox is the provider's separate sandbox system:
	// sandbox.nmi.com, CCBill's sandbox.
	EnvironmentSandbox Environment = "sandbox"
	// EnvironmentMainnet is Solana's real-money network.
	EnvironmentMainnet Environment = "mainnet"
	// EnvironmentDevnet is Solana's devnet.
	EnvironmentDevnet Environment = "devnet"
	// EnvironmentTestnet is Solana's testnet.
	EnvironmentTestnet Environment = "testnet"
)

// PSP is one merchant account on a rail: nmi-primary and nmi-backup are two PSPs on
// nmi. Its rail decides its fields (RailDefinition). Credential values are
// never returned.
type PSP struct {
	ID PSPID `json:"id"`
	// Key is the merchant's name for the PSP: the key a price's psps and
	// purchase's payment.rail name it by. A key names one PSP for good.
	Key  string `json:"key"`
	Rail Rail   `json:"rail"`
	// Environment is the rail's own (RailDefinition.Environments): nmi live,
	// test or sandbox; stripe live or test; ccbill live or sandbox; solana
	// mainnet, devnet or testnet. Live and mainnet move real money.
	Environment Environment `json:"environment"`
	// Archived PSPs are historical-only: all reads and writes to the provider
	// stop immediately. To stop only new checkouts while keeping existing
	// subscriptions running, turn TakesNewPayments off instead.
	Archived bool `json:"archived"`
	// Deletable is true when the PSP has no tied subscriptions, payments,
	// invoices, checkouts, webhooks, or other billing history and can be
	// permanently deleted via DELETE /v1/psps/{id}.
	Deletable bool `json:"deletable,omitempty"`
	// TakesNewPayments: routing sends new checkouts to it. Off, its
	// subscriptions still renew, and refunds and webhooks still work; a PSP
	// added with CreatePSP starts off.
	TakesNewPayments bool `json:"takes_new_payments"`
	// OpenObligations counts the subscriptions and operations still bound to
	// the PSP; an archived PSP with none is drained.
	OpenObligations int64 `json:"open_obligations"`
	// Armed is whether new payments can use it: it is live and its full
	// credential set resolves, as purchase asks. Customers' payment pages
	// offer armed PSPs alone.
	Armed bool `json:"armed"`
	// Status is what its configuration lets it do; StatusReason says why it
	// is not active: the credential not set, or what the provider's check
	// found.
	Status       PSPStatus `json:"status"`
	StatusReason *string   `json:"status_reason"`
	// Freshness is how far OpenRails' record of the PSP is complete.
	Freshness PSPFreshness `json:"freshness"`
	PSPFields
	// CardStorageOptions are where the PSP may store the cards it takes, the
	// values its CardVault can name: "" (its own vault) first, then each
	// declared card vault of its environment whose cards its rail charges,
	// then PlatformCardVault when the deployment has a hosted vault for it.
	// Null when its rail stores no cards.
	CardStorageOptions []string                 `json:"card_storage_options"`
	Credentials        map[string]PSPCredential `json:"credentials"`
	// WebhookSecretRing holds the PSP's rotating webhook signing secret or token
	// (active current entry and any unexpired retiring entries). Entry values are
	// omitted for write-only provider signing secrets (e.g. NMI, Stripe) and
	// populated for CCBill webhook tokens. Omitted when no webhook secret is
	// configured or the rail has none.
	WebhookSecretRing *SecretRing `json:"webhook_secret_ring,omitempty"`
	// Revision advances with every change; an update may name the revision
	// it read.
	Revision  int64     `json:"revision"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PSPStatus is what a PSP's configuration lets it do.
type PSPStatus string

const (
	// PSPStatusActive: its credentials are set and its provider accepted them.
	PSPStatusActive PSPStatus = "active"
	// PSPStatusNotConfigured: a credential or setting it needs is missing, so
	// nothing reads or charges through it.
	PSPStatusNotConfigured PSPStatus = "not_configured"
	// PSPStatusCredentialsRejected: its provider refused its credentials, or
	// they belong to another account or environment.
	PSPStatusCredentialsRejected PSPStatus = "credentials_rejected"
	// PSPStatusDraining: retained for wire compatibility; archived PSPs stop all
	// reads and writes immediately and report PSPStatusArchived. To drain while
	// stopping new checkouts, set TakesNewPayments to false instead.
	PSPStatusDraining PSPStatus = "draining"
	// PSPStatusArchived: archived (historical-only); all provider reads and
	// writes are paused until unarchived.
	PSPStatusArchived PSPStatus = "archived"
)

// PSPAccount is a PSP's account in its rail's own terms
// (RailDefinition.AccountFields); a PSP sets only its rail's. On card rails it
// never changes; on solana UpdatePSP may move a PSP's key to a new Treasury.
type PSPAccount struct {
	// GatewayID is an NMI PSP's account: the dashboard's Gateway ID.
	GatewayID string `json:"gateway_id,omitempty"`
	// AccountID is a Stripe PSP's account, acct_….
	AccountID string `json:"account_id,omitempty"`
	// ClientAccnum is a CCBill PSP's client account number.
	ClientAccnum string `json:"client_accnum,omitempty"`
	// Treasury is a Solana PSP's account: the address every payment to the
	// merchant lands in.
	Treasury string `json:"treasury,omitempty"`
}

// Fields are the account's fields by name.
func (a PSPAccount) Fields() map[string]string {
	return map[string]string{"gateway_id": a.GatewayID, "account_id": a.AccountID, "client_accnum": a.ClientAccnum, "treasury": a.Treasury}
}

// CCBillSubaccount describes one configured subaccount on a CCBill PSP.
// Salt values are write-only and never returned.
type CCBillSubaccount struct {
	Subaccount     string `json:"subaccount"`
	Default        bool   `json:"default"`
	SaltConfigured bool   `json:"salt_configured"`
}

// CCBillSubaccountParams configures one subaccount on a CCBill PSP during
// CreatePSP or UpdatePSP. On UpdatePSP, omitting Salt (nil) with ClearSalt
// false preserves an existing salt; setting Salt writes or rotates it;
// setting ClearSalt removes it. Salt and ClearSalt cannot both be set.
type CCBillSubaccountParams struct {
	Subaccount string  `json:"subaccount"`
	Default    bool    `json:"default,omitempty"`
	Salt       *string `json:"salt,omitempty"`
	ClearSalt  bool    `json:"clear_salt,omitempty"`
}

// PSPFields are a PSP's own non-secret fields. A rail takes its own:
// gateway_id, card_vault, tokenization_key and tokenization_url on nmi;
// account_id and publishable_key on stripe; client_accnum and subaccounts on
// ccbill; treasury on solana.
type PSPFields struct {
	PSPAccount
	// CardVault is where the PSP stores the cards it takes: a declared
	// card vault's key, or PlatformCardVault for the hosted vault; empty when
	// the PSP holds its own.
	CardVault string `json:"card_vault,omitempty"`
	// TokenizationKey is NMI's public Collect.js key; TokenizationURL
	// overrides the script URL.
	TokenizationKey string `json:"tokenization_key,omitempty"`
	TokenizationURL string `json:"tokenization_url,omitempty"`
	// PublishableKey is Stripe's public key for embedded Elements.
	PublishableKey string `json:"publishable_key,omitempty"`
	// Subaccounts lists the CCBill subaccounts managed under this account,
	// marking which one is the default checkout subaccount and whether each has
	// a FlexForm salt configured.
	Subaccounts []CCBillSubaccount `json:"subaccounts,omitempty"`
}

// PSPCredential is one credential slot of a PSP: its state, never its value.
// Required: the PSP is not configured without it.
type PSPCredential struct {
	Configured bool `json:"configured"`
	Required   bool `json:"required"`
	// ValidatedAt is when the provider last accepted the credential; null
	// when it was never checked.
	ValidatedAt *time.Time `json:"validated_at"`
}

// PSPListParams filters ListPSPs. Archived nil lists both states. IDs instead
// reads 1 to MaxBatchItems named PSPs in one page, in any state or
// environment; unknown ones are absent.
type PSPListParams struct {
	IDs      []PSPID `form:"ids,comma"`
	Rail     Rail    `form:"rail"`
	Archived *bool   `form:"archived"`
	PageRequest
}

// CreatePSPParams arms a new PSP. Its rail decides its fields: its account
// fields (RailDefinition.AccountFields), and the settings nmi
// (tokenization_key), stripe (publishable_key) and ccbill (subaccounts) take.
// Environment is the rail's own; omitted, its real-money one. Credentials are
// write-only and are checked with the provider, against the environment, before
// anything is stored. The new PSP takes no new payments until UpdatePSP turns
// TakesNewPayments on. Repeating a create that took effect returns the PSP it
// made.
type CreatePSPParams struct {
	Key         string      `json:"key"`
	Rail        Rail        `json:"rail"`
	Environment Environment `json:"environment,omitempty"`
	// CardVault is where the PSP stores the cards it takes, one of its
	// CardStorageOptions; empty keeps them in its own vault.
	CardVault string `json:"card_vault,omitempty"`
	PSPAccount
	TokenizationKey string                   `json:"tokenization_key,omitempty"`
	PublishableKey  string                   `json:"publishable_key,omitempty"`
	Subaccounts     []CCBillSubaccountParams `json:"subaccounts,omitempty"`
	Credentials     map[string]string        `json:"credentials"`
}

// UpdatePSPParams changes a PSP's public keys, updates a Solana PSP's treasury
// wallet address, rotates or clears its credentials, updates CCBill subaccounts
// and per-subaccount salts, or archives/restores it. ExpectedRevision, when
// set, is the revision the caller read: a PSP changed since is refused with
// revision_mismatch. Omitted credentials and keys keep their values; an empty
// key removes it.
type UpdatePSPParams struct {
	ExpectedRevision *int64 `json:"expected_revision"`
	// Treasury changes a Solana PSP's treasury wallet address (the Solana
	// public key where customer payments are received). Only valid on solana
	// PSPs; changing it moves the PSP key to a new PSP identity for the new
	// address while preserving historical records on the superseded one.
	// One-time payments use the new wallet immediately; existing subscriptions
	// keep renewing on their published on-chain plans, and existing recurring
	// Solana prices need new plans published for the new wallet.
	Treasury        *string                  `json:"treasury,omitempty"`
	TokenizationKey *string                  `json:"tokenization_key,omitempty"`
	PublishableKey  *string                  `json:"publishable_key,omitempty"`
	Subaccounts     []CCBillSubaccountParams `json:"subaccounts,omitempty"`
	Credentials     map[string]string        `json:"credentials"`
	// ClearCredentials removes stored Vault credential values for the named
	// merchant-writable slots without archiving the PSP. Omitted slots keep
	// their values. Clearing a required account credential (security_key,
	// secret_key) transitions the PSP back to not_configured, turns
	// takes_new_payments off, and pauses provider reads and writes until new
	// credentials are saved. Clearing a webhook signing secret or token stops
	// webhook verification (retiring any active overlap) and unbinds any
	// managed webhook endpoint; clearing only Stripe's webhook_signing_secret
	// while secret_key stays configured triggers managed webhook
	// reconciliation. A slot cannot appear in both Credentials and
	// ClearCredentials in the same request.
	ClearCredentials []string `json:"clear_credentials,omitempty"`
	// CardVault changes where the PSP stores the cards it takes next, one of
	// its CardStorageOptions; empty selects its own vault. It moves no saved
	// card: existing cards and subscriptions keep where they are.
	CardVault *string `json:"card_vault,omitempty"`
	// TakesNewPayments turns new checkouts through the PSP on or off. Off,
	// its subscriptions still renew, and refunds and webhooks still work.
	TakesNewPayments *bool `json:"takes_new_payments,omitempty"`
	// RevokeWebhookSecretID removes one retiring webhook signing secret or
	// token from the PSP's rotating ring before its expiry. It only revokes
	// retiring entries; use Credentials or ClearCredentials to rotate or clear
	// the current secret.
	RevokeWebhookSecretID string `json:"revoke_webhook_secret_id,omitempty"`
	// Archived archives (true) or unarchives (false) the PSP; omitted keeps
	// its state. It goes alone in its request and makes no provider call.
	// Archiving stops all reads and writes to the provider immediately while
	// preserving historical records; the last active PSP on its rail archives
	// only with AllowLast, and new purchase on the rail stops. To stop only
	// new checkouts while keeping existing subscriptions running, turn
	// TakesNewPayments off instead. Unarchiving restores the PSP with
	// TakesNewPayments off and triggers automatic catch-up from known_through.
	Archived  *bool `json:"archived,omitempty"`
	AllowLast bool  `json:"allow_last"`
}

// RailDefinition is a rail a merchant can arm a PSP on: the fields and
// credentials a PSP on it takes over the API, and its environments.
type RailDefinition struct {
	Rail        Rail   `json:"rail"`
	DisplayName string `json:"display_name"`
	// AccountFields name a PSP's account in the rail's own terms: gateway_id
	// on nmi, account_id on stripe, client_accnum on ccbill, treasury on
	// solana. A create requires each.
	AccountFields []string `json:"account_fields"`
	// Fields are the other PSP fields a create takes.
	Fields         []string `json:"fields"`
	CredentialKeys []string `json:"credential_keys"`
	// Environments are the environments a PSP on the rail may declare, its
	// real-money one, the default, first.
	Environments []Environment `json:"environments"`
}

// PreviewPSPRoutingParams asks which PSP a purchase for a price would use.
// PSP names one explicitly (a PSP key); empty asks what the merchant's
// routing picks.
type PreviewPSPRoutingParams struct {
	PriceID PriceID `json:"price_id"`
	PSP     string  `json:"psp"`
}

// PSPRoutingPreview is the routing decision a purchase would get, and why
// every other PSP was passed over. Nothing is created.
type PSPRoutingPreview struct {
	// Policy is who decided: explicit, merchant or default.
	Policy string `json:"policy"`
	// Rule is the index of the merchant routing rule that matched.
	Rule *int `json:"rule"`
	// PSP is the chosen PSP's key; null when none was eligible.
	PSP        *string               `json:"psp"`
	Rail       *Rail                 `json:"rail"`
	Mode       *string               `json:"mode"`
	Candidates []PSPRoutingCandidate `json:"candidates"`
}

// PSPRoutingCandidate is one PSP routing considered.
type PSPRoutingCandidate struct {
	PSP  string `json:"psp"`
	Rail Rail   `json:"rail"`
	// Skip says why the PSP was passed over; null when it was eligible.
	Skip *string `json:"skip"`
}
