package ledger

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
)

// BackfillRatedLine is one deterministic meter/cell/price-version rating output
// for a closed period in native units.
type BackfillRatedLine struct {
	MeterKey                string
	Cell                    string
	PriceID                 *uuid.UUID
	PublicPriceID           *billing.PriceID
	CustomerPriceOverrideID *uuid.UUID
	VersionID               uuid.UUID
	Quantity                int64
	Stated                  int64
	Amount                  int64
}

// BackfillDetailCovers checks the original charge stamps before a statement's
// cut, before either re-rating or adding staged events.
func BackfillDetailCovers(start, end, coverageEnd time.Time, events []eventstore.UsageEvent, history []eventstore.PeriodUsage, billed []gen.ListUsageInvoiceMeteredLinesRow) bool {
	detail, totals, billable := periodTotals{}, periodTotals{}, periodTotals{}
	for _, ev := range events {
		if !ev.OccurredAt.Before(coverageEnd) {
			continue
		}
		for _, ch := range ev.Charges {
			detail.add(start, lineKey{meter: ch.Meter, cell: ch.Cell, version: ch.PriceID}, ch.Quantity, ch.Stated)
			if ev.OccurredAt.Before(end) {
				billable.add(start, lineKey{meter: ch.Meter, cell: ch.Cell}, ch.Quantity, 0)
			}
		}
	}
	// Compare pre-allowance quantities on both sides. Invoice quantities are
	// net of allowances, so they can only establish a lower bound.
	for _, row := range history {
		if !row.PeriodStartsAt.Equal(start) {
			continue
		}
		if row.Overflow {
			return false
		}
		totals.add(start, lineKey{meter: row.Meter, cell: row.Cell, version: row.PriceID}, row.Quantity, row.Stated)
	}
	for k, q := range totals[start] {
		retained := detail.get(start, k)
		if retained == nil {
			if q.quantity != 0 || q.stated != 0 {
				return false
			}
		} else if retained.quantity != q.quantity || retained.stated != q.stated {
			return false
		}
		delete(detail[start], k)
	}
	for _, q := range detail[start] {
		if q.quantity != 0 || q.stated != 0 {
			return false
		}
	}

	measured := periodTotals{}
	for _, line := range billed {
		if line.MeteredQuantity == nil {
			continue
		}
		// The re-rater only takes one pricing period. A statement that
		// includes other pricing periods cannot be rebuilt from that input.
		if !line.PeriodStartsAt.Equal(start) {
			return false
		}
		k := lineKey{meter: strings.TrimPrefix(*line.Source, "metered:")}
		if line.Cell != nil {
			k.cell = *line.Cell
		}
		measured.add(start, k, *line.MeteredQuantity, 0)
	}
	for k, q := range measured[start] {
		if retained := billable.get(start, k); q.quantity > 0 && (retained == nil || retained.quantity < q.quantity) {
			return false
		}
	}
	return true
}

// ReRatePeriodEvents re-stamps active raw events against current bi-temporal
// metered prices and customer price overrides and prices the combined period
// totals (plus any rolled-up quantities when raw events have aged out) using
// the canonical period pricing engine.
func (s *Service) ReRatePeriodEvents(
	ctx context.Context,
	q *gen.Queries,
	merchantID, customerID uuid.UUID,
	currency string,
	periodStart, periodEnd time.Time,
	rawEvents []eventstore.UsageEvent,
	rolledUp []eventstore.PeriodUsage,
	stagedEvents []eventstore.UsageEvent,
) (int64, []BackfillRatedLine, error) {
	normCur := normalizeCurrency(currency)
	totals := periodTotals{}

	stagedIDs := make(map[uuid.UUID]struct{}, len(stagedEvents))
	for _, ev := range stagedEvents {
		stagedIDs[ev.EventID] = struct{}{}
	}

	// Filter raw events that are superseded by newly staged events with the same EventID.
	activeRaw := make([]eventstore.UsageEvent, 0, len(rawEvents))
	for _, ev := range rawEvents {
		if _, dup := stagedIDs[ev.EventID]; dup {
			continue
		}
		activeRaw = append(activeRaw, ev)
	}

	if len(activeRaw) > 0 || len(stagedEvents) > 0 {
		var eventTypes []string
		seenType := map[string]bool{}
		var since, until time.Time
		collectMeta := func(ev eventstore.UsageEvent) {
			if ev.EventType != "" && !seenType[ev.EventType] {
				seenType[ev.EventType] = true
				eventTypes = append(eventTypes, ev.EventType)
			}
			if !ev.OccurredAt.IsZero() {
				if since.IsZero() || ev.OccurredAt.Before(since) {
					since = ev.OccurredAt
				}
				if until.IsZero() || ev.OccurredAt.After(until) {
					until = ev.OccurredAt
				}
			}
		}
		for _, ev := range activeRaw {
			collectMeta(ev)
		}
		for _, ev := range stagedEvents {
			collectMeta(ev)
		}
		if since.IsZero() {
			since = periodStart
		}
		if until.IsZero() {
			until = periodEnd
		}

		policy, err := loadDunningAccessPolicy(ctx, s.db)
		if err != nil {
			return 0, nil, err
		}
		pricing, err := loadUsagePricing(ctx, q, merchantID, eventTypes, []uuid.UUID{customerID}, since, until, s.now(), policy)
		if err != nil {
			return 0, nil, err
		}

		stampOrFallback := func(ev eventstore.UsageEvent) {
			var props map[string]any
			if ev.Properties != "" {
				dec := json.NewDecoder(strings.NewReader(ev.Properties))
				dec.UseNumber()
				_ = dec.Decode(&props)
			}
			catEv := catalogrules.Event{Properties: props}
			cards, cerr := pricing.resolveForEvent(customerID, ev.EventType, normCur, ev.OccurredAt, catEv)
			if cerr == nil && len(cards) > 0 {
				qs, qerr := usageQuantities(cards, eventFields{Event: catEv, Amount: ev.Stated})
				if qerr == nil {
					for _, u := range qs {
						if u.priceable() != nil {
							continue
						}
						stated := int64(0)
						if u.card.Price.Model == catalog.ModelDynamic && u.stated != nil {
							stated = *u.stated
						}
						totals.add(periodStart, lineKey{meter: u.card.MeterKey, cell: u.cell, version: u.card.Version}, u.quantity, stated)
					}
					return
				}
			}
			for _, ch := range ev.Charges {
				totals.add(periodStart, lineKey{meter: ch.Meter, cell: ch.Cell, version: ch.PriceID}, ch.Quantity, ch.Stated)
			}
		}

		for _, ev := range activeRaw {
			stampOrFallback(ev)
		}
		for _, ev := range stagedEvents {
			stampOrFallback(ev)
		}
	}
	if len(activeRaw) == 0 {
		// Raw events aged out past EventsKeptDays: start from ClickHouse rollups.
		for _, ru := range rolledUp {
			if ru.PeriodStartsAt.UTC().Equal(periodStart.UTC()) && ru.Quantity != 0 {
				totals.add(periodStart, lineKey{meter: ru.Meter, cell: ru.Cell, version: ru.PriceID}, ru.Quantity, ru.Stated)
			}
		}
	}

	qs := totals.quantities(periodStart)
	if len(qs) == 0 {
		return 0, nil, nil
	}
	versionIDs := make([]uuid.UUID, 0, len(qs))
	for _, pq := range qs {
		versionIDs = append(versionIDs, pq.key.version)
	}
	versions, err := loadVersions(ctx, q, merchantID, versionIDs)
	if err != nil {
		return 0, nil, err
	}
	priced, err := versions.priceQuantities(qs)
	if err != nil {
		return 0, nil, err
	}

	var total int64
	lines := make([]BackfillRatedLine, 0, len(priced[periodStart]))
	for _, pl := range priced[periodStart] {
		vc := versions[pl.key.version]
		row := BackfillRatedLine{
			MeterKey:  pl.key.meter,
			Cell:      pl.key.cell,
			VersionID: pl.key.version,
			Quantity:  pl.Quantity,
			Stated:    pl.Stated,
			Amount:    pl.Amount,
		}
		if vc.override {
			id := vc.termsID
			row.CustomerPriceOverrideID = &id
		} else {
			id := vc.termsID
			row.PriceID = &id
			if !vc.card.PriceID.IsZero() {
				pid := vc.card.PriceID
				row.PublicPriceID = &pid
			}
		}
		total = addSat(total, pl.Amount)
		lines = append(lines, row)
	}
	slices.SortFunc(lines, func(a, b BackfillRatedLine) int {
		return cmp.Or(
			strings.Compare(a.MeterKey, b.MeterKey),
			strings.Compare(a.Cell, b.Cell),
			compareUUID(a.VersionID, b.VersionID),
		)
	})
	return total, lines, nil
}
