package money

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	safecast "github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/money/balance"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Usage is taken in, not priced: intake stamps each item with its meter
// cells and quantities under the price version in force, its pricing period
// and the limit windows that count it (located when it was admitted), and
// makes it one event in the event store. The event store's running totals
// (usage_periods) are the record: pending usage is their price less what
// postings took, and a posting takes the total less that. A failed item is
// not priced either: what its grace leaves is charged at once, with its own
// balance transactions.
//
// Intake is two steps per sync in the caller's transaction, gathered in its
// UsageSettlement: PrepareUsageTx validates, stamps and locates, writing
// nothing; then CommitUsageTx writes what PostgreSQL keeps. The sync has the
// event store take the settlement's events last before it commits, and
// queues their posting (QueueUsage). Intake takes no customer's lock,
// except to change what that lock guards: to open a session or first-use
// window (two first uses in different seconds would open two), or to charge
// a failed item's grace (a balance movement).

// ErrUsageOutsideIngestWindow refuses usage dated before the ingest window or
// ahead of the clock.
var ErrUsageOutsideIngestWindow = apperr.Invalidf("occurred_at must be within the last %d days and not in the future", int(retention.UsageIngestWindow/retention.Day)).WithParam("occurred_at")

// ErrUsageMetadataTooLarge refuses usage whose metadata, as compact JSON, is
// longer than billing.MaxUsageMetadataBytes.
var ErrUsageMetadataTooLarge = apperr.Invalidf("metadata must be at most %d bytes as compact JSON", billing.MaxUsageMetadataBytes).WithParam("metadata")

// usageMetadata is an item's metadata as the event store keeps it: compact
// JSON, refused past billing.MaxUsageMetadataBytes.
func usageMetadata(m map[string]any) (string, error) {
	if len(m) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return "", apperr.Invalidf("metadata must be a JSON object").WithParam("metadata")
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(raw) > billing.MaxUsageMetadataBytes {
		return "", ErrUsageMetadataTooLarge
	}
	return string(raw), nil
}

// UsageItem is one usage report to take in.
type UsageItem struct {
	// EventID is the item's intake identity (eventstore.StreamEventID or
	// RequestEventID); StreamID and N number a stream's item.
	EventID          uuid.UUID
	StreamID         uuid.UUID
	N                int64
	Source, SourceID string
	Customer         billing.CustomerID
	Invoker          string
	Delegated        bool
	Currency         string
	EventType        string
	Dimensions       map[string]int64
	Metadata         map[string]any
	// Amount is the stated amount a dynamic card charges; a failed item's cost.
	Amount     *int64
	Failed     bool
	OccurredAt time.Time
	// AdmittedAt places an item in the windows current when its request was
	// admitted; nil, in those current at intake.
	AdmittedAt *time.Time
	// FailedWindows are the windows a failed item counts toward: its grace,
	// or its delegated invoker's cutoff.
	FailedWindows []FailedUsageWindow
	// metadata is Metadata as stored, set by PrepareUsageTx.
	metadata string
}

// UsageResult is what taking in one item did. Err refuses the item, which
// wrote nothing.
type UsageResult struct {
	Err error
}

// UsageIntake is a prepared batch of usage, ready to commit.
type UsageIntake struct {
	settled  *UsageSettlement
	tiers    map[uuid.UUID]map[string]string
	merchant uuid.UUID
	items    []UsageItem
	Results  []UsageResult
	events   []*eventstore.UsageEvent
	stamped  []stampedItem
	opens    map[uuid.UUID][]limitOpening
	// opened are the customers whose items open a window.
	opened map[uuid.UUID]bool
	failed []failedCharge
	// charged and forgiven split each failed item's stated amount.
	charged, forgiven []int64
	now               time.Time
	// anchors are the batch's accounts' period anchors, read once.
	anchors map[account]periodAnchor
}

// limitOpening is a session or first-use window a batch opens, or the next
// tile of a granted first-use window it stores the start of.
type limitOpening struct {
	key    string
	window limits.Window
}

// failedCharge is what a failed item's grace did not forgive.
type failedCharge struct {
	item   int
	amount int64
}

type account struct {
	customer uuid.UUID
	currency string
}

// settleRefusal is an item's refusal on the wire.
func settleRefusal(err error) error {
	var coded *apperr.Error
	if errors.As(err, &coded) {
		return err
	}
	if errors.Is(err, ErrIdempotencyKeyReused) {
		return err
	}
	return apperr.Invalidf("%s", err.Error())
}

// PrepareUsageTx validates and stamps a batch of the settlement's
// transaction, locates its limit windows and reads its failed items' grace.
// It locks only the customers whose items open a window or charge a failure,
// in id order, and locates their items again under the lock. It writes
// nothing. An item no price version or meter can stamp is refused alone.
func (s *MoneyService) PrepareUsageTx(ctx context.Context, q *gen.Queries, settled *UsageSettlement, items []UsageItem) (*UsageIntake, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if settled == nil || settled.store == nil {
		return nil, eventstore.Required("usage")
	}
	merchantID := mid.UUID()
	now := s.now()
	b := &UsageIntake{settled: settled, merchant: merchantID, items: items, Results: make([]UsageResult, len(items)),
		events: make([]*eventstore.UsageEvent, len(items)), opens: map[uuid.UUID][]limitOpening{}, opened: map[uuid.UUID]bool{}, now: now,
		charged: make([]int64, len(items)), forgiven: make([]int64, len(items))}
	from, to := now.Add(-retention.UsageIngestWindow), now.Add(retention.UsageClockSkew)
	var eventTypes []string
	currencies := s.UsageCurrencies()
	for i := range items {
		it := &items[i]
		it.EventType = strings.TrimSpace(it.EventType)
		it.Invoker = strings.TrimSpace(it.Invoker)
		it.Currency = normalizeCurrency(it.Currency)
		if it.OccurredAt.IsZero() {
			it.OccurredAt = now
		}
		it.OccurredAt = instant(it.OccurredAt)
		metadata, metadataErr := usageMetadata(it.Metadata)
		it.metadata = metadata
		switch {
		case it.EventID == uuid.Nil:
			return nil, fmt.Errorf("usage item %d has no intake identity", i)
		case it.Customer.IsZero():
			b.Results[i].Err = apperr.Invalidf("customer_id required").WithParam("customer_id")
		case it.EventType == "" || len(it.EventType) > 255:
			b.Results[i].Err = apperr.Invalidf("event_type must contain 1 to 255 bytes").WithParam("event_type")
		case !currencies.Supported(ctx, it.Currency):
			b.Results[i].Err = apperr.New(400, billing.CodeCurrencyUnsupported, "currency is not supported").WithParam("currency")
		case it.Amount != nil && *it.Amount < 0:
			b.Results[i].Err = apperr.Invalidf("amount must be nonnegative").WithParam("amount")
		case it.Failed && it.Amount == nil:
			b.Results[i].Err = apperr.Invalidf("failed usage must state amount").WithParam("amount")
		case len(it.Invoker) > 255:
			b.Results[i].Err = apperr.Invalidf("invoker must be at most 255 bytes").WithParam("invoker")
		case it.Delegated && (!it.Failed || it.Invoker == ""):
			b.Results[i].Err = apperr.Invalidf("a delegated invoker reports only failed usage, and names its invoker").WithParam("invoker_type")
		case metadataErr != nil:
			b.Results[i].Err = metadataErr
		case it.OccurredAt.Before(from) || it.OccurredAt.After(to):
			b.Results[i].Err = ErrUsageOutsideIngestWindow
		}
		if b.Results[i].Err == nil && !slices.Contains(eventTypes, it.EventType) {
			eventTypes = append(eventTypes, it.EventType)
		}
	}
	// A meter correction cannot slip between reading the meters and the
	// usage committing.
	if len(eventTypes) > 0 {
		if err := q.ShareUsageEventTypes(ctx, gen.ShareUsageEventTypesParams{MerchantID: merchantID, EventTypes: eventTypes}); err != nil {
			return nil, err
		}
	}
	// Each currency's balance account: a customer's first usage opens it,
	// the mark its periods anchor on.
	var accounts []account
	seen := map[account]bool{}
	for i, it := range items {
		if b.Results[i].Err != nil {
			continue
		}
		a := account{it.Customer.UUID(), it.Currency}
		if !seen[a] {
			seen[a] = true
			accounts = append(accounts, a)
		}
	}
	customers, anchors, err := s.openAccounts(ctx, q, merchantID, accounts)
	if err != nil {
		return nil, err
	}
	b.anchors = anchors
	defs, err := limits.Definitions(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	var meters map[string]limits.Meter
	if len(defs) > 0 {
		if meters, err = limits.Meters(ctx, q, merchantID); err != nil {
			return nil, err
		}
		if err := b.readLimitTiers(ctx, q, defs, customers, s.effectiveTier); err != nil {
			return nil, err
		}
	}
	// What the customers hold decides whether a measurement error refuses
	// an item.
	granted := map[uuid.UUID]map[string]bool{}
	if len(defs) > 0 {
		for _, a := range accounts {
			if _, ok := granted[a.customer]; ok {
				continue
			}
			if granted[a.customer], err = b.reader(q, a.customer, now).Held(ctx, defs); err != nil {
				return nil, err
			}
		}
	}

	stamped, err := s.stampItems(ctx, q, b, defs, meters, granted, anchors)
	if err != nil {
		return nil, err
	}
	b.stamped = stamped
	if err := s.locateItems(ctx, q, b, defs, stamped, nil); err != nil {
		return nil, err
	}
	if err := s.lockWhereGuarded(ctx, q, b, defs, stamped); err != nil {
		return nil, err
	}
	// Counted once, after any relocation under the lock.
	throttled := map[uuid.UUID][]admissionstate.Count{}
	for i, it := range b.items {
		if b.Results[i].Err == nil && len(stamped[i].throttles) > 0 {
			throttled[it.Customer.UUID()] = append(throttled[it.Customer.UUID()], stamped[i].throttles...)
		}
	}
	s.countThrottles(ctx, q, b.merchant, b.now, throttled)
	if err := b.chargeFailures(ctx, q, now); err != nil {
		return nil, err
	}
	for i, it := range items {
		if b.Results[i].Err != nil {
			continue
		}
		b.events[i] = b.event(i, it, stamped[i])
	}
	return b, nil
}

// reader reads one customer's limits at at, its tiers as the batch read
// them.
func (b *UsageIntake) reader(q *gen.Queries, customer uuid.UUID, at time.Time) limits.Customer {
	currencyTiers := b.tiers[customer]
	if currencyTiers == nil {
		currencyTiers = map[string]string{}
	}
	tiers := append([]string{merchantconfig.DefaultTrustLevel}, slices.Collect(maps.Values(currencyTiers))...)
	return limits.Customer{Q: q, Events: b.settled.store, MerchantID: b.merchant, CustomerID: customer, Now: at,
		Tiers: tiers, CurrencyTiers: currencyTiers}
}

// readLimitTiers reads the batch's customers' trust tiers in every currency
// once, when a trust tier's grant names a declared limit: a named-meter
// limit binds a tier in any currency, a rated-spend one the tier in its own.
func (b *UsageIntake) readLimitTiers(ctx context.Context, q *gen.Queries, defs []limits.Definition, customers []uuid.UUID,
	effective func(ctx context.Context, assigned, earned *string, pending bool) (string, billing.TrustLevelSource, error)) error {
	b.tiers = map[uuid.UUID]map[string]string{}
	keys, err := q.ListTierGrantedKeys(ctx, b.merchant)
	if err != nil || len(customers) == 0 || !slices.ContainsFunc(defs, func(def limits.Definition) bool { return slices.Contains(keys, def.Key) }) {
		return err
	}
	rows, err := q.ListCustomersTrust(ctx, gen.ListCustomersTrustParams{MerchantID: b.merchant, CustomerIds: customers,
		RowLimit: int32(min(len(customers)*len(catalog.Currencies()), math.MaxInt32))}) // #nosec G115 -- clamped to int32
	if err != nil {
		return err
	}
	for _, row := range rows {
		tier, _, err := effective(ctx, row.AssignedTier, row.EarnedTier, row.TierWaiting)
		if errors.Is(err, merchantconfig.ErrTierPending) {
			// Admission refuses a customer whose first tier is pending, so
			// what it reports was admitted under the default tier: it
			// counts there, and the rest of the batch settles.
			continue
		}
		if err != nil {
			return err
		}
		if b.tiers[row.CustomerID] == nil {
			b.tiers[row.CustomerID] = map[string]string{}
		}
		b.tiers[row.CustomerID][row.Currency] = tier
	}
	return nil
}

// stampedItem is an item as intake stamps it: its pricing period, what each
// named-unit limit that reads it counts, its meter cells and its limit
// windows.
type stampedItem struct {
	period  time.Time
	end     time.Time
	units   map[string]int64
	charges []eventstore.UsageCharge
	limits  []eventstore.UsageLimit
	// throttles are the rate limits it counts in, written to the admission
	// store once the sync commits.
	throttles []admissionstate.Count
}

// stampItems resolves each item's pricing period, the price versions in
// force for its event type and currency, and its meter cells' quantities
// (and stated amounts under a dynamic price). Nothing is priced: postings
// and reads price the period's totals.
func (s *MoneyService) stampItems(ctx context.Context, q *gen.Queries, b *UsageIntake, defs []limits.Definition, meters map[string]limits.Meter,
	granted map[uuid.UUID]map[string]bool, anchors map[account]periodAnchor) ([]stampedItem, error) {
	stamped := make([]stampedItem, len(b.items))
	current := map[string][]ratingCard{}
	cardErr := map[string]error{}
	for i, it := range b.items {
		if b.Results[i].Err != nil {
			continue
		}
		a := account{it.Customer.UUID(), it.Currency}
		period, end, err := anchors[a].period(it.OccurredAt)
		if err != nil {
			return nil, err
		}
		stamped[i] = stampedItem{period: period, end: end, units: map[string]int64{}}
		if it.Failed {
			continue
		}
		usage := limits.Usage{EventType: it.EventType, Dimensions: it.Dimensions, Metadata: it.Metadata}
		for _, def := range defs {
			if def.Restriction() || !limits.Counts(def, meters, it.EventType) {
				continue
			}
			units, err := limits.Units(def, meters, usage)
			if err != nil {
				if !granted[it.Customer.UUID()][def.Key] {
					continue
				}
				b.Results[i].Err = settleRefusal(err)
				break
			}
			stamped[i].units[def.Key] = units
		}
		if b.Results[i].Err != nil {
			continue
		}
		key := it.EventType + "\x00" + it.Currency
		if _, ok := current[key]; !ok && cardErr[key] == nil {
			current[key], cardErr[key] = usageCards(ctx, q, b.merchant, it.EventType, it.Currency)
		}
		if cardErr[key] != nil {
			var coded *apperr.Error
			if !errors.As(cardErr[key], &coded) {
				return nil, cardErr[key]
			}
			b.Results[i].Err = cardErr[key]
			continue
		}
		quantities, err := usageQuantities(current[key], eventFields{Dimensions: it.Dimensions, Metadata: it.Metadata, Amount: it.Amount})
		if err != nil {
			b.Results[i].Err = settleRefusal(err)
			continue
		}
		var charges []eventstore.UsageCharge
		for _, u := range quantities {
			if err := u.priceable(); err != nil {
				b.Results[i].Err = apperr.New(http.StatusUnprocessableEntity, billing.CodeUsageNotPriced, err.Error()).WithParam("event_type")
				break
			}
			stated := int64(0)
			if u.card.Price.Model == catalog.ModelDynamic && u.stated != nil {
				stated = *u.stated
			}
			charges = append(charges, eventstore.UsageCharge{Meter: u.card.MeterKey, Cell: u.cell, PriceID: u.card.Version, Quantity: u.quantity, Stated: stated})
		}
		if b.Results[i].Err != nil {
			continue
		}
		slices.SortStableFunc(charges, func(x, y eventstore.UsageCharge) int {
			return cmp.Or(strings.Compare(x.Meter, y.Meter), strings.Compare(x.Cell, y.Cell))
		})
		stamped[i].charges = charges
	}
	return stamped, nil
}

// lockWhereGuarded takes the customer lock for a window opening, a failed
// charge, or usage counted in a resettable calendar window. It rereads the
// affected windows after acquiring the lock.
func (s *MoneyService) lockWhereGuarded(ctx context.Context, q *gen.Queries, b *UsageIntake, defs []limits.Definition, stamped []stampedItem) error {
	guarded, again := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for customer := range b.opened {
		guarded[customer], again[customer] = true, true
	}
	var calendar []limits.Definition
	for _, def := range defs {
		if def.Reset.Kind.Calendar() {
			calendar = append(calendar, def)
		}
	}
	for i, it := range b.items {
		if b.Results[i].Err != nil {
			continue
		}
		customer := it.Customer.UUID()
		if it.Failed {
			if !it.Delegated && len(it.FailedWindows) > 0 {
				guarded[customer] = true
			}
			continue
		}
		for _, def := range calendar {
			if stamped[i].units[def.Key] != 0 {
				guarded[customer], again[customer] = true, true
				break
			}
		}
	}
	if len(guarded) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(guarded))
	for c := range guarded {
		ids = append(ids, c)
	}
	slices.SortFunc(ids, compareUUID)
	for _, c := range ids {
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: b.merchant, ID: c}); err != nil {
			return err
		}
	}
	if len(again) == 0 {
		return nil
	}
	b.opened = map[uuid.UUID]bool{}
	for c := range again {
		delete(b.opens, c)
	}
	for i, it := range b.items {
		if b.Results[i].Err == nil && again[it.Customer.UUID()] {
			stamped[i].limits, stamped[i].throttles = nil, nil
		}
	}
	return s.locateItems(ctx, q, b, defs, stamped, again)
}

// locateItems finds the limit windows each item counts in: its hold's for a
// limit the hold holds, those current when it was admitted for the rest, its
// and a failed item's grace or cutoff windows. A session or
// first-use window not yet open opens at the item's second; later items of
// the batch inside it count there too. only narrows it to some customers'
// items.
func (s *MoneyService) locateItems(ctx context.Context, q *gen.Queries, b *UsageIntake, defs []limits.Definition, stamped []stampedItem, only map[uuid.UUID]bool) error {
	type located struct {
		customer uuid.UUID
		currency string
		at       time.Time
	}
	type quota struct {
		customer uuid.UUID
		key      string
	}
	resets := map[quota][]time.Time{}
	if slices.ContainsFunc(defs, func(def limits.Definition) bool { return def.Reset.Kind.Calendar() }) {
		customers := map[uuid.UUID]bool{}
		for i, it := range b.items {
			customer := it.Customer.UUID()
			if b.Results[i].Err == nil && !it.Failed && (only == nil || only[customer]) {
				customers[customer] = true
			}
		}
		if len(customers) > 0 {
			rows, err := q.ListLimitResets(ctx, gen.ListLimitResetsParams{
				MerchantID: b.merchant, CustomerIds: slices.Collect(maps.Keys(customers)), Since: b.now.Add(-retention.UsageIngestWindow),
			})
			if err != nil {
				return err
			}
			for _, row := range rows {
				key := quota{row.CustomerID, row.LimitKey}
				resets[key] = append(resets[key], row.WindowStartsAt)
			}
		}
	}
	members := limits.Members(defs)
	windows := map[located]map[string]limits.Claim{}
	for i := range b.items {
		it, res, p := b.items[i], &b.Results[i], &stamped[i]
		if res.Err != nil || only != nil && !only[it.Customer.UUID()] {
			continue
		}
		customer := it.Customer.UUID()
		at := admittedAt(it, b.now)
		if it.Failed {
			periods, err := failedUsagePeriods(it.FailedWindows, at)
			if err != nil {
				return err
			}
			for _, fp := range periods {
				end := fp.end
				if !end.After(b.now) {
					continue
				}
				p.limits = append(p.limits, eventstore.UsageLimit{Key: failedLimitKey(it.Currency, fp.window.Key, it.Delegated, it.Invoker),
					WindowStartsAt: fp.start, WindowEndsAt: &end, Units: *it.Amount})
			}
			continue
		}
		// A window that ended before the intake is over: usage counts toward
		// it no more (a late resend's included) and opens nothing; its rows
		// are deleted a day after its end (retention.LimitWindows).
		add := func(key string, w limits.Window, units int64) {
			if units == 0 || over(w, b.now) {
				return
			}
			p.limits = append(p.limits, eventstore.UsageLimit{Key: key, WindowStartsAt: w.StartsAt.UTC(), WindowEndsAt: w.EndsAt, Units: units})
		}
		priced := len(p.charges) > 0 && moneyutil.ValidateCurrency(it.Currency) == nil
		if len(defs) == 0 || len(p.units) == 0 && !priced {
			continue
		}
		// Cache the customer's windows and grants by second. Calendar reset
		// boundaries are applied below at the exact admitted instant.
		readAt := at.Truncate(time.Second).Add(time.Second - time.Microsecond)
		if b.now.Before(readAt) {
			readAt = b.now
		}
		k := located{customer, it.Currency, readAt}
		current, ok := windows[k]
		if !ok {
			var err error
			reader := b.reader(q, customer, readAt)
			reader.Period = func(ctx context.Context, unit string, at time.Time) (time.Time, time.Time, error) {
				if a, ok := b.anchors[account{customer, unit}]; ok {
					return a.period(at)
				}
				return s.PricingPeriod(ctx, q, b.merchant, customer, unit, at)
			}
			if current, err = reader.Windows(ctx, defs); err != nil {
				return err
			}
			windows[k] = current
		}
		// Every named-unit limit Windows places takes the usage in its
		// window. Rated spend counts no units, its usage priced when read,
		// but priced usage opens its session or first-use window.
		for _, def := range defs {
			c, ok := current[def.Key]
			if !ok {
				continue
			}
			if c.Throttle() {
				// A rate limit counts in the admission store, once the sync
				// commits; the event store keeps no rows of it.
				if units := p.units[def.Key]; units != 0 {
					p.throttles = admissionstate.AddCount(p.throttles, admissionstate.Count{Throttle: limits.Counter(def.Meter, def.Reset), Capacity: c.Capacity, At: at, Units: units})
				}
				continue
			}
			units := p.units[def.Key]
			if def.Restriction() {
				if units = 0; !priced || !c.Opens && !limits.FirstUse(def.Reset) {
					continue
				}
			} else if units == 0 {
				continue
			}
			if def.Reset.Kind.Calendar() {
				window, err := limits.Locate(def.Reset, nil, limits.Anchors{}, at)
				if err != nil {
					return err
				}
				// A reset of any member of the limit's group restarts it.
				for _, member := range members[def.Key] {
					for _, reset := range resets[quota{customer, member}] {
						if !reset.After(at) && reset.After(window.StartsAt) {
							window.StartsAt = reset
						}
					}
				}
				c.Window = window
			}
			if c.Opens && over(limits.Opening(def.Reset, at), b.now) || !c.Opens && over(bucketed(def.Reset, c.Window, at), b.now) {
				continue
			}
			w := c.Window
			switch {
			case c.Opens:
				w = b.opening(customer, def, c, at)
			case !c.Ungranted && !c.Stored && limits.FirstUse(def.Reset):
				// Granted usage stores the start of a first-use window's next
				// tile: it anchors the tiles after once the first one's start
				// is gone, and usage counts there should the grant lapse.
				b.keep(customer, def.Key, c)
			}
			add(def.Key, bucketed(def.Reset, w, at), units)
		}
	}
	return nil
}

// opening is the session or first-use window an item admitted at opens, or
// the one an earlier item of the batch opened around it.
func (b *UsageIntake) opening(customer uuid.UUID, def limits.Definition, c limits.Claim, at time.Time) limits.Window {
	for _, o := range b.opens[customer] {
		if o.key == def.Key && !at.Before(o.window.StartsAt) && (o.window.EndsAt == nil || at.Before(*o.window.EndsAt)) {
			return o.window
		}
	}
	w := limits.Opening(def.Reset, at)
	b.opens[customer] = append(b.opens[customer], limitOpening{key: def.Key, window: w})
	b.opened[customer] = true
	return w
}

// keep stores the start of a granted first-use window that has none.
func (b *UsageIntake) keep(customer uuid.UUID, key string, c limits.Claim) {
	for _, o := range b.opens[customer] {
		if o.key == key && o.window.StartsAt.Equal(c.Window.StartsAt) {
			return
		}
	}
	b.opens[customer] = append(b.opens[customer], limitOpening{key: key, window: c.Window})
}

// over reports a window that ended at or before now.
func over(w limits.Window, now time.Time) bool {
	return w.EndsAt != nil && !w.EndsAt.After(now)
}

// bucketed is where a limit counts an item in window w: a rolling or rate
// limit's bucket of the item's instant.
func bucketed(reset catalog.LimitReset, w limits.Window, at time.Time) limits.Window {
	if reset.Kind != catalog.ResetRolling && reset.Kind != catalog.ResetRate {
		return w
	}
	return limits.BucketAt(reset.WindowSeconds, at)
}

// failedLimitKey names a failed-usage window among limit usage: the
// customer's grace, or a delegated invoker's cutoff.
func failedLimitKey(currency, window string, delegated bool, invoker string) string {
	key := "failed:" + currency + ":" + window
	if delegated {
		key += ":" + invoker
	}
	return key
}

// chargeFailures charges each failed item what its grace does not forgive:
// the grace its windows have left in the event store, less what the
// transaction's earlier batches and the batch's earlier items took (the
// store takes the transaction's usage last, before it commits). A delegated
// invoker's failure, or one with no grace windows, is not charged.
func (b *UsageIntake) chargeFailures(ctx context.Context, q *gen.Queries, now time.Time) error {
	var customers []billing.CustomerID
	for i, it := range b.items {
		if b.Results[i].Err == nil && it.Failed && !it.Delegated && len(it.FailedWindows) > 0 {
			customers = append(customers, billing.CustomerID(it.Customer.UUID()))
		}
	}
	if len(customers) == 0 {
		return nil
	}
	rows, err := b.settled.store.LimitUsage(ctx, customers, now.Add(-retention.UsageIngestWindow))
	if err != nil {
		return err
	}
	type window struct {
		customer uuid.UUID
		key      string
		start    time.Time
	}
	used := map[window]int64{}
	for _, r := range rows {
		if strings.HasPrefix(r.Key, "failed:") {
			w := window{r.CustomerID.UUID(), r.Key, r.WindowStartsAt}
			used[w] = satAdd(used[w], r.Units)
		}
	}
	for _, e := range b.settled.events {
		for _, l := range e.Limits {
			if strings.HasPrefix(l.Key, "failed:") {
				w := window{e.CustomerID.UUID(), l.Key, l.WindowStartsAt}
				used[w] = satAdd(used[w], l.Units)
			}
		}
	}
	for i, it := range b.items {
		res := &b.Results[i]
		if res.Err != nil || !it.Failed {
			continue
		}
		stated := *it.Amount
		var charge int64
		if !it.Delegated && len(it.FailedWindows) > 0 {
			periods, err := failedUsagePeriods(it.FailedWindows, admittedAt(it, now))
			if err != nil {
				return err
			}
			var left int64
			for j, p := range periods {
				w := window{it.Customer.UUID(), failedLimitKey(it.Currency, p.window.Key, false, ""), p.start}
				if remaining := max(p.window.Limit-used[w], 0); j == 0 || remaining < left {
					left = remaining
				}
			}
			charge = max(stated-left, 0)
			for _, p := range periods {
				w := window{it.Customer.UUID(), failedLimitKey(it.Currency, p.window.Key, false, ""), p.start}
				used[w] = satAdd(used[w], stated)
			}
		}
		if charge > 0 {
			b.failed = append(b.failed, failedCharge{item: i, amount: charge})
		}
		b.charged[i], b.forgiven[i] = charge, stated-charge
	}
	return nil
}

// admittedAt is when an item's request was admitted: its windows' instant.
func admittedAt(it UsageItem, now time.Time) time.Time {
	if it.AdmittedAt != nil && it.AdmittedAt.Before(now) {
		return it.AdmittedAt.UTC()
	}
	return now
}

// event is an item as the event store keeps it.
func (b *UsageIntake) event(i int, it UsageItem, p stampedItem) *eventstore.UsageEvent {
	outcome := eventstore.UsageSucceeded
	charged, forgiven := int64(0), int64(0)
	if it.Failed {
		outcome, charged, forgiven = eventstore.UsageFailed, b.charged[i], b.forgiven[i]
	}
	admitted := admittedAt(it, b.now)
	invokerType := string(billing.InvokerTypeCustomer)
	if it.Delegated {
		invokerType = string(billing.InvokerTypeDelegated)
	}
	return &eventstore.UsageEvent{EventID: it.EventID, CustomerID: billing.CustomerID(it.Customer.UUID()), Currency: it.Currency, EventType: it.EventType,
		Invoker: it.Invoker, InvokerType: invokerType, Outcome: outcome, Source: it.Source, SourceID: it.SourceID, StreamID: it.StreamID,
		N: uint64(max(it.N, 0)), OccurredAt: it.OccurredAt, AdmittedAt: admitted, PeriodStartsAt: p.period, PeriodEndsAt: p.end,
		Dimensions: it.Dimensions, Metadata: it.metadata, Stated: it.Amount,
		Charged: charged, Forgiven: forgiven, Charges: p.charges, Limits: p.limits}
}

// CommitUsageTx, in the caller's transaction, opens the session and
// first-use windows the batch opens and posts what failed items charge. The
// caller settles each stream number once, in this transaction, so each item
// is one event. The batch's events and the balances its failed items moved
// join its settlement, which the event store takes once the transaction
// committed.
func (s *MoneyService) CommitUsageTx(ctx context.Context, q *gen.Queries, b *UsageIntake) error {
	if b == nil {
		return nil
	}
	customers := make([]uuid.UUID, 0, len(b.opens))
	for c := range b.opens {
		customers = append(customers, c)
	}
	slices.SortFunc(customers, compareUUID)
	for _, c := range customers {
		opens := b.opens[c]
		slices.SortFunc(opens, func(x, y limitOpening) int {
			return cmp.Or(strings.Compare(x.key, y.key), x.window.StartsAt.Compare(y.window.StartsAt))
		})
		for _, o := range opens {
			if err := q.EnsureLimitWindow(ctx, gen.EnsureLimitWindowParams{MerchantID: b.merchant, CustomerID: c, LimitKey: o.key,
				WindowStartsAt: o.window.StartsAt, WindowEndsAt: *o.window.EndsAt, AsOf: b.now}); err != nil {
				return err
			}
		}
	}
	failed := make([]FailedCharge, 0, len(b.failed))
	for _, f := range b.failed {
		it := b.items[f.item]
		failed = append(failed, FailedCharge{Customer: it.Customer, Currency: it.Currency, Invoker: it.Invoker, EventType: it.EventType,
			StreamID: it.StreamID, N: it.N, Amount: f.amount})
	}
	if err := s.ChargeFailedUsage(ctx, q, b.settled, failed, ""); err != nil {
		return err
	}
	for _, e := range b.events {
		if e != nil {
			b.settled.events = append(b.settled.events, *e)
		}
	}
	return nil
}

// share splits amount across weights exactly: each takes its cumulative
// share's floor, so the parts sum to amount and none is negative.
func share(amount int64, weights []int64) []int64 {
	out := make([]int64, len(weights))
	var total big.Int
	for _, w := range weights {
		total.Add(&total, big.NewInt(w))
	}
	if total.Sign() == 0 {
		if len(out) > 0 {
			out[len(out)-1] = amount
		}
		return out
	}
	var cumulative, prev, x big.Int
	a := big.NewInt(amount)
	for i, w := range weights {
		cumulative.Add(&cumulative, big.NewInt(w))
		x.Mul(a, &cumulative)
		x.Quo(&x, &total)
		out[i] = new(big.Int).Sub(&x, &prev).Int64()
		prev.Set(&x)
	}
	return out
}

func compareUUID(a, b uuid.UUID) int { return strings.Compare(string(a[:]), string(b[:])) }

func addSat(a, b int64) int64 {
	switch {
	case b > 0 && a > maxQuantity-b:
		return maxQuantity
	case b < 0 && a < -maxQuantity-1-b:
		return -maxQuantity - 1
	}
	return a + b
}

// periodAnchor is what a customer's pricing periods in a currency are cut
// on: the usage invoices' boundary and anchor.
type periodAnchor struct {
	anchor   time.Time
	boundary string
	// usage cuts a usage-billed account's periods.
	usage *usageSchedule
}

func (p periodAnchor) start(at time.Time) (time.Time, error) {
	if p.usage != nil {
		start, _, err := p.usage.period(at)
		return start, err
	}
	return CurrentBillingPeriodStart(at, p.anchor, p.boundary)
}

// period is the period at falls in, as PricingPeriod cuts it.
func (p periodAnchor) period(at time.Time) (time.Time, time.Time, error) {
	if p.usage != nil {
		return p.usage.period(at)
	}
	start, err := p.start(at)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	switch merchantconfig.NormalizeBillingBoundary(p.boundary) {
	case BillingBoundaryCalendarMonth:
		return start, start.AddDate(0, 1, 0), nil
	case BillingBoundaryFixedInterval:
		return start, start.Add(fixedBillingInterval), nil
	}
	anchor := p.anchor
	if anchor.IsZero() {
		anchor = time.Unix(0, 0).UTC()
	}
	return start, NextUsageBillingDate(start, anchor), nil
}

// openAccounts makes the accounts' customer rows and balance accounts, as a
// customer's first usage does, and reads their period anchors, for all of
// them at once; it sorts accounts, and customers are theirs, in order.
func (s *MoneyService) openAccounts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, accounts []account) ([]uuid.UUID, map[account]periodAnchor, error) {
	slices.SortFunc(accounts, func(x, y account) int {
		return cmp.Or(compareUUID(x.customer, y.customer), strings.Compare(x.currency, y.currency))
	})
	accounts = slices.Compact(accounts)
	var customers []uuid.UUID
	if len(accounts) > 0 {
		balances := make([]balance.CustomerCurrency, len(accounts))
		for i, a := range accounts {
			if i == 0 || a.customer != accounts[i-1].customer {
				customers = append(customers, a.customer)
			}
			balances[i] = balance.CustomerCurrency{Customer: a.customer, Currency: a.currency}
		}
		if err := q.EnsureCustomerRows(ctx, gen.EnsureCustomerRowsParams{MerchantID: merchantID, Ids: customers}); err != nil {
			return nil, nil, err
		}
		if err := s.balances(q, merchantID).EnsureMany(ctx, balances); err != nil {
			return nil, nil, err
		}
	}
	anchors, err := s.periodAnchors(ctx, q, merchantID, accounts)
	return customers, anchors, err
}

// periodAnchorFor is a customer's period anchor and boundary in a currency.
func (s *MoneyService) periodAnchorFor(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string) (periodAnchor, error) {
	a := account{customerID, currency}
	anchors, err := s.periodAnchors(ctx, q, merchantID, []account{a})
	return anchors[a], err
}

// periodAnchors are accounts' period anchors and boundaries: the merchant's
// terms are read once per currency, the customers' anchors in one read.
func (s *MoneyService) periodAnchors(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, accounts []account) (map[account]periodAnchor, error) {
	out := make(map[account]periodAnchor, len(accounts))
	byCurrency := map[string][]uuid.UUID{}
	var currencies []string
	for _, a := range accounts {
		if _, ok := byCurrency[a.currency]; !ok {
			currencies = append(currencies, a.currency)
		}
		byCurrency[a.currency] = append(byCurrency[a.currency], a.customer)
	}
	boundary := ""
	for _, currency := range currencies {
		customers := byCurrency[currency]
		cfg, cur, err := s.usageBillingConfig(ctx, currency)
		if err != nil {
			return nil, err
		}
		if cur != nil {
			rows, err := q.ListCustomersMoneyAccounts(ctx, gen.ListCustomersMoneyAccountsParams{MerchantID: merchantID, CustomerIds: customers,
				RowLimit: int32(min(len(customers)*len(catalog.Currencies()), math.MaxInt32))}) // #nosec G115 -- clamped to int32
			if err != nil {
				return nil, err
			}
			have := map[uuid.UUID]gen.BillingMoneyAccount{}
			for _, r := range rows {
				if r.Currency == currency {
					have[r.CustomerID] = r
				}
			}
			for _, c := range customers {
				row, ok := have[c]
				if !ok || row.UsageNextBillAt == nil {
					if row, err = s.ensureUsageBillingAccount(ctx, q, c, currency, cfg); err != nil {
						return nil, err
					}
				}
				schedule := usageScheduleOf(ctx, q, row, cfg)
				out[account{c, currency}] = periodAnchor{anchor: schedule.anchor, boundary: BillingBoundaryAnniversary, usage: &schedule}
			}
			continue
		}
		if boundary == "" {
			if boundary, err = s.billingPeriodBoundary(ctx); err != nil && !errors.Is(err, merchantconfig.ErrNoSettings) {
				return nil, err
			}
		}
		if boundary != BillingBoundaryAnniversary {
			for _, c := range customers {
				out[account{c, currency}] = periodAnchor{boundary: boundary}
			}
			continue
		}
		rows, err := q.ListCustomerPeriodAnchors(ctx, gen.ListCustomerPeriodAnchorsParams{MerchantID: merchantID, Currency: currency, CustomerIds: customers})
		if err != nil {
			return nil, fmt.Errorf("customer period anchor: %w", err)
		}
		for _, r := range rows {
			out[account{r.CustomerID, currency}] = periodAnchor{anchor: r.PeriodAnchor, boundary: boundary}
		}
	}
	return out, nil
}

// UsageCurrencies answers what usage may be priced and spent in: a
// currency, or one of the units the merchant declares, read once.
type UsageCurrencies struct {
	s     *MoneyService
	units *currency.Registry
}

func (s *MoneyService) UsageCurrencies() *UsageCurrencies { return &UsageCurrencies{s: s} }

// Supported reports whether usage may be in code.
func (u *UsageCurrencies) Supported(ctx context.Context, code string) bool {
	if moneyutil.ValidateCurrency(code) == nil {
		return true
	}
	if moneyutil.ValidateBalanceCurrency(code) != nil {
		return false
	}
	if u.units == nil {
		reg, err := merchantconfig.NewStore(u.s.db).Registry(ctx)
		if err != nil {
			return false
		}
		u.units = &reg
	}
	_, ok := u.units.Unit(code)
	return ok
}

// FailedCharge is what a failed item's grace did not forgive, charged to its
// customer's balance.
type FailedCharge struct {
	Customer  billing.CustomerID
	Currency  string
	Invoker   string
	EventType string
	StreamID  uuid.UUID
	N         int64
	Amount    int64
}

// ChargeFailedUsage charges a sync's failed items in one spend per customer,
// currency, invoker and event type, keyed by the sync's stream and range
// (and tag, which tells two sets of one sync apart): the work grows with
// those, not with the items. A sync's charges commit with its stream's
// progress, so the key is never met again.
func (s *MoneyService) ChargeFailedUsage(ctx context.Context, q *gen.Queries, settled *UsageSettlement, charges []FailedCharge, tag string) error {
	type spend struct {
		customer                     billing.CustomerID
		currency, invoker, eventType string
	}
	sums := map[spend]int64{}
	var spends []spend
	first, last := int64(math.MaxInt64), int64(math.MinInt64)
	var stream uuid.UUID
	for _, c := range charges {
		if c.Amount <= 0 {
			continue
		}
		k := spend{c.Customer, c.Currency, c.Invoker, c.EventType}
		if _, ok := sums[k]; !ok {
			spends = append(spends, k)
		}
		sums[k] = addSat(sums[k], c.Amount)
		first, last, stream = min(first, c.N), max(last, c.N), c.StreamID
	}
	slices.SortFunc(spends, func(x, y spend) int {
		return cmp.Or(compareUUID(x.customer.UUID(), y.customer.UUID()), strings.Compare(x.currency, y.currency),
			strings.Compare(x.invoker, y.invoker), strings.Compare(x.eventType, y.eventType))
	})
	for _, k := range spends {
		sourceID := fmt.Sprintf("%d-%d:%s", first, last, k.invoker)
		if tag != "" {
			sourceID += ":" + tag
		}
		key, err := NewIdempotencyKey(UsageOperation(k.eventType), stream.String(), sourceID)
		if err != nil {
			return err
		}
		if _, _, _, err := s.spendBalanceThenOwedTx(ctx, q, k.customer, k.invoker, k.currency, key, sums[k], true); err != nil {
			return err
		}
		if c := (UsageAccount{Customer: k.customer.UUID(), Currency: k.currency}); !slices.Contains(settled.changed, c) {
			settled.changed = append(settled.changed, c)
		}
	}
	return nil
}

// StoredUsage settles a sync's items an earlier attempt already stored, as
// their copies hold them (the first copy wins): their failed charges, and
// the copies whose postings the sync queues, each dated by its period's end.
func (s *MoneyService) StoredUsage(ctx context.Context, q *gen.Queries, settled *UsageSettlement, merchantID uuid.UUID, copies []eventstore.UsageEvent) ([]eventstore.UsageEvent, error) {
	var accounts []account
	for _, e := range copies {
		if e.Outcome != eventstore.UsageRefused {
			accounts = append(accounts, account{e.CustomerID.UUID(), e.Currency})
		}
	}
	// The attempt that stored them may have opened their accounts in a
	// transaction that rolled back.
	_, anchors, err := s.openAccounts(ctx, q, merchantID, accounts)
	if err != nil {
		return nil, err
	}
	var charges []FailedCharge
	var queued []eventstore.UsageEvent
	for _, e := range copies {
		if e.Outcome == eventstore.UsageRefused {
			continue
		}
		if e.Outcome == eventstore.UsageFailed && e.Charged > 0 {
			n, err := safecast.Convert[int64](e.N)
			if err != nil {
				return nil, fmt.Errorf("stored usage %s: n out of range: %w", e.EventID, err)
			}
			charges = append(charges, FailedCharge{Customer: e.CustomerID, Currency: e.Currency, Invoker: e.Invoker, EventType: e.EventType,
				StreamID: e.StreamID, N: n, Amount: e.Charged})
		}
		if len(e.Charges) == 0 {
			continue
		}
		_, end, err := anchors[account{e.CustomerID.UUID(), e.Currency}].period(e.PeriodStartsAt)
		if err != nil {
			return nil, err
		}
		e.PeriodEndsAt = end
		queued = append(queued, e)
	}
	return queued, s.ChargeFailedUsage(ctx, q, settled, charges, "stored")
}

// countThrottles adds an intake's rate-limit counts to the admission store
// once its transaction commits.
func (s *MoneyService) countThrottles(ctx context.Context, q *gen.Queries, merchant uuid.UUID, now time.Time, counts map[uuid.UUID][]admissionstate.Count) {
	if s.admission == nil || len(counts) == 0 {
		return
	}
	store := s.admission
	apply := func(ctx context.Context) {
		for customer, cs := range counts {
			if err := store.Count(ctx, merchant, customer, now, cs); err != nil && s.db.Log != nil {
				s.db.Log.WarnContext(ctx, "usage intake: rate-limit counts were not written", "customer_id", customer, logx.Err(err))
			}
		}
	}
	if !db.AfterCommit(q, apply) {
		apply(ctx)
	}
}
