package billing

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
)

// UsageStreamID names one gate's usage stream, its session with OpenRails:
// the gate picks the UUID when it starts.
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

// Bounds of one SyncUsage call beyond its events (MaxUsageEvents,
// MaxUsageEventBytes): a request body of at most MaxSyncBodyBytes with its
// holds and views, and a reply of at most MaxSyncResponseBytes.
//
// A reply carries its stream, gates and the refusal of each refused event
// whole; views take what they leave. A view that would take the reply past
// MaxSyncResponseBytes is answered null with every one after it, and asked
// again by the next sync, as when the sync's time runs out: views never
// crowd out the events' answer. 4 MiB holds MaxSyncViews views of a balance
// and a metered price (about 1 KB each) beside a full batch's refusals of
// ordinary ids (about 2 MB); views of many allowance lines (each about
// 0.5 KB) take several syncs.
const (
	MaxSyncBodyBytes     = 8 << 20
	MaxSyncResponseBytes = 4 << 20
	MaxSyncViews         = 1000
	MaxSyncHolds         = 10_000
	MaxSyncPeers         = 256
)

// SyncUsageParams is one sync of a gate's usage stream, its session: the
// events it stores, its usage holds, and the views it asks for. The first
// sync under a new StreamID creates the stream (its id must be a UUIDv7 no
// older than the replay horizon); every later one renews it, until one with
// Close: that sync stores its events, clears its usage holds and ends it.
// Events sent on a closed stream are still stored. A process resending an
// earlier stream's events sends Close.
type SyncUsageParams struct {
	StreamID UsageStreamID `json:"stream_id"`
	Events   []UsageEvent  `json:"events"`
	// Holds replace the stream's last holds; null or empty clears them.
	Holds []UsageHold  `json:"holds"`
	Views []ViewParams `json:"views"`
	Close bool         `json:"close,omitempty"`
	// Resend says an earlier attempt of some of the events may have reached
	// the event store: it was sent, and its outcome is unknown. Such a sync
	// finds those copies by the events' ids and answers each as its first
	// copy says; a first send stores without looking. An event the stream
	// could first have sent longer ago than the store keeps raw events (less
	// a day) is refused usage_expired.
	Resend bool `json:"resend,omitempty"`
	// Peers are the live streams of gates sharing this one's view (an app's
	// replicas, GateDeps.Redis): its views leave out their holds as they
	// leave out its own, which the shared view counts itself, provided the
	// peer reported its holds under the same non-empty SharedEpoch.
	Peers []UsageStreamID `json:"peers,omitempty"`
	// SharedEpoch identifies the host Redis instance epoch this stream shares
	// with its Peers. Empty when the gate has no shared view or cannot reach
	// its Redis, so peers never exclude its holds while it is cut off.
	SharedEpoch string `json:"shared_epoch,omitempty"`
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
	// Unit is its unit (the balance's currency), which Amount counts in:
	// micro-units of a named meter's unit, native units of a currency.
	Allowance string          `json:"allowance"`
	Unit      string          `json:"unit"`
	Amount    catalog.Decimal `json:"amount"`
}

// ViewParams names a customer and the invoker attributes of its requests, as
// AdmitParams names them, whose view a sync answers. EventType is null for
// requests that state an amount.
type ViewParams struct {
	CustomerID CustomerID       `json:"customer_id"`
	Invoker    string           `json:"invoker"`
	Roles      []uuid.UUID      `json:"roles"`
	Resource   *string          `json:"resource"`
	Currency   catalog.Currency `json:"currency"`
	EventType  *string          `json:"event_type"`
}

// SyncUsageResult answers a sync: the stream, the events it refused (every
// other event it carried is stored), a view of each customer and currency it
// named (read after its events were stored), the
// allowance set of each ViewParams in order (null when the sync ran out of time
// for it: ask again, or when RefusedViews names it), the pricing of each
// customer, currency and event type named, and how many of the merchant's
// streams are live.
type SyncUsageResult struct {
	Stream        UsageStream         `json:"stream"`
	Refused       []UsageEventRefusal `json:"refused"`
	Views         []View              `json:"views"`
	AllowanceSets []*AllowanceSet     `json:"allowance_sets"`
	// RefusedViews are the ViewParams refused alone, as Admit would refuse
	// their requests; the rest of the sync stands.
	RefusedViews []ViewRefusal `json:"refused_views"`
	Pricing      []ViewPricing `json:"pricing"`
	Gates        int           `json:"gates"`
	// UnitScales gives the declared decimal scale (0..6) of each merchant unit
	// appearing in this sync's views so remote gates convert unit decimals
	// without extra lookups.
	UnitScales map[string]int `json:"unit_scales,omitempty"`
	// CommitSeq is the server's monotonic transaction sequence at which this
	// sync's events committed; zero when the sync carried no events.
	CommitSeq int64 `json:"commit_seq,omitempty"`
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

// View is where one customer stands on every allowance its requests in
// Currency may claim, as of AsOf: balance, each declared allowance it is
// granted in the currency or a named unit, and the spend windows of the
// allowance sets the sync resolved. It reserves nothing. AsOf is when its read
// began: it counts everything committed before, the sync's own usage among it.
type View struct {
	CustomerID CustomerID       `json:"customer_id"`
	Currency   catalog.Currency `json:"currency"`
	AsOf       time.Time        `json:"as_of"`
	// Version is the server's monotonic snapshot sequence, used to order
	// standings across replicas without relying on wall clocks.
	Version int64 `json:"version,omitempty"`
	// CoveredSeq is the server's commit watermark for this view: every sync
	// with CommitSeq > 0 and CommitSeq < CoveredSeq is reflected in its
	// standings.
	CoveredSeq int64           `json:"covered_seq,omitempty"`
	Allowances []ViewAllowance `json:"allowances"`
}

// ViewAllowance is one allowance of a view in its current window. Used is what
// usage took (for balance, what is spent for sure: pending usage, running
// charges' accrual and, prepaid, what is owed); Held is what other live
// streams' usage holds claim; Remaining is Capacity − Used − Held (for
// balance, what the customer may spend before any credit line). Each counts
// in Unit: micro-units of a named meter's unit, native units of a currency.
// A null UsagePeriod never resets.
// Overage charge includes its meter's usage while every charge allowance on
// the meter has room, and refuses nothing: what is beyond costs the meter's
// metered price, and spends balance.
type ViewAllowance struct {
	Allowance      string               `json:"allowance"`
	Meter          string               `json:"meter"`
	Unit           string               `json:"unit"`
	UsagePeriod    *catalog.UsagePeriod `json:"usage_period"`
	Overage        catalog.Overage      `json:"overage"`
	Overrun        catalog.Overrun      `json:"overrun"`
	Capacity       catalog.Decimal      `json:"capacity"`
	Used           catalog.Decimal      `json:"used"`
	Held           catalog.Decimal      `json:"held"`
	Remaining      catalog.Decimal      `json:"remaining"`
	WindowStartsAt *time.Time           `json:"window_starts_at"`
	WindowEndsAt   *time.Time           `json:"window_ends_at"`
	ResetsAt       *time.Time           `json:"resets_at"`
	// Next is the window after WindowEndsAt.
	Next *ViewWindow `json:"next"`
	// DrainPerHour is what running charges take from balance each hour.
	DrainPerHour catalog.Decimal `json:"drain_per_hour"`
}

// ViewWindow is an allowance's next window and what it will hold.
type ViewWindow struct {
	StartsAt  *time.Time      `json:"starts_at"`
	EndsAt    *time.Time      `json:"ends_at"`
	Remaining catalog.Decimal `json:"remaining"`
}

// AllowanceSet names the allowances claimed by a request after resolving
// its entitlements. SpendRates quotes the view currency in each target
// currency used by a rated-spend allowance. Its own currency has rate one.
type AllowanceSet struct {
	CustomerID      CustomerID         `json:"customer_id"`
	Currency        catalog.Currency   `json:"currency"`
	Allowances      []string           `json:"allowances"`
	SpendRates      map[string]float64 `json:"spend_rates"`
	CreditLine      catalog.Decimal    `json:"credit_line"`
	BalanceDenyCode DenyCode           `json:"balance_deny_code"`
	Refusal         *Refusal           `json:"refusal"`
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
// card that prices it; Price's quantities count micro-units.
type ViewMeteredPrice struct {
	Currency      catalog.Currency    `json:"currency,omitempty"`
	PriceID       PriceID             `json:"price_id,omitzero"`
	Meter         string              `json:"meter"`
	EventType     string              `json:"event_type"`
	ValueProperty string              `json:"value_property"`
	Aggregation   catalog.Aggregation `json:"aggregation"`
	Dimensions    map[string]string   `json:"dimensions"`
	Filter        map[string][]string `json:"filter"`
	Price         catalog.RatePrice   `json:"price"`
}

// PriceBound is the highest marginal price of one meter cell: UnitAmount
// native units per DivideBy micro-units of a quantity, the quantity first
// rounded up to whole PackageSize micro-units (1 but for a package price,
// whose next package costs its whole amount). Cell is null without a matrix.
type PriceBound struct {
	Meter       string          `json:"meter"`
	Cell        *string         `json:"cell"`
	UnitAmount  catalog.Decimal `json:"unit_amount"`
	DivideBy    catalog.Decimal `json:"divide_by"`
	PackageSize catalog.Decimal `json:"package_size"`
}
