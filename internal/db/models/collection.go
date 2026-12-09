package models

// PurchaseKind is the offer category used by processor routing policies.
// Collections themselves pay invoices and checkout sessions and carry no mode.
type PurchaseKind string

const (
	PurchaseOneOff       PurchaseKind = "one_off"
	PurchaseSubscription PurchaseKind = "subscription"
)

// Collection statuses: a collection is a provider operation
// (provider_intents.status). A payment page or wallet waits in
// OperationRequiresAction; the runner owns the other unfinished statuses.
const (
	OperationRequiresAction = "requires_action"
	OperationSucceeded      = "succeeded"
	OperationFailed         = "failed_terminal"
	OperationExpired        = "expired"
)

// The collections no runner executes: the customer pays on a provider's page
// or from a wallet, and the provider's answer settles them.
const (
	CollectionStripeCheckout = "stripe_checkout"
	CollectionCCBillFlexForm = "ccbill_flexform"
	CollectionSolanaPay      = "solana_pay"
)

// PSP routing policy sources: the trace names who decided.
const (
	// PSPRoutingPolicyExplicit: the request named the PSP. Honoured
	// verbatim — an explicitly named processor is NEVER silently switched,
	// because the browser has already committed to that rail's flow.
	PSPRoutingPolicyExplicit = "explicit"
	// PSPRoutingPolicyMerchant: a declared merchant routing rule matched.
	PSPRoutingPolicyMerchant = "merchant"
	// PSPRoutingPolicyDefault: no policy declared (or none matched) — the
	// built-in preference order decided.
	PSPRoutingPolicyDefault = "default"
)

// PSP routing skip classes: why a candidate ahead of the winner was
// passed over. Pre-charge availability only: a decline never re-routes.
const (
	// PSPRoutingSkipUnknownSelector: not a declared PSP key or rail kind.
	PSPRoutingSkipUnknownSelector = "unknown_selector"
	// PSPRoutingSkipAmbiguousSelector: a bare rail kind with more than one
	// armed PSP; the selector must name the PSP key.
	PSPRoutingSkipAmbiguousSelector = "ambiguous_selector"
	// PSPRoutingSkipNotArmed: no active non-archived psps row.
	PSPRoutingSkipNotArmed = "not_armed"
	// PSPRoutingSkipCredentialsMissing: armed, but the credentials the rail
	// needs to charge are absent or malformed.
	PSPRoutingSkipCredentialsMissing = "credentials_missing"
	// PSPRoutingSkipLinkMissing: the price has no object this PSP sells it
	// through: a CCBill FlexForm, a Solana plan.
	PSPRoutingSkipLinkMissing = "link_missing"
	// PSPRoutingSkipNotSoldVia: the price's sell_via leaves out this PSP's
	// method (card, solana).
	PSPRoutingSkipNotSoldVia = "not_sold_via"
	// PSPRoutingSkipNotTakingNewPayments: the PSP's Takes new payments is
	// off.
	PSPRoutingSkipNotTakingNewPayments = "not_taking_new_payments"
	// PSPRoutingSkipProviderPrice: a provider price, which sells only through
	// its own provider and only when that provider still sells new (CCBill).
	PSPRoutingSkipProviderPrice = "provider_price"
	// PSPRoutingSkipModeUnsupported: the rail cannot serve this checkout
	// mode for this price: the rail registry says it cannot make this kind of
	// new sale (CCBill new subscriptions).
	PSPRoutingSkipModeUnsupported = "mode_unsupported"
	// PSPRoutingSkipCurrencyUnsupported means this rail cannot charge the price denomination.
	PSPRoutingSkipCurrencyUnsupported = "currency_unsupported"
	// PSPRoutingSkipPostureDisarmed: the PSP's credentials failed their
	// posture verification, so its mutations are refused.
	PSPRoutingSkipPostureDisarmed = "posture_disarmed"
	// PSPRoutingSkipServiceUnavailable: the runtime service backing the
	// rail is not wired in this deployment.
	PSPRoutingSkipServiceUnavailable = "service_unavailable"
	// PSPRoutingSkipResolveFailed: the selector could not be resolved at
	// all (backend error). Fail closed: skip, never guess.
	PSPRoutingSkipResolveFailed = "resolve_failed"
)
