package ledger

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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Usage is taken in, not priced: intake stamps each item with its meter
// cells and quantities under the price version in force for its customer
// when it occurred (its plan's, else the meter's default), its pricing period,
// the rate limits it counts in and, failed, its grace windows, and makes it
// one event in the event store. The event store's running totals
// (usage_periods) are the record: pending usage is their price less what
// postings took, and a posting takes the total less that. A failed item is
// not priced either: what its grace leaves is charged at once, with its own
// wallet transactions.
//
// Intake is two steps per sync in the caller's transaction, gathered in its
// UsageSettlement: PrepareUsageTx validates, stamps and locates, writing
// nothing; then CommitUsageTx writes what PostgreSQL keeps. The sync has the
// event store take the settlement's events last before it commits, and
// queues their posting (QueueUsage). Intake takes no customer's lock,
// except to change what that lock guards: to take usage from a metered
// entitlement's balance, or to charge a failed item's grace (a balance
// movement); it takes those locks at once, in one statement.

// ErrUsageOutsideIngestWindow refuses usage dated before the ingest window or
// ahead of the clock.
var ErrUsageOutsideIngestWindow = apperr.Invalidf("timestamp must be within the last %d days and not in the future", int(retention.UsageIngestWindow/retention.Day)).WithParam("timestamp")

// ErrUsagePropertiesTooLarge refuses usage whose properties, as compact JSON,
// are longer than billing.MaxUsagePropertiesBytes.
var ErrUsagePropertiesTooLarge = apperr.Invalidf("properties must be at most %d bytes as compact JSON", billing.MaxUsagePropertiesBytes).WithParam("properties")

// usageProperties are an item's properties as the event store keeps them:
// compact JSON of strings, numbers, booleans and objects, refused past
// billing.MaxUsagePropertiesBytes.
func usageProperties(m map[string]any) (string, error) {
	if len(m) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return "", apperr.Invalidf("properties must be a JSON object").WithParam("properties")
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(raw) > billing.MaxUsagePropertiesBytes {
		return "", ErrUsagePropertiesTooLarge
	}
	var decoded map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&decoded); err != nil {
		return "", apperr.Invalidf("properties must be a JSON object").WithParam("properties")
	}
	if path, ok := propertyValues(decoded, "properties"); !ok {
		return "", apperr.Invalidf("%s must be a string, number, boolean or object", path).WithParam(path)
	}
	return string(raw), nil
}

// propertyValues reports whether every value of object, nested objects'
// too, is a string, number, boolean or object; else the first that is not.
func propertyValues(object map[string]any, path string) (string, bool) {
	for _, k := range slices.Sorted(maps.Keys(object)) {
		switch v := object[k].(type) {
		case string, json.Number, bool:
		case map[string]any:
			if at, ok := propertyValues(v, path+"."+k); !ok {
				return at, false
			}
		default:
			return path + "." + k, false
		}
	}
	return "", true
}

// UsageItem is one usage event to take in.
type UsageItem struct {
	// EventID is the event's identity (eventstore.EventID of Source and ID);
	// StreamID the gate's stream that sent it, zero for the endpoint's.
	EventID    uuid.UUID
	StreamID   uuid.UUID
	Source, ID string
	Customer   billing.CustomerID
	Invoker    string
	Delegated  bool
	Currency   string
	EventType  string
	Properties map[string]any
	// Amount is the stated amount a dynamic card charges; a failed item's cost.
	Amount     *int64
	Failed     bool
	OccurredAt time.Time
	// AdmittedAt places an item in the windows current when its request was
	// admitted; nil, in those current when it occurred.
	AdmittedAt *time.Time
	// FailedWindows are the windows a failed item counts toward: its grace,
	// or its delegated invoker's cutoff.
	FailedWindows []FailedUsageWindow
	// properties are Properties as stored, set by PrepareUsageTx.
	properties string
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
	// allowance are what each customer's items take of its metered
	// entitlements, by meter and admission second; defs the limits declared.
	allowance map[uuid.UUID][]limits.Use
	defs      []limits.Definition
	// grants are the batch's customers' grants, read at once; taking are
	// the customers whose uses an allowance they hold or a stored balance
	// takes, locked with the failed items' customers.
	grants map[uuid.UUID][]limits.Grant
	taking []uuid.UUID
	failed []failedCharge
	// charged and forgiven split each failed item's stated amount.
	charged, forgiven []int64
	now               time.Time
	// anchors are the batch's accounts' period anchors, read once.
	anchors map[account]periodAnchor
	// subscriptions are the batch's customers' subscriptions anchoring
	// limit windows, read once.
	subscriptions map[uuid.UUID][]limits.Subscription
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
// transaction, counts what its items take of rate limits and metered
// entitlements and reads its failed items' grace. stored are copies an
// earlier attempt of the batch stored (StoredUsage settles them): their
// attempt rolled back what they took of metered entitlements, so they take
// it again, at their admission. It locks only the customers whose usage
// takes from a metered entitlement or whose items charge a failure, in id
// order. It writes nothing. An item no price version or meter can stamp is
// refused alone.
func (s *Service) PrepareUsageTx(ctx context.Context, q *gen.Queries, settled *UsageSettlement, items []UsageItem, stored []eventstore.UsageEvent) (*UsageIntake, error) {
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
		events: make([]*eventstore.UsageEvent, len(items)), allowance: map[uuid.UUID][]limits.Use{}, now: now,
		charged: make([]int64, len(items)), forgiven: make([]int64, len(items))}
	var eventTypes []string
	currencies := s.UsageCurrencies()
	for i := range items {
		it := &items[i]
		if it.EventID == uuid.Nil {
			return nil, fmt.Errorf("usage item %d has no intake identity", i)
		}
		b.Results[i].Err = currencies.Check(ctx, it, now)
		if b.Results[i].Err == nil && !slices.Contains(eventTypes, it.EventType) {
			eventTypes = append(eventTypes, it.EventType)
		}
	}
	stored = slices.DeleteFunc(slices.Clone(stored), func(e eventstore.UsageEvent) bool { return e.Outcome != eventstore.UsageSucceeded })
	for _, e := range stored {
		if !slices.Contains(eventTypes, e.EventType) {
			eventTypes = append(eventTypes, e.EventType)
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
	for _, e := range stored {
		if a := (account{e.CustomerID.UUID(), e.Currency}); !seen[a] {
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
	b.defs = defs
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
	if len(defs) > 0 && len(customers) > 0 {
		tiers := make(map[uuid.UUID][]string, len(customers))
		for _, c := range customers {
			tiers[c] = b.reader(q, c, now).Tiers
		}
		if b.grants, err = limits.LoadGrants(ctx, q, merchantID, now, customers, tiers); err != nil {
			return nil, err
		}
		if keys := limits.SubscriptionAnchored(defs); len(keys) > 0 {
			if b.subscriptions, err = limits.LoadSubscriptions(ctx, q, merchantID, customers, keys); err != nil {
				return nil, err
			}
		}
		for _, c := range customers {
			if granted[c], err = b.reader(q, c, now).Held(ctx, defs); err != nil {
				return nil, err
			}
		}
	}

	stamped, err := s.stampItems(ctx, q, b, defs, meters, granted, anchors)
	if err != nil {
		return nil, err
	}
	b.stamped = stamped
	if err := s.locateItems(ctx, q, b, defs, stamped); err != nil {
		return nil, err
	}
	if err := b.addStoredUses(defs, meters, stored); err != nil {
		return nil, err
	}
	if err := s.lockWhereGuarded(ctx, q, b, defs); err != nil {
		return nil, err
	}
	// Counted once.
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
	return limits.Customer{Q: q, MerchantID: b.merchant, CustomerID: customer, Now: at,
		Tiers: tiers, CurrencyTiers: currencyTiers, Grants: b.grants[customer], Subscriptions: b.subscriptions[customer]}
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

// stampItems resolves each item's pricing period, the price versions it is
// rated at (cardsFor: its plan's when it occurred, else its meters'
// defaults), and its meter cells' quantities
// (and stated amounts under a dynamic price). Nothing is priced: postings
// and reads price the period's totals.
func (s *Service) stampItems(ctx context.Context, q *gen.Queries, b *UsageIntake, defs []limits.Definition, meters map[string]limits.Meter,
	granted map[uuid.UUID]map[string]bool, anchors map[account]periodAnchor) ([]stampedItem, error) {
	stamped := make([]stampedItem, len(b.items))
	pricing, err := b.usagePricing(ctx, q)
	if err != nil {
		return nil, err
	}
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
		usage := limits.Usage{EventType: it.EventType, Properties: it.Properties}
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
		cards, err := pricing.cardsFor(it.Customer.UUID(), it.EventType, it.Currency, it.OccurredAt)
		if err != nil {
			b.Results[i].Err = err
			continue
		}
		quantities, err := usageQuantities(cards, eventFields{Event: catalogrules.Event{Properties: it.Properties}, Amount: it.Amount})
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

// usagePricing reads what prices the batch's priced items: the live metered
// prices of their event types and their customers' plans over their times.
func (b *UsageIntake) usagePricing(ctx context.Context, q *gen.Queries) (*usagePricing, error) {
	var eventTypes []string
	var customers []uuid.UUID
	var since, until time.Time
	seen := map[uuid.UUID]bool{}
	for i, it := range b.items {
		if b.Results[i].Err != nil || it.Failed {
			continue
		}
		if !slices.Contains(eventTypes, it.EventType) {
			eventTypes = append(eventTypes, it.EventType)
		}
		if c := it.Customer.UUID(); !seen[c] {
			seen[c] = true
			customers = append(customers, c)
		}
		if since.IsZero() || it.OccurredAt.Before(since) {
			since = it.OccurredAt
		}
		if it.OccurredAt.After(until) {
			until = it.OccurredAt
		}
	}
	return loadUsagePricing(ctx, q, b.merchant, eventTypes, customers, since, until)
}

// lockWhereGuarded takes, in one statement in id order, the customer lock
// of each failed item's customer and of each customer whose uses an
// allowance it holds, or its stored balance, takes; others' uses take
// nothing.
func (s *Service) lockWhereGuarded(ctx context.Context, q *gen.Queries, b *UsageIntake, defs []limits.Definition) error {
	guarded := map[uuid.UUID]bool{}
	var unheld []uuid.UUID
	for customer, uses := range b.allowance {
		lines, err := b.reader(q, customer, b.now).LineKeys(ctx, defs)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(uses, func(u limits.Use) bool { return heldOn(defs, lines, u.Meter) }) {
			guarded[customer] = true
			continue
		}
		unheld = append(unheld, customer)
	}
	if len(unheld) > 0 {
		stored, err := limits.LoadBalances(ctx, q, b.merchant, unheld)
		if err != nil {
			return err
		}
		for _, customer := range unheld {
			if slices.ContainsFunc(b.allowance[customer], func(u limits.Use) bool { _, ok := stored[customer][u.Meter]; return ok }) {
				guarded[customer] = true
			}
		}
	}
	b.taking = slices.SortedFunc(maps.Keys(guarded), compareUUID)
	for i, it := range b.items {
		if b.Results[i].Err == nil && it.Failed && !it.Delegated && len(it.FailedWindows) > 0 {
			guarded[it.Customer.UUID()] = true
		}
	}
	if len(guarded) == 0 {
		return nil
	}
	return q.LockBalanceCustomers(ctx, gen.LockBalanceCustomersParams{MerchantID: b.merchant, CustomerIds: slices.SortedFunc(maps.Keys(guarded), compareUUID)})
}

// heldOn reports whether lines hold an allowance on meter.
func heldOn(defs []limits.Definition, lines map[string]bool, meter string) bool {
	return slices.ContainsFunc(defs, func(d limits.Definition) bool { return d.Allowance() && d.Meter == meter && lines[d.Key] })
}

// locateItems places each failed item in its grace or cutoff windows, adds
// what each item counts to the rate limits the customer holds, and sums what
// it takes of each metered entitlement's meter.
func (s *Service) locateItems(ctx context.Context, q *gen.Queries, b *UsageIntake, defs []limits.Definition, stamped []stampedItem) error {
	lines := map[uuid.UUID]map[string]bool{}
	for i := range b.items {
		it, res, p := b.items[i], &b.Results[i], &stamped[i]
		if res.Err != nil {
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
		if len(p.units) == 0 {
			continue
		}
		held, ok := lines[customer]
		if !ok {
			var err error
			if held, err = b.reader(q, customer, b.now).LineKeys(ctx, defs); err != nil {
				return err
			}
			lines[customer] = held
		}
		taken := map[string]bool{}
		for _, def := range defs {
			units := p.units[def.Key]
			switch {
			case units == 0:
			case def.Throttle():
				// A rate limit counts in the admission store, once the sync
				// commits; the event store keeps no rows of it.
				if held[def.Key] {
					p.throttles = admissionstate.AddCount(p.throttles, admissionstate.Count{Throttle: limits.Counter(def.Meter, def.Reset), Capacity: def.Capacity, At: at, Units: units})
				}
			case def.Allowance() && !taken[def.Meter]:
				// Every allowance on a meter counts its units alike; the
				// commit takes them from the one that applies.
				taken[def.Meter] = true
				b.allowance[customer] = addUse(b.allowance[customer], limits.Use{Meter: def.Meter, Units: units, At: at.Truncate(time.Second)})
			}
		}
	}
	return nil
}

// addStoredUses adds what copies an earlier attempt stored take of metered
// entitlements, measured as they were stored, at their admission.
func (b *UsageIntake) addStoredUses(defs []limits.Definition, meters map[string]limits.Meter, stored []eventstore.UsageEvent) error {
	for _, e := range stored {
		// Numbers decode exactly, as a live event's properties do.
		var properties map[string]any
		if e.Properties != "" {
			dec := json.NewDecoder(strings.NewReader(e.Properties))
			dec.UseNumber()
			if err := dec.Decode(&properties); err != nil {
				return fmt.Errorf("stored usage %s: properties: %w", e.EventID, err)
			}
		}
		usage := limits.Usage{EventType: e.EventType, Properties: properties}
		customer := e.CustomerID.UUID()
		taken := map[string]bool{}
		for _, def := range defs {
			if !def.Allowance() || taken[def.Meter] {
				continue
			}
			// A measurement the store took is not refused now: it takes nothing.
			units, err := limits.Units(def, meters, usage)
			if err != nil || units == 0 {
				continue
			}
			taken[def.Meter] = true
			b.allowance[customer] = addUse(b.allowance[customer], limits.Use{Meter: def.Meter, Units: units, At: e.AdmittedAt.UTC().Truncate(time.Second)})
		}
	}
	return nil
}

// addUse adds u to uses, summed with a use of its meter and second.
func addUse(uses []limits.Use, u limits.Use) []limits.Use {
	for i := range uses {
		if uses[i].Meter == u.Meter && uses[i].At.Equal(u.At) {
			uses[i].Units = addSat(uses[i].Units, u.Units)
			return uses
		}
	}
	return append(uses, u)
}

// takeAllowances takes the locked customers' synced uses from their
// metered entitlements and stores the balances in one statement.
func (s *Service) takeAllowances(ctx context.Context, q *gen.Queries, b *UsageIntake) error {
	if len(b.taking) == 0 {
		return nil
	}
	customers := b.taking
	balances, err := limits.LoadBalances(ctx, q, b.merchant, customers)
	if err != nil {
		return err
	}
	var saved []limits.Saved
	for _, c := range customers {
		reader := b.reader(q, c, b.now)
		reader.Balances = balances[c]
		reader.Period = func(ctx context.Context, unit string, at time.Time) (time.Time, time.Time, error) {
			if a, ok := b.anchors[account{c, unit}]; ok {
				return a.period(at)
			}
			return s.PricingPeriod(ctx, q, b.merchant, c, unit, at)
		}
		taken, err := reader.Take(ctx, b.defs, b.allowance[c])
		if err != nil {
			return err
		}
		saved = append(saved, taken...)
	}
	return limits.SaveBalances(ctx, q, b.merchant, saved)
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

// admittedAt is when an item's request was admitted, its windows' instant:
// its AdmittedAt, else when it occurred (Check dates an item naming neither
// at intake), never later than now. A backfill counts in the windows of its
// own time, not today's.
func admittedAt(it UsageItem, now time.Time) time.Time {
	at := it.OccurredAt
	if it.AdmittedAt != nil {
		at = *it.AdmittedAt
	}
	if at.IsZero() || at.After(now) {
		return now
	}
	return at.UTC()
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
		Invoker: it.Invoker, InvokerType: invokerType, Outcome: outcome, Source: it.Source, ID: it.ID, StreamID: it.StreamID,
		OccurredAt: it.OccurredAt, AdmittedAt: admitted, PeriodStartsAt: p.period, PeriodEndsAt: p.end,
		Properties: it.properties, Stated: it.Amount,
		Charged: charged, Forgiven: forgiven, Charges: p.charges, Limits: p.limits}
}

// CommitUsageTx, in the caller's transaction, takes what the batch's items
// take of the customers' metered entitlements, under the locks the
// preparation took, and posts what failed items charge.
// The batch's events and the balances its failed items moved join its
// settlement, which the event store takes once the transaction committed.
func (s *Service) CommitUsageTx(ctx context.Context, q *gen.Queries, b *UsageIntake) error {
	if b == nil {
		return nil
	}
	if err := s.takeAllowances(ctx, q, b); err != nil {
		return err
	}
	failed := make([]FailedCharge, 0, len(b.failed))
	for _, f := range b.failed {
		it := b.items[f.item]
		failed = append(failed, FailedCharge{Customer: it.Customer, Currency: it.Currency, Invoker: it.Invoker, EventType: it.EventType, Amount: f.amount})
	}
	if err := s.ChargeFailedUsage(ctx, q, b.settled, failed, ""); err != nil {
		return err
	}
	for _, e := range b.events {
		if e != nil {
			b.settled.events = append(b.settled.events, *e)
		}
	}
	s.viewPendingCommitted(q, b.merchant, b.events)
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
func (s *Service) openAccounts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, accounts []account) ([]uuid.UUID, map[account]periodAnchor, error) {
	slices.SortFunc(accounts, func(x, y account) int {
		return cmp.Or(compareUUID(x.customer, y.customer), strings.Compare(x.currency, y.currency))
	})
	accounts = slices.Compact(accounts)
	var customers []uuid.UUID
	if len(accounts) > 0 {
		balances := make([]CustomerCurrency, len(accounts))
		for i, a := range accounts {
			if i == 0 || a.customer != accounts[i-1].customer {
				customers = append(customers, a.customer)
			}
			balances[i] = CustomerCurrency{Customer: a.customer, Currency: a.currency}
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
func (s *Service) periodAnchorFor(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string) (periodAnchor, error) {
	a := account{customerID, currency}
	anchors, err := s.periodAnchors(ctx, q, merchantID, []account{a})
	return anchors[a], err
}

// periodAnchors are accounts' period anchors and boundaries: the merchant's
// terms are read once per currency, the customers' anchors in one read.
func (s *Service) periodAnchors(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, accounts []account) (map[account]periodAnchor, error) {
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
			rows, err := q.ListCustomersReceivables(ctx, gen.ListCustomersReceivablesParams{MerchantID: merchantID, CustomerIds: customers,
				RowLimit: int32(min(len(customers)*len(catalog.Currencies()), math.MaxInt32))}) // #nosec G115 -- clamped to int32
			if err != nil {
				return nil, err
			}
			have := map[uuid.UUID]gen.BillingReceivable{}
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
	s     *Service
	units *currency.Registry
}

func (s *Service) UsageCurrencies() *UsageCurrencies { return &UsageCurrencies{s: s} }

// Check normalizes an item and refuses one intake does not take for its own
// fields, reading nothing but the merchant's units. Intake runs it, and so
// does the transaction that opens a new customer's accounts ahead of a sync
// or batch: it opens nothing for an item intake refuses.
func (u *UsageCurrencies) Check(ctx context.Context, it *UsageItem, now time.Time) error {
	it.EventType = strings.TrimSpace(it.EventType)
	it.Invoker = strings.TrimSpace(it.Invoker)
	it.Currency = normalizeCurrency(it.Currency)
	if it.OccurredAt.IsZero() {
		it.OccurredAt = now
	}
	it.OccurredAt = instant(it.OccurredAt)
	properties, propertiesErr := usageProperties(it.Properties)
	it.properties = properties
	switch {
	case it.Customer.IsZero():
		return apperr.Invalidf("customer_id required").WithParam("customer_id")
	case it.EventType == "" || len(it.EventType) > 255:
		return apperr.Invalidf("event_type must contain 1 to 255 bytes").WithParam("event_type")
	case !u.Supported(ctx, it.Currency):
		return apperr.New(400, billing.CodeCurrencyUnsupported, "currency is not supported").WithParam("currency")
	case it.Amount != nil && *it.Amount < 0:
		return apperr.Invalidf("amount must be nonnegative").WithParam("amount")
	case it.Failed && it.Amount == nil:
		return apperr.Invalidf("failed usage must state amount").WithParam("amount")
	case len(it.Invoker) > 255:
		return apperr.Invalidf("invoker must be at most 255 bytes").WithParam("invoker")
	case it.Delegated && (!it.Failed || it.Invoker == ""):
		return apperr.Invalidf("a delegated invoker reports only failed usage, and names its invoker").WithParam("invoker_type")
	case propertiesErr != nil:
		return propertiesErr
	case it.OccurredAt.Before(now.Add(-retention.UsageIngestWindow)) || it.OccurredAt.After(now.Add(retention.UsageClockSkew)):
		return ErrUsageOutsideIngestWindow
	}
	return nil
}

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
	Amount    int64
}

// ChargeFailedUsage charges an intake's failed items in one spend per
// customer, currency, invoker and event type, keyed by the settlement's id
// (and tag, which tells two sets of one settlement apart): the work grows
// with those, not with the items. Each attempt mints its own id, so the key
// is never met again.
func (s *Service) ChargeFailedUsage(ctx context.Context, q *gen.Queries, settled *UsageSettlement, charges []FailedCharge, tag string) error {
	type spend struct {
		customer                     billing.CustomerID
		currency, invoker, eventType string
	}
	sums := map[spend]int64{}
	var spends []spend
	for _, c := range charges {
		if c.Amount <= 0 {
			continue
		}
		k := spend{c.Customer, c.Currency, c.Invoker, c.EventType}
		if _, ok := sums[k]; !ok {
			spends = append(spends, k)
		}
		sums[k] = addSat(sums[k], c.Amount)
	}
	slices.SortFunc(spends, func(x, y spend) int {
		return cmp.Or(compareUUID(x.customer.UUID(), y.customer.UUID()), strings.Compare(x.currency, y.currency),
			strings.Compare(x.invoker, y.invoker), strings.Compare(x.eventType, y.eventType))
	})
	for _, k := range spends {
		sourceID := "failed:" + k.invoker
		if tag != "" {
			sourceID += ":" + tag
		}
		// A resend after a lost answer is a new attempt and charges again,
		// until failed usage is charged at posting.
		key, err := NewIdempotencyKey(UsageOperation(k.eventType), settled.id.String(), sourceID)
		if err != nil {
			return err
		}
		_, owed, _, err := s.spendBalanceThenOwedTx(ctx, q, k.customer, k.invoker, k.currency, key, sums[k])
		if err != nil {
			return err
		}
		if err := s.billFailedCharge(ctx, q, k.customer.UUID(), k.currency, k.eventType, owed); err != nil {
			return err
		}
		if c := (UsageAccount{Customer: k.customer.UUID(), Currency: k.currency}); !slices.Contains(settled.changed, c) {
			settled.changed = append(settled.changed, c)
		}
	}
	return nil
}

// failedUsageSource is the usage invoice line of what failed usage of an
// event type left owed.
func failedUsageSource(eventType string) string { return "failed_usage:" + eventType }

// billFailedCharge bills what a failed usage charge left owed beyond the
// wallet on the customer's draft usage invoice, opening one for the period
// now falls in: the customer is never held to debt no invoice lets it pay.
// It reads nothing from the event store. A sync's charges commit with its
// stream's progress, so its key is never met again.
func (s *Service) billFailedCharge(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency, eventType string, owed int64) error {
	if owed <= 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	a, err := s.lockUsageDraft(ctx, q, mid.UUID(), customer, currency)
	if err != nil {
		return err
	}
	if a.draft == nil {
		// Usage of an ended period still pending (due its grace after the
		// period's end) posts on that period's draft: the failure joins it,
		// never a later period's.
		at := a.now
		if due, err := q.GetPendingUsagePosting(ctx, gen.GetPendingUsagePostingParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency}); err == nil {
			at = earlier(at, due.Add(-UsageInvoiceGrace-time.Microsecond))
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		start, end, _, err := s.draftPeriod(ctx, q, a, pendingUsage{}, at)
		if err != nil {
			return err
		}
		if err := s.openDraftFor(ctx, q, a, start, end); err != nil {
			return err
		}
	}
	if err := q.AddUsageFailedLine(ctx, gen.AddUsageFailedLineParams{MerchantID: mid.UUID(), ID: uuidutil.NewV7(), InvoiceID: a.draft.ID, CustomerID: customer,
		Source: failedUsageSource(eventType), Amount: owed, Now: a.now}); err != nil {
		return err
	}
	if _, err := usage.AddDraftAmounts(ctx, s.db.InTx(q), mid.UUID(), a.draft.ID, owed, owed, a.now); err != nil {
		return err
	}
	return s.queueUsageBilling(ctx, q, customer, currency)
}

// StoredUsage settles an intake's events an earlier copy already stored, as
// those copies hold them (the first copy wins): their failed charges, and
// the copies whose postings intake queues, each dated by its period's end.
func (s *Service) StoredUsage(ctx context.Context, q *gen.Queries, settled *UsageSettlement, merchantID uuid.UUID, copies []eventstore.UsageEvent) ([]eventstore.UsageEvent, error) {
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
			charges = append(charges, FailedCharge{Customer: e.CustomerID, Currency: e.Currency, Invoker: e.Invoker, EventType: e.EventType, Amount: e.Charged})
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
func (s *Service) countThrottles(ctx context.Context, q *gen.Queries, merchant uuid.UUID, now time.Time, counts map[uuid.UUID][]admissionstate.Count) {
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
