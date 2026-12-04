package billing

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
)

// UsageStreamID names one reporter's usage stream. The client picks the
// UUID: a gate when it starts, a batch job once for its whole stream.
type UsageStreamID uuid.UUID

const usageStreamIDPrefix = "ust_"

func ParseUsageStreamID(s string) (UsageStreamID, error) {
	u, err := parsePrefixedID("usage stream", usageStreamIDPrefix, s)
	return UsageStreamID(u), err
}
func (id UsageStreamID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id UsageStreamID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id UsageStreamID) String() string  { return formatPrefixedID(usageStreamIDPrefix, uuid.UUID(id)) }
func (id UsageStreamID) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}
func (id *UsageStreamID) UnmarshalText(text []byte) error {
	parsed, err := ParseUsageStreamID(string(text))
	*id = parsed
	return err
}

// Bounds of one SyncUsage call: at most MaxSyncUsageItems items, whose JSON
// takes at most MaxSyncUsageBytes, and a request body of at most
// MaxSyncBodyBytes with its holds and views.
const (
	MaxSyncUsageItems = 10_000
	MaxSyncUsageBytes = 4 << 20
	MaxSyncBodyBytes  = 8 << 20
	MaxSyncViews      = 1000
	MaxSyncHolds      = 10_000
)

// MaxUsageMetadataBytes bounds a usage item's metadata, as compact JSON: a
// longer one is refused (invalid_param, metadata).
const MaxUsageMetadataBytes = 1024

// SyncUsageParams is one sync of a usage stream: the usage it settles, its
// gate's usage holds beyond it, and the views it asks for. The first sync
// under a new StreamID creates the stream (its id must be a UUIDv7 no older
// than the replay horizon); every later one renews it, until one with Close:
// that sync settles its usage, clears its usage holds and ends it. Usage
// against a closed stream still settles. A process resending an earlier
// stream's usage sends Close.
type SyncUsageParams struct {
	StreamID UsageStreamID `json:"stream_id"`
	Usage    []UsageItem   `json:"usage"`
	// Holds replace the stream's last holds; null or empty clears them.
	Holds []UsageHold  `json:"holds"`
	Views []ViewParams `json:"views"`
	Close bool         `json:"close,omitempty"`
	// Resend says an earlier attempt of some of the usage may have reached
	// the event store: it was sent, and its outcome is unknown. Such a sync
	// finds those copies and settles each item as its first copy says; a
	// first send stores without looking. A resend not marked so is settled
	// anew: what it decides may differ from the copy the store counts.
	Resend bool `json:"resend,omitempty"`
}

// UsageHold is a gate's upper-bound claim on one customer's balance, declared
// allowance or spend window, for work it has had open across at least one sync:
// tickets admitted before its previous sync, at their estimates, and usage a
// previous sync left unsettled. Other streams' views count it as held while
// the stream is live, so long-running work bounds what other gates admit. The
// usage replaces it once it settles, at its final amount (zero for released
// work): the rest returns to what is left.
type UsageHold struct {
	CustomerID CustomerID `json:"customer_id"`
	// Allowance is "balance", a declared allowance or a spend window's key;
	// Unit is its unit (the balance's currency).
	Allowance string `json:"allowance"`
	Unit      string `json:"unit"`
	Amount    int64  `json:"amount,string"`
}

// UsageItem is one usage item of a stream, numbered once per stream and sent
// in order. N decides duplicates: an item at or below the stream's settled
// number settled before and answers nothing again (a changed payload under
// it is not detected: the first copy counts), and a gap is refused
// usage_out_of_order. SourceID is the merchant's call id; Amount the
// stated amount a dynamic card charges. Roles and Resource describe the
// invoker and request.
// AdmittedAt places the usage in the allowance windows current when its request
// was admitted; null, in those current when it settles. An item names its
// customer by CustomerID or by CustomerKey, the merchant's own key for it
// (UpdateCustomerParams.Key), exactly one (invalid_param); a key no customer
// of the merchant holds refuses the item customer_not_found.
type UsageItem struct {
	N           int64            `json:"n"`
	CustomerID  CustomerID       `json:"customer_id"`
	CustomerKey string           `json:"customer_key,omitempty"`
	Invoker     string           `json:"invoker"`
	InvokerType InvokerType      `json:"invoker_type"`
	Roles       []uuid.UUID      `json:"roles"`
	Resource    *string          `json:"resource"`
	Currency    catalog.Currency `json:"currency"`
	Source      string           `json:"source"`
	SourceID    string           `json:"source_id"`
	Outcome     UsageOutcome     `json:"outcome"`
	EventType   string           `json:"event_type"`
	Dimensions  map[string]int64 `json:"dimensions"`
	Metadata    map[string]any   `json:"metadata"`
	Amount      *int64           `json:"amount,string"`
	OccurredAt  time.Time        `json:"occurred_at"`
	AdmittedAt  *time.Time       `json:"admitted_at"`
}

// UsageItemRef names one usage item of a stream.
type UsageItemRef struct {
	StreamID UsageStreamID `json:"stream_id"`
	N        int64         `json:"n"`
}

// OutboxItem is one usage item of a stream, as a gate's outbox stores it.
type OutboxItem struct {
	StreamID UsageStreamID `json:"stream_id"`
	Usage    UsageItem     `json:"usage"`
}

// ViewParams names a customer and the invoker attributes of its requests, as
// AdmitParams names them, whose view a sync answers. EventType is null for
// requests that state an amount.
type ViewParams struct {
	CustomerID  CustomerID       `json:"customer_id"`
	Invoker     string           `json:"invoker"`
	InvokerType InvokerType      `json:"invoker_type"`
	Roles       []uuid.UUID      `json:"roles"`
	Resource    *string          `json:"resource"`
	Currency    catalog.Currency `json:"currency"`
	EventType   *string          `json:"event_type"`
}

// SyncUsageResult answers a sync: the stream, what its usage settled, a view
// of each customer and currency it named (read after its usage settled), the
// allowance set of each ViewParams in order (null when the sync ran out of time
// for it: ask again, or when RefusedViews names it), the pricing of each
// customer, currency and event type named, and how many of the merchant's
// streams are live.
type SyncUsageResult struct {
	Stream        UsageStream      `json:"stream"`
	Usage         UsageItemsResult `json:"usage"`
	Views         []View           `json:"views"`
	AllowanceSets []*AllowanceSet  `json:"allowance_sets"`
	// RefusedViews are the ViewParams refused alone, as Admit would refuse
	// their requests; the rest of the sync stands.
	RefusedViews []ViewRefusal `json:"refused_views"`
	Pricing      []ViewPricing `json:"pricing"`
	Gates        int           `json:"gates"`
}

// ViewRefusal is one refused ViewParams, by its index in Views: Status is
// what it alone answers, with Error.
type ViewRefusal struct {
	Index  int           `json:"index"`
	Status int           `json:"status"`
	Error  *ErrorDetails `json:"error"`
}

// UsageStream is a reporter's usage stream: it is live until ExpiresAt
// unless its reporter syncs again. A closed stream's ExpiresAt is when it
// closed.
type UsageStream struct {
	ID        UsageStreamID `json:"id"`
	ExpiresAt time.Time     `json:"expires_at"`
}

// UsageItemsResult is the stream's highest settled item and the items the
// sync refused, which posted nothing. A sync settles a prefix of its items:
// one past ThroughN that it did not refuse is unsettled, to send again.
type UsageItemsResult struct {
	ThroughN int64              `json:"through_n"`
	Refused  []UsageItemRefusal `json:"refused"`
}

// UsageItemRefusal is one refused usage item: Status is what it alone
// answers, with Error.
type UsageItemRefusal struct {
	N      int64         `json:"n"`
	Status int           `json:"status"`
	Error  *ErrorDetails `json:"error"`
}

// View is where one customer stands on every allowance its requests in
// Currency may claim, as of AsOf: balance, each declared allowance it is
// granted in the currency or a named unit, and the spend windows of the
// allowance sets the sync resolved. It reserves nothing.
type View struct {
	CustomerID CustomerID       `json:"customer_id"`
	Currency   catalog.Currency `json:"currency"`
	AsOf       time.Time        `json:"as_of"`
	Allowances []ViewAllowance  `json:"allowances"`
}

// ViewAllowance is one allowance of a view in its current window. Used is what
// usage took (for balance, what is spent for sure: pending usage, running
// charges' accrual and, prepaid, what is owed); Held is what other live
// streams' usage holds claim; Remaining is Capacity − Used − Held (for
// balance, what the customer may spend before any credit line). A
// first-use window not yet open has none. A null UsagePeriod never resets.
type ViewAllowance struct {
	Allowance      string               `json:"allowance"`
	Meter          string               `json:"meter"`
	Unit           string               `json:"unit"`
	UsagePeriod    *catalog.UsagePeriod `json:"usage_period"`
	Overrun        catalog.Overrun      `json:"overrun"`
	Capacity       int64                `json:"capacity,string"`
	Used           int64                `json:"used,string"`
	Held           int64                `json:"held,string"`
	Remaining      int64                `json:"remaining,string"`
	WindowStartsAt *time.Time           `json:"window_starts_at"`
	WindowEndsAt   *time.Time           `json:"window_ends_at"`
	ResetsAt       *time.Time           `json:"resets_at"`
	// Next is the window after WindowEndsAt; a null StartsAt opens at the
	// first use after it (anchor first_use).
	Next *ViewWindow `json:"next"`
	// DrainPerHour is what running charges take from balance each hour.
	DrainPerHour int64 `json:"drain_per_hour,string"`
}

// ViewWindow is an allowance's next window and what it will hold.
type ViewWindow struct {
	StartsAt  *time.Time `json:"starts_at"`
	EndsAt    *time.Time `json:"ends_at"`
	Remaining int64      `json:"remaining,string"`
}

// AllowanceSet names the allowances claimed by a request after resolving
// its effective tier and entitlements. SpendRates quotes the view currency
// in each target currency used by a rated-spend allowance. Its own currency has rate one.
type AllowanceSet struct {
	CustomerID       CustomerID         `json:"customer_id"`
	Currency         catalog.Currency   `json:"currency"`
	TrustLevel       string             `json:"trust_level"`
	TrustLevelSource TrustLevelSource   `json:"trust_level_source"`
	Allowances       []string           `json:"allowances"`
	SpendRates       map[string]float64 `json:"spend_rates"`
	CreditLine       int64              `json:"credit_line,string"`
	BalanceDenyCode  DenyCode           `json:"balance_deny_code"`
	Refusal          *Refusal           `json:"refusal"`
}

// ViewPricing is how a gate costs a request of CustomerID's of EventType in
// Currency: how each named-unit allowance counts it, and the metered prices in
// force for the customer (its plans', else the meters' defaults) with their
// price bounds. Unpriced is an event type no metered price prices for the
// customer in any currency: it costs nothing and spends no balance or
// rated-spend allowance. The server prices settlement exactly.
type ViewPricing struct {
	CustomerID    CustomerID         `json:"customer_id"`
	Currency      catalog.Currency   `json:"currency"`
	EventType     string             `json:"event_type"`
	Unpriced      bool               `json:"unpriced"`
	Counts        []ViewCount        `json:"counts"`
	MeteredPrices []ViewMeteredPrice `json:"metered_prices"`
	PriceBounds   []PriceBound       `json:"price_bounds"`
}

// ViewCount is how one named-unit allowance counts a meter: each matching
// request adds quantity × Weight ÷ Per of its unit.
type ViewCount struct {
	Allowance     string              `json:"allowance"`
	Meter         string              `json:"meter"`
	EventType     string              `json:"event_type"`
	ValueProperty string              `json:"value_property"`
	Aggregation   catalog.Aggregation `json:"aggregation"`
}

// ViewMeteredPrice is a meter as the catalog declares it and the money rate
// card that prices it.
type ViewMeteredPrice struct {
	Currency      catalog.Currency    `json:"currency,omitempty"`
	PriceID       PriceID             `json:"price_id,omitzero"`
	Meter         string              `json:"meter"`
	EventType     string              `json:"event_type"`
	ValueProperty string              `json:"value_property"`
	Aggregation   catalog.Aggregation `json:"aggregation"`
	Dimensions    map[string]string   `json:"dimensions"`
	Filter        map[string][]string `json:"filter"`
	Included      int64               `json:"included"`
	Price         catalog.RatePrice   `json:"price"`
}

// PriceBound is the highest marginal price of one meter cell: UnitAmount
// native units per DivideBy units. Cell is null without a matrix.
type PriceBound struct {
	Meter      string  `json:"meter"`
	Cell       *string `json:"cell"`
	UnitAmount int64   `json:"unit_amount,string"`
	DivideBy   int64   `json:"divide_by,string"`
}
