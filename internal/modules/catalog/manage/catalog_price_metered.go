package manage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// meteredTerms validates a metered price's terms and gives them canonical,
// as its row stores them: money in native units of its currency.
func meteredTerms(reg currency.Registry, req billing.CreatePriceParams) (*models.MeteredPrice, error) {
	if req.FixedPriceTerms != nil || req.Metered == nil {
		return nil, apperr.Invalidf("a metered price requires metered terms")
	}
	if req.EffectiveFrom != nil && req.EffectiveUntil != nil && !req.EffectiveUntil.After(*req.EffectiveFrom) {
		return nil, apperr.Invalidf("effective_until must be strictly after effective_from").WithParam("effective_until")
	}
	for _, key := range []struct{ value, name string }{{req.Key, "price"}, {req.Metered.Meter, "meter"}} {
		if err := syntax.ValidateApplicationKey(strings.TrimSpace(key.value), key.name); err != nil {
			return nil, apperr.Invalidf("%v", err)
		}
	}
	if req.Currency != "" {
		if err := moneyutil.ValidateBalanceCurrency(string(req.Currency)); err != nil {
			return nil, apperr.Invalidf("%v", err)
		}
	}
	if req.Currency == "" && req.Metered.Pricing.Model != catalogwire.ModelDynamic {
		return nil, apperr.Invalidf("a metered price with amounts names its currency; only a dynamic price charges each usage in its own").WithParam("currency")
	}
	terms, err := models.StoredMetered(reg, req.Currency, req.Metered)
	if err != nil {
		return nil, apperr.Invalidf("metered price: %v", err)
	}
	terms.Meter = strings.TrimSpace(terms.Meter)
	if err := catalogrules.ValidateUsagePrice("metered price", &terms.Pricing); err != nil {
		return nil, apperr.Invalidf("%v", err)
	}
	if err := catalogrules.ValidateFilter("metered price", &terms.Filter); err != nil {
		return nil, apperr.Invalidf("%v", err)
	}
	if len(terms.Filter) == 0 {
		terms.Filter = nil
	}
	for _, values := range terms.Filter {
		slices.Sort(values)
	}
	return terms, nil
}

type meteredWindow struct {
	From     *time.Time           `json:"effective_from"`
	Until    *time.Time           `json:"effective_until"`
	Currency catalogwire.Currency `json:"currency"`
	Metered  *models.MeteredPrice `json:"metered"`
	id       uuid.UUID
}

func intervalBound(t *time.Time) catalogwire.Field[time.Time] {
	if t == nil {
		return catalogwire.Null[time.Time]()
	}
	return catalogwire.Value(t.UTC())
}

func boundValue(f catalogwire.Field[time.Time]) *time.Time {
	if f.Null {
		return nil
	}
	t := f.Value.UTC()
	return &t
}

func compareWindowStarts(a, b meteredWindow) int {
	switch {
	case a.From == nil && b.From == nil:
		return 0
	case a.From == nil:
		return -1
	case b.From == nil:
		return 1
	default:
		return a.From.Compare(*b.From)
	}
}

func sortMeteredWindows(windows []meteredWindow) {
	for i := range windows {
		windows[i].From = boundValue(intervalBound(windows[i].From))
		windows[i].Until = boundValue(intervalBound(windows[i].Until))
	}
	slices.SortFunc(windows, compareWindowStarts)
}

func sameWindowIdentity(a, b meteredWindow) bool {
	return sameTimePtr(a.From, b.From) && a.Currency == b.Currency &&
		bytes.Equal(catalogJSON(a.Metered), catalogJSON(b.Metered))
}

func declaredMeteredWindows(d catalogwire.ApplyPrice, units currency.Registry) ([]meteredWindow, []pricedTerms, error) {
	if d.Archived.Value {
		return nil, nil, nil
	}
	entries := d.Schedule
	if entries == nil {
		entries = []catalogwire.MeteredPriceInterval{{EffectiveFrom: catalogwire.Null[time.Time](), EffectiveUntil: catalogwire.Null[time.Time](), Currency: d.Currency, Metered: d.Metered}}
	}
	windows := make([]meteredWindow, 0, len(entries))
	terms := make([]pricedTerms, 0, len(entries))
	for _, entry := range entries {
		req := billing.CreatePriceParams{Kind: catalogwire.PriceMetered, Key: "metered", Currency: catalogwire.Currency(moneyutil.NormalizeCurrency(string(entry.Currency.Value))),
			Metered: entry.Metered, EffectiveFrom: boundValue(entry.EffectiveFrom), EffectiveUntil: boundValue(entry.EffectiveUntil)}
		native, err := storedTerms(units, req)
		if err != nil {
			return nil, nil, err
		}
		windows = append(windows, meteredWindow{From: req.EffectiveFrom, Until: req.EffectiveUntil, Currency: req.Currency, Metered: native.metered})
		terms = append(terms, native)
	}
	return windows, terms, nil
}

func (s *Service) meteredSafeTime() time.Time {
	return s.now().UTC().Add(retention.UsageClockSkew).Truncate(time.Microsecond).Add(time.Microsecond)
}

// Hold the affected event types through the whole file commit. Capture their
// history before installing any offers, so an initial file can establish a
// default and plan rates together.
func (s *Service) lockApplicationSchedules(ctx context.Context, q *gen.Queries, mid uuid.UUID, plan catalogPlan) error {
	meterKeys := map[string]bool{}
	remember := func(st *catalogObjectState) {
		if st != nil {
			for _, w := range st.schedule {
				meterKeys[w.Metered.Meter] = true
			}
		}
	}
	for _, obj := range plan.archive {
		remember(s.catalog.before[obj])
	}
	for productKey, product := range plan.document.Products {
		for key, price := range product.Prices {
			if price.Kind != catalogwire.PriceMetered {
				continue
			}
			remember(s.catalog.before[priceObject(productKey, key)])
			if !price.Archived.Value && price.Metered != nil {
				meterKeys[price.Metered.Meter] = true
			}
			for _, w := range price.Schedule {
				meterKeys[w.Metered.Meter] = true
			}
		}
	}
	if len(meterKeys) == 0 {
		return nil
	}
	var types []string
	for _, key := range slices.Sorted(maps.Keys(meterKeys)) {
		m, err := q.GetUsageMeterForUpdate(ctx, gen.GetUsageMeterForUpdateParams{MerchantID: mid, MeterKey: key})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		et := m.EventType
		if et == "" {
			et = m.Key
		}
		if !slices.Contains(types, et) {
			types = append(types, et)
		}
	}
	if err := q.LockUsageEventTypes(ctx, gen.LockUsageEventTypesParams{MerchantID: mid, EventTypes: types}); err != nil {
		return err
	}
	s.catalog.meteredSafeAt = s.meteredSafeTime()
	s.catalog.meteredHistory = make(map[string]bool, len(types))
	for _, eventType := range types {
		established, err := q.HasMeteredPricingHistory(ctx, gen.HasMeteredPricingHistoryParams{MerchantID: mid, EventTypes: []string{eventType}})
		if err != nil {
			return err
		}
		s.catalog.meteredHistory[eventType] = established
	}
	return nil
}

func (s *Service) meteredScheduleGuard(ctx context.Context, q *gen.Queries, mid, product uuid.UUID, key string, before, after []meteredWindow) (time.Time, bool, error) {
	var types []string
	for _, windows := range [][]meteredWindow{before, after} {
		for _, w := range windows {
			meter, err := q.GetUsageMeterForUpdate(ctx, gen.GetUsageMeterForUpdateParams{MerchantID: mid, MeterKey: w.Metered.Meter})
			if errors.Is(err, pgx.ErrNoRows) {
				return time.Time{}, false, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "the price's meter does not exist").WithParam("metered.meter")
			}
			if err != nil {
				return time.Time{}, false, err
			}
			eventType := meter.EventType
			if eventType == "" {
				eventType = w.Metered.Meter
			}
			if !slices.Contains(types, eventType) {
				types = append(types, eventType)
			}
		}
	}
	safe := s.catalog.meteredSafeAt
	if safe.IsZero() {
		if len(types) > 0 {
			if err := q.LockUsageEventTypes(ctx, gen.LockUsageEventTypesParams{MerchantID: mid, EventTypes: types}); err != nil {
				return time.Time{}, false, err
			}
		}
		safe = s.meteredSafeTime()
	}
	if len(before) > 0 {
		return safe, false, nil
	}
	for _, w := range after {
		if w.From == nil || w.From.Before(safe) {
			queryTypes := types
			if s.catalog.meteredHistory != nil {
				for _, eventType := range types {
					if s.catalog.meteredHistory[eventType] {
						return safe, false, nil
					}
				}
				queryTypes = nil
			}
			established, err := q.HasMeteredPricingHistory(ctx, gen.HasMeteredPricingHistoryParams{MerchantID: mid, ProductID: product, PriceKey: key, EventTypes: queryTypes})
			if err != nil {
				return time.Time{}, false, err
			}
			if store := s.catalogDatabase().EventStore(); established && len(queryTypes) > 0 && store != nil {
				// A sibling offer alone does not establish a dashboard scope.
				// UsageExists covers raw intake and retained rollups.
				established, err = store.UsageExists(ctx, queryTypes)
			}
			return safe, !established, err
		}
	}
	return safe, false, nil
}

// Compare the protected prefix by immutable version and clipped end. The
// ordered slices also identify every gap in that prefix.
func validateMeteredEdit(before, after []meteredWindow, safe time.Time, fresh bool) error {
	for i, w := range after {
		if w.From != nil && w.Until != nil && !w.Until.After(*w.From) {
			return apperr.Invalidf("effective_until must be strictly after effective_from").WithParam("effective_until")
		}
		if i > 0 && (w.From == nil || after[i-1].Until == nil || w.From.Before(*after[i-1].Until)) {
			return apperr.New(http.StatusConflict, billing.CodeMeteredPriceOverlap, "metered price windows overlap")
		}
	}
	if fresh {
		return nil
	}
	prefix := func(windows []meteredWindow) []meteredWindow {
		n := len(windows)
		for i, w := range windows {
			if w.From != nil && !w.From.Before(safe) {
				n = i
				break
			}
		}
		return windows[:n]
	}
	left, right := prefix(before), prefix(after)
	clip := func(end *time.Time) time.Time {
		if end == nil || end.After(safe) {
			return safe
		}
		return *end
	}
	if !slices.EqualFunc(left, right, func(a, b meteredWindow) bool {
		return a.id == b.id && sameWindowIdentity(a, b) && clip(a.Until).Equal(clip(b.Until))
	}) {
		return apperr.Invalidf("metered price history is protected; earliest safe effective time is %s", safe.Format(time.RFC3339Nano))
	}
	return nil
}

func (s *Service) applyMeteredSchedule(ctx context.Context, product *models.Product, key string, decl catalogwire.ApplyPrice) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	prices, err := s.requirePriceService()
	if err != nil {
		return err
	}
	q := s.catalogDatabase().Gen(ctx)
	st := s.catalog.before[priceObject(product.Key, key)]
	var before []meteredWindow
	if st != nil {
		if string(st.fields["kind"]) != `"metered"` {
			return apperr.Invalidf("price key %q cannot change kind", key)
		}
		before = st.schedule
	}
	units, err := s.merchantUnits(ctx)
	if err != nil {
		return err
	}
	after, terms, err := declaredMeteredWindows(decl, units)
	if err != nil {
		return err
	}
	var pinned *models.Price
	if decl.ID != "" {
		pinned, err = prices.GetByPublicID(ctx, billing.PriceID(decl.ID))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if pinned == nil || pinned.ProductID != product.ID || pinned.Key != key || pinned.Metered == nil {
			return apperr.Invalidf("price id does not select this metered offer")
		}
	}
	for i := range after {
		if ii := slices.IndexFunc(before, func(w meteredWindow) bool { return sameWindowIdentity(w, after[i]) }); ii >= 0 {
			after[i].id = before[ii].id
		}
		if pinned != nil {
			if !sameWindowIdentity(windowForPrice(pinned), after[i]) {
				return apperr.Invalidf("price id does not select this product/key and terms")
			}
			after[i].id = pinned.ID
		}
	}
	safe, fresh, err := s.meteredScheduleGuard(ctx, q, mid.UUID(), product.ID, key, before, after)
	if err != nil {
		return err
	}
	if decl.Archived.Value {
		after = withdrawMeteredWindows(before, safe)
	}
	if err := validateMeteredEdit(before, after, safe, true); err != nil {
		return err
	}
	// Check conflicts in the proposed catalog before choosing a refusal.
	// A history refusal rolls back this offer's savepoint.
	historyErr := validateMeteredEdit(before, after, safe, fresh)
	var overlaps catalogOverlaps
	if historyErr != nil {
		overlaps, err = readCatalogOverlaps(ctx, q, mid.UUID(), true)
		if err != nil {
			return err
		}
	}
	if err := writeMeteredBounds(ctx, prices, before, after); err != nil {
		return err
	}
	for i, w := range after {
		if slices.ContainsFunc(before, func(old meteredWindow) bool { return old.id == w.id }) {
			continue
		}
		t := terms[i]
		t.req.ProductID, t.req.Key = billing.ProductID(product.ID), key
		id := w.id
		if id == uuid.Nil {
			id = t.id(product.ID, key)
		}
		if _, err := s.writeCatalogPrice(ctx, priceWrite{terms: t, product: product, id: id}); err != nil {
			return err
		}
	}
	if historyErr != nil {
		if err := overlaps.refuseNew(ctx, q, mid.UUID()); err != nil {
			return err
		}
	}
	return historyErr
}

func withdrawMeteredWindows(before []meteredWindow, safe time.Time) []meteredWindow {
	var after []meteredWindow
	for _, w := range before {
		if w.From != nil && !w.From.Before(safe) {
			break
		}
		if w.Until == nil || w.Until.After(safe) {
			w.Until = &safe
		}
		after = append(after, w)
	}
	return after
}

func windowForPrice(p *models.Price) meteredWindow {
	return meteredWindow{From: p.EffectiveFrom, Until: p.EffectiveUntil, Currency: catalogwire.Currency(p.Currency), Metered: p.Metered, id: p.ID}
}

// Vacate displaced windows before opening up any newly available coverage.
func writeMeteredBounds(ctx context.Context, prices *catalog.PriceService, before, after []meteredWindow) error {
	for _, old := range before {
		if !slices.ContainsFunc(after, func(w meteredWindow) bool { return w.id == old.id }) {
			if err := prices.SetArchived(ctx, old.id, true); err != nil {
				return err
			}
		}
	}
	for _, expanding := range []bool{false, true} {
		for _, old := range before {
			i := slices.IndexFunc(after, func(w meteredWindow) bool { return w.id == old.id })
			if i < 0 || sameTimePtr(old.Until, after[i].Until) {
				continue
			}
			end := after[i].Until
			if (end == nil || old.Until != nil && end.After(*old.Until)) == expanding {
				if err := prices.SetEffectiveUntil(ctx, old.id, end); err != nil {
					return priceLookup(err)
				}
			}
		}
	}
	return nil
}

func (s *Service) checkMeteredPrice(ctx context.Context, q *gen.Queries, mid uuid.UUID, terms *models.MeteredPrice, archived bool) error {
	if s.catalogDatabase().EventStore() == nil {
		return apperr.New(http.StatusConflict, billing.CodeEventStoreRequired, "a metered price requires an event store")
	}
	row, err := q.GetUsageMeterForUpdate(ctx, gen.GetUsageMeterForUpdateParams{MerchantID: mid, MeterKey: terms.Meter})
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "the price's meter does not exist").WithParam("metered.meter")
	}
	if err != nil {
		return err
	}
	if archived {
		return nil
	}
	agg := catalogwire.Aggregation(row.Aggregation)
	if agg == "" {
		agg = catalogwire.AggregationSum
	}
	if err := catalogrules.ValidateMeterPrice("metered price", agg, terms.Pricing); err != nil {
		return apperr.Invalidf("%v", err)
	}
	var dimensions map[string]string
	if err := json.Unmarshal(row.Dimensions, &dimensions); err != nil {
		return err
	}
	if err := catalogrules.ValidateDimensions("metered price", dimensions, terms.Filter, &terms.Pricing); err != nil {
		return apperr.Invalidf("%v", err)
	}
	return nil
}

func meteredCreateWindows(before []meteredWindow, next meteredWindow) []meteredWindow {
	after := slices.Clone(before)
	if i := slices.IndexFunc(after, func(w meteredWindow) bool { return sameWindowIdentity(w, next) }); i >= 0 {
		after[i].Until = boundValue(intervalBound(next.Until))
		return after
	}
	for i, w := range after {
		if w.Until == nil && compareWindowStarts(w, next) < 0 {
			after[i].Until = next.From
		}
	}
	after = append(after, next)
	sortMeteredWindows(after)
	return after
}

func (s *Service) editMeteredPrice(ctx context.Context, prices *catalog.PriceService, current *models.Price, req UpdatePriceRequest) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	rows, err := prices.ListActiveByKey(ctx, mid.UUID(), current.ProductID, current.Key)
	if err != nil {
		return err
	}
	before := make([]meteredWindow, 0, len(rows))
	for _, row := range rows {
		before = append(before, windowForPrice(row))
	}
	after := slices.Clone(before)
	if req.SetEffectiveUntil && !sameTimePtr(current.EffectiveUntil, req.EffectiveUntil) {
		if i := slices.IndexFunc(after, func(w meteredWindow) bool { return w.id == current.ID }); i >= 0 {
			after[i].Until = req.EffectiveUntil
		} else {
			return apperr.Invalidf("cannot set an end on an archived metered version")
		}
	}
	if req.Archived != nil && !*req.Archived && current.Archived {
		after = append(after, windowForPrice(current))
		sortMeteredWindows(after)
	}
	safe, fresh, err := s.meteredScheduleGuard(ctx, s.catalogDatabase().Gen(ctx), mid.UUID(), current.ProductID, current.Key, before, after)
	if err != nil {
		return err
	}
	if req.Archived != nil && *req.Archived {
		after = withdrawMeteredWindows(after, safe)
	}
	if err := validateMeteredEdit(before, after, safe, fresh); err != nil {
		return err
	}
	if err := writeMeteredBounds(ctx, prices, before, after); err != nil {
		return err
	}
	if req.Archived != nil && !*req.Archived && current.Archived {
		if err := s.checkMeteredPrice(ctx, s.catalogDatabase().Gen(ctx), mid.UUID(), current.Metered, false); err != nil {
			return err
		}
		return priceLookup(prices.Activate(ctx, current.ID))
	}
	return nil
}
