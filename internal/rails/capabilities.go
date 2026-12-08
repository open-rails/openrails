package rails

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/providerposture"
)

// PSPTarget identifies one merchant PSP for rail capabilities without
// depending on internal/merchants.
type PSPTarget struct {
	MerchantID  billing.MerchantID
	ID          uuid.UUID
	Key         string
	Rail        models.Rail
	Environment string
	AccountID   string
	CardVault   string
	Declared    bool
	Settings    map[string]any
	Secrets     map[string]string
}

// PostureResult is what PostureVerifier.VerifyPosture found for a PSP.
type PostureResult struct {
	// Status and Check are registered with the runtime's posture tracker when
	// Tracked is true.
	Status  providerposture.Status
	Check   providerposture.Check
	Tracked bool
	// Settled reports whether the check reached a settled outcome (no
	// background retry needed) when Tracked is false.
	Settled bool
	// Armed reports whether an untracked settled PSP may write (e.g., a
	// non-live loopback fixture or nil-RPC Solana). When false (e.g., CCBill
	// sandbox), mutations remain refused.
	Armed bool
	// CredentialsUnavailable marks a credential read error (distinct from a
	// transient provider/RPC unavailability).
	CredentialsUnavailable bool
	// Notice, when non-empty, is logged once per PSP at info level.
	Notice string
}

// PostureVerifier proves a PSP's credentials against its declared environment.
type PostureVerifier interface {
	VerifiesPosture(environment string) bool
	ProbeWrites(environment string) bool
	VerifyPosture(ctx context.Context, target PSPTarget) (PostureResult, error)
	// CheckHeld reports whether the PSP's credentials prevent its writes
	// (missing or unreadable).
	CheckHeld(ctx context.Context, target PSPTarget) (held bool, err error)
}

// CredentialProbeRequest carries a candidate PSP's identity and secrets for a
// read-only credential check with its provider.
type CredentialProbeRequest struct {
	MerchantID  billing.MerchantID
	PSPID       uuid.UUID
	Environment string
	AccountID   string
	CardVault   string
	Secrets     map[string]string
}

// CredentialValidator applies rail-specific syntax rules to one credential.
type CredentialValidator interface {
	ValidateCredentialValue(key, value string) error
}

// CredentialProber verifies candidate PSP credentials with the provider,
// read-only.
type CredentialProber interface {
	CredentialValidator
	// ProbeCredentials checks the candidate PSP's credentials with the
	// provider. probed=false, err=nil means the credentials needed for probing
	// were not supplied.
	ProbeCredentials(ctx context.Context, req CredentialProbeRequest) (probed bool, err error)
}

// CredentialFingerprinter names the credential slot that identifies a rail's
// gateway account for duplicate detection.
type CredentialFingerprinter interface {
	AccountCredentialKey() string
}

// WebhookOverlapMatcher names the webhook secret slot retained during key
// rotation and its previous-secret slot.
type WebhookOverlapMatcher interface {
	WebhookSecretKey() string
	PreviousWebhookSecretKey() string
}

// BrowserPublicSetting is ONE PSP settings key that is public by nature and
// may therefore be served to an unauthenticated browser.
type BrowserPublicSetting struct {
	// Setting is the key on the PSP's settings.
	Setting string
	// Field is the wire name in the response's config object.
	Field string
	// Required: a PSP missing this value cannot be driven from a browser, so
	// the whole PSP is omitted rather than advertised half-configured: never
	// invent a value, never advertise a broken one.
	Required bool
	// Default is a DECLARED constant used when the merchant did not override
	// it. Only legitimate where the value is a property of the rail, not of the
	// merchant (NMI's Collect.js URL). "" = no default.
	Default string
	// Allowed, when set, accepts a configured value; anything else is served
	// as Default. Script URLs a browser loads are never merchant-arbitrary.
	Allowed func(string) bool
}

// BrowserProfile is a rail's browser-facing purchase contract. Its Settings
// are THE WHITELIST: the only path by which anything stored on a PSP reaches
// an unauthenticated response. The projection never ranges over a settings
// map, it only asks for the keys named here, so a settings key added
// anywhere else, or any merchant secret, is private by default. A custody
// block carries the custodian's tenant id in the same map as the public keys.
type BrowserProfile struct {
	Flow     string
	Settings []BrowserPublicSetting
	// EmbeddedFlow replaces Flow once the public setting EmbeddedSetting is
	// declared: the browser can then drive the PSP's own embedded fields.
	EmbeddedFlow    string
	EmbeddedSetting string
	// DisplayName names the PSP to the paying customer when it is not the
	// rail's subscriber-facing name: the page they are sent to.
	DisplayName string
}

// BrowserProfileProvider returns a rail's browser-facing purchase profile.
type BrowserProfileProvider interface {
	BrowserProfile() (BrowserProfile, bool)
}

// CatalogPrice is a plan or price as its provider states it: an NMI plan, a
// Stripe price. Subscriptions carry one as they state their plan (an import
// stages it, an orphan record keeps it), so it is also JSON.
type CatalogPrice struct {
	Ref string `json:"ref"`
	// ProductRef is a Stripe price's product.
	ProductRef string `json:"product_ref,omitempty"`
	Name       string `json:"name,omitempty"`
	// Amount is the decimal major-unit amount the provider states, "" when
	// it states no fixed one. Currency is "" where the provider names none
	// (NMI).
	Amount   string `json:"amount,omitempty"`
	Currency string `json:"currency,omitempty"`
	// At most one interval is set.
	IntervalHours  int `json:"interval_hours,omitempty"`
	IntervalMonths int `json:"interval_months,omitempty"`
	// Retired: the provider no longer sells it (inactive, gone, or its
	// Stripe product is). It keeps resolving and billing.
	Retired bool `json:"retired,omitempty"`
	// CreatedAt is when the provider made it (Stripe), zero when unstated.
	CreatedAt time.Time `json:"-"`
}

// Stated is the price as a subscription states it: its terms, not whether its
// provider still sells it.
func (p CatalogPrice) Stated() CatalogPrice {
	p.Retired = false
	return p
}

// Terms are the price's terms as the wire states them.
func (p CatalogPrice) Terms() *billing.ProviderCatalogTerms {
	t := &billing.ProviderCatalogTerms{}
	if p.Amount != "" {
		t.StatedAmount = new(p.Amount)
	}
	if p.Currency != "" {
		t.Currency = new(catalog.Currency(p.Currency))
	}
	if p.IntervalHours > 0 {
		t.BillingIntervalHours = new(p.IntervalHours)
	}
	if p.IntervalMonths > 0 {
		t.BillingIntervalMonths = new(p.IntervalMonths)
	}
	return t
}

// CatalogReader reads one PSP's catalog with read-only clients.
type CatalogReader interface {
	// Prices are every price the provider lists, inactive ones included.
	Prices(ctx context.Context) ([]CatalogPrice, error)
	// Price reads one by id; found is false only when the provider answers
	// it has none.
	Price(ctx context.Context, ref string) (CatalogPrice, bool, error)
}

// CatalogReaderProvider constructs a read-only CatalogReader for a PSP.
type CatalogReaderProvider interface {
	NewCatalogReader(ctx context.Context, target PSPTarget) (CatalogReader, error)
}

// ImportFacts maps identity fact names to distinct normalized values for a
// staged import record.
type ImportFacts map[string][]string

// Add records distinct non-empty values under name, lower-casing emails.
func (f ImportFacts) Add(name string, values ...string) {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if name == "email" {
			v = strings.ToLower(v)
		}
		if !slices.Contains(f[name], v) {
			f[name] = append(f[name], v)
		}
	}
}

// ImportRecord is one provider object read by an ImportSource during a PSP
// import pull.
type ImportRecord struct {
	Kind            billing.PSPImportRecordKind
	Ref             string
	CustomerRef     string
	SubscriptionRef string
	OccurredAt      time.Time
	Facts           ImportFacts
	Data            any
	// Merge fills a record other reads also fill: its data and facts replace
	// only their own keys.
	Merge bool
}

// ImportSource reads one PSP's roster and history for staging. Implementations
// only read: list, report and get calls on a read-only client.
type ImportSource interface {
	// Roster reads the PSP's customers and live subscriptions now.
	Roster(ctx context.Context) ([]ImportRecord, error)
	// History reads the transactions in [since, until). The last window ends
	// at the pull: a provider that selects by last change reads through now.
	History(ctx context.Context, since, until time.Time, last bool) ([]ImportRecord, error)
}

// WindowedImportSource is optionally implemented by an ImportSource that pulls
// history in a custom window duration (e.g. CCBill's 24h DataLink day).
type WindowedImportSource interface {
	ImportSource
	HistoryWindow() time.Duration
}

// DisputeImportSource is optionally implemented by an ImportSource that reads
// provider disputes filed in [since, until).
type DisputeImportSource interface {
	ImportSource
	Disputes(ctx context.Context, since, until time.Time) ([]json.RawMessage, error)
}

// ImportSourceOptions carries per-pull options from Importer to
// ImportSourceProvider.
type ImportSourceOptions struct {
	Now func() time.Time
	// WireClient carries an optional test seam callback (e.g. DataLink wiring).
	WireClient any
}

// ImportSourceProvider constructs a read-only ImportSource for a PSP.
type ImportSourceProvider interface {
	NewImportSource(ctx context.Context, target PSPTarget, opts ImportSourceOptions) (ImportSource, error)
	// RequiresPlausibleRoster reports whether the pull must check the roster
	// size against the local live book before trusting absence.
	RequiresPlausibleRoster() bool
	// IsCredentialsRejected reports whether err represents the provider
	// rejecting the PSP's credentials during an import pull.
	IsCredentialsRejected(err error) bool
}

// WebhookTargetKind identifies whether a webhook routes to a PSP or a
// custodian.
type WebhookTargetKind string

const (
	WebhookTargetPSP       WebhookTargetKind = "psp"
	WebhookTargetCustodian WebhookTargetKind = "custodian"
)

// WebhookRequest carries the raw HTTP webhook request data into a
// WebhookIngestor without importing internal/http/request.
type WebhookRequest struct {
	RouteAccountID string
	URLToken       string
	ClientIP       string
	QueryEventType string
	Headers        http.Header
	Body           []byte
}

// WebhookCandidate identifies one candidate PSP or custodian resolved by
// account identity.
type WebhookCandidate struct {
	ID          uuid.UUID
	MerchantID  billing.MerchantID
	Rail        string
	Environment string
	AccountID   string
}

// WebhookCheckResult is the outcome of verifying a webhook delivery against
// one candidate PSP or custodian.
type WebhookCheckResult struct {
	// Verified is what the check found (the delivery and the secret or
	// credentials that verified it), handed to TieBreak and Prepare.
	Verified any
	// Keyed: the candidate declares a secret to check with. Mismatch: only
	// the signature failed, made with another secret. Veto: the delivery is
	// refused for every candidate, never handed to a sibling.
	Keyed    bool
	Mismatch bool
	Veto     bool
	// Err is why the delivery did not verify; nil when it did.
	Err error
}

// WebhookRefusal describes an HTTP refusal returned by a WebhookIngestor.
type WebhookRefusal struct {
	// RejectAsUnknown instructs the handler to respond with the generic
	// unresolved-webhook rejection.
	RejectAsUnknown bool
	// HTTPStatus, when non-zero, overrides the default status inferred from Code.
	HTTPStatus int
	ErrorType  billing.ErrorType
	Code       billing.ErrorCode
	Message    string
	// Rejected marks an authentication/signature failure for WebhookLiveness.
	Rejected bool
}

// WebhookDispatchMessage is the verified envelope handed to WebhookDispatcher /
// WebhookIngestor.Apply.
type WebhookDispatchMessage struct {
	Source             string
	EventID            string
	EventType          string
	Payload            []byte
	IPAddress          string
	Signature          string
	SigningSecret      string
	SignatureValid     *bool
	ReceivedAt         time.Time
	PspID              string
	CustodianAccountID string
}

// WebhookIngestor owns the webhook ingestion and dispatch lifecycle for one
// rail or custodian event source.
type WebhookIngestor interface {
	WebhookSource() models.EventSource
	TargetKind() WebhookTargetKind
	MaxBodyBytes() int64
	// AcceptsURLToken: the delivery may carry a token as the URL's last path
	// segment and names its event type in the URL query (CCBill).
	AcceptsURLToken() bool
	// AllowSource checks transport-level source restrictions (e.g. IP
	// allowlists) before reading the body. nil allows the request.
	AllowSource(ctx context.Context, req WebhookRequest) *WebhookRefusal
	// ExtractAccountID parses the account identity from the payload before
	// candidate lookup. Empty accountID with nil refusal means routing uses
	// RouteAccountID directly.
	ExtractAccountID(req WebhookRequest) (accountID string, extracted any, refusal *WebhookRefusal)
	// CheckCandidate authenticates the delivery against one candidate. An
	// infrastructure error (e.g. config store unavailable) is returned as err.
	CheckCandidate(ctx context.Context, req WebhookRequest, candidate WebhookCandidate) (WebhookCheckResult, error)
	// TieBreak reports whether candidate matches the delivery when multiple
	// candidates verified it. Implementations without tie-breaking return true
	// so ambiguity fails closed.
	TieBreak(candidate WebhookCandidate, verified any) bool
	// MapRefusal turns the error of a delivery no candidate verified into an
	// HTTP refusal.
	MapRefusal(ctx context.Context, err error) WebhookRefusal
	// Prepare runs post-pinning work (e.g. thin-event hydration) and constructs
	// the dispatch message.
	Prepare(ctx context.Context, req WebhookRequest, candidate WebhookCandidate, extracted, verified any) (WebhookDispatchMessage, *WebhookRefusal)
	// Apply dispatches a verified webhook message through the caller's
	// dispatcher (typed as any to keep Layer 0 free of a webhooks import).
	Apply(ctx context.Context, dispatcher any, msg WebhookDispatchMessage) error
}

// OrphanEventReplayer replays a kept orphan provider event once its object is
// recorded.
type OrphanEventReplayer interface {
	ReplayOrphan(ctx context.Context, dispatcher any, eventType, key string, body json.RawMessage) error
}

// RefNormalizer canonicalizes a provider subscription identifier on the rail.
type RefNormalizer interface {
	NormalizeRef(ref string) string
}

// BillingPortalProvider opens a customer-facing billing portal session hosted
// by the rail.
type BillingPortalProvider interface {
	CreateBillingPortalSession(ctx context.Context, customerID, returnURL string) (string, error)
}

// SubscriptionConvergeRequest identifies one provider subscription to fetch
// and converge locally.
type SubscriptionConvergeRequest struct {
	MerchantID            uuid.UUID
	PSPID                 uuid.UUID
	Rail                  string
	SubscriptionReference string
	EventType             string
	EventCreated          int64
}

// SubscriptionConverger fetches current provider truth for one subscription
// and converges local state. env carries the caller's domain collaborators
// (typed as any to keep Layer 0 free of domain module imports).
type SubscriptionConverger interface {
	ConvergeSubscription(ctx context.Context, env any, req SubscriptionConvergeRequest) (uuid.UUID, error)
}

// ChargebackAttacher attaches an unmatched provider chargeback case to the
// operator-identified charge and applies its ledger and lifecycle effects.
type ChargebackAttacher interface {
	AttachChargeback(ctx context.Context, dispatcher any, disputeID, paymentID uuid.UUID, actor, reason string) error
}

// ManagedWebhookParams carries the inputs for reconciling a rail's managed
// webhook endpoint on one PSP.
type ManagedWebhookParams struct {
	Config              *billing.Config
	MerchantID          billing.MerchantID
	PSPID               uuid.UUID
	ProviderEnvironment string
	AccountID           string
	Database            string
	// WritesLimited reports whether the merchant's write posture is below full.
	WritesLimited bool
	// WritesLimitedReason explains why writes are held when WritesLimited is true.
	WritesLimitedReason string
	Now                 time.Time
	AllowRetire         bool
	RetireOverlap       time.Duration
	ReplicaPublicURLs   []string
}

// ForeignWebhookEndpoint identifies a managed endpoint belonging to another
// OpenRails database on the same provider account. Incident evidence stores
// it: its spellings never change.
type ForeignWebhookEndpoint struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	Database string `json:"openrails_database"`
}

// SupersededWebhookEndpoint is a managed endpoint that a newer one replaced.
type SupersededWebhookEndpoint struct {
	ID          string
	APIVersion  string
	Since       time.Time
	RetireAfter time.Time
}

// ManagedWebhookResult reports the outcome of reconciling one PSP's managed
// webhook endpoint.
type ManagedWebhookResult struct {
	Action           string
	EndpointID       string
	Foreign          []ForeignWebhookEndpoint
	Skipped          bool
	SkipReason       string
	SecretName       string
	WebhookURL       string
	Retired          []string
	RetirePending    []SupersededWebhookEndpoint
	OperatorAction   string
	DocumentRevision int64
	DocumentLoaded   bool
}

// WebhookRegistrationManager registers, reconciles, and digests a rail's
// managed webhook endpoints.
type WebhookRegistrationManager interface {
	// WebhookDigest returns the settlement digest for a PSP's managed endpoint.
	WebhookDigest(cfg *billing.Config, database, accountID, environment string, revision int64) string
	// ReconcileManagedWebhook ensures one PSP's managed webhook endpoint matches
	// the desired configuration and retires superseded endpoints when allowed.
	ReconcileManagedWebhook(ctx context.Context, params ManagedWebhookParams) (ManagedWebhookResult, error)
}

// UnknownBatchItem describes one claimed unknown_needs_verify action needing
// provider readback inside a PSP batch verification pass.
type UnknownBatchItem struct {
	ID             uuid.UUID
	IntentType     string
	IdempotencyKey string
	// OrderReference is the gateway order correlation handle (NMI order_id), when applicable.
	OrderReference string
	// ScheduleID is the rail subscription id (for provider_cancel), when applicable.
	ScheduleID string
	// Submitted reports whether the action crossed its provider submission fence.
	Submitted bool
	// AllowEmptyFromBatch reports whether a missing match in an untruncated
	// batch window read may be served as an empty lookup without violating
	// absence-proof money-safety rules.
	AllowEmptyFromBatch bool
	// Since is when the action was submitted (or created if unsubmitted).
	Since time.Time
}

// UnknownBatchReader prefetches provider state for a batch of unknown actions
// on one PSP in bounded batch reads, returning a context carrying the
// prefetched read evidence for individual Verify calls.
type UnknownBatchReader interface {
	PrefetchUnknownBatch(ctx context.Context, target PSPTarget, items []UnknownBatchItem, now time.Time) context.Context
}
