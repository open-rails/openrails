package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// limitReader reads the stored tiers and product allowances from the same
// connection as the limit windows.
func (s *Service) limitReader(ctx context.Context, database *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, now time.Time) (limits.Customer, error) {
	money := s.moneyService().WithDatabase(database)
	levels, err := money.CustomersTrustLevels(ctx, []uuid.UUID{customerID})
	if err != nil {
		return limits.Customer{}, err
	}
	tiers := []string{merchantconfig.DefaultTrustLevel}
	currencies := map[string]string{}
	for _, level := range levels[customerID] {
		if !slices.Contains(tiers, level.TrustLevel) {
			tiers = append(tiers, level.TrustLevel)
		}
		currencies[string(level.Currency)] = level.TrustLevel
	}
	return limits.Customer{Q: q, Events: s.rt.EventStore, MerchantID: merchantID, CustomerID: customerID,
		Tiers: tiers, CurrencyTiers: currencies, Now: now, Spend: money.RatedSpend(customerID, s.rt.FXProvider),
		Period: func(ctx context.Context, unit string, at time.Time) (time.Time, time.Time, error) {
			return money.PricingPeriod(ctx, q, merchantID, customerID, unit, at)
		}}, nil
}

// ListCustomerLimits is where the customer stands on every declared limit
// and on balance in each currency it holds one in, by key, in one page.
func (s *Service) ListCustomerLimits(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerLimit], error) {
	var out billing.ListPage[billing.CustomerLimit]
	if customer.IsZero() {
		return out, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	// One snapshot: a posting between a balance and its pending usage would
	// count that usage in neither.
	err = s.rt.DB.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		database, q := s.rt.DB.NewWithPgxTx(tx), gen.New(tx)
		reader, err := s.limitReader(ctx, database, q, mid.UUID(), customer.UUID(), s.now())
		if err != nil {
			return err
		}
		items, err := reader.List(ctx)
		if err != nil {
			return err
		}
		balances, err := s.moneyService().WithDatabase(database).BalanceLimits(ctx, q, customer.UUID())
		if err != nil {
			return err
		}
		out.Items = append(items, balances...)
		slices.SortStableFunc(out.Items, func(a, b billing.CustomerLimit) int {
			return cmp.Or(cmp.Compare(a.Limit, b.Limit), cmp.Compare(a.Unit, b.Unit))
		})
		return nil
	})
	return out, err
}

// ResetCustomerLimit restarts the customer's current calendar window of a
// limit now; reset reports whether this call did, false when its source_id
// replayed an earlier reset.
func (s *Service) ResetCustomerLimit(ctx context.Context, customer billing.CustomerID, params billing.ResetCustomerLimitParams) (out *billing.CustomerLimit, reset bool, err error) {
	if customer.IsZero() {
		return nil, false, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	key := strings.TrimSpace(params.Limit)
	if key == "" {
		return nil, false, apperr.Invalidf("limit is required").WithParam("limit")
	}
	sourceID := strings.TrimSpace(params.SourceID)
	if sourceID == "" || len(sourceID) > 255 {
		return nil, false, apperr.Invalidf("source_id must contain 1 to 255 bytes").WithParam("source_id")
	}
	if reason := strings.TrimSpace(params.Reason); reason == "" || utf8.RuneCountInString(reason) > 500 {
		return nil, false, apperr.Invalidf("reason is required (at most 500 characters)").WithParam("reason")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	var line billing.CustomerLimit
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		reset = false
		q := gen.New(tx)
		def, err := limits.Get(ctx, q, mid.UUID(), key)
		if err != nil {
			var refusal *apperr.Error
			if errors.As(err, &refusal) {
				return refusal.WithParam("limit")
			}
			return err
		}
		// Order resets, consumptions and captures under the same customer lock.
		if err := lockCustomer(ctx, q, mid.UUID(), customer.UUID()); err != nil {
			return err
		}
		now := s.now()
		reader, err := s.limitReader(ctx, s.rt.DB.NewWithPgxTx(tx), q, mid.UUID(), customer.UUID(), now)
		if err != nil {
			return err
		}
		// A retry answers the current standing without restarting again.
		priorKey, err := q.GetLimitReset(ctx, gen.GetLimitResetParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), SourceID: sourceID})
		switch {
		case err == nil && priorKey != def.Key:
			return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused,
				"source_id was already used to reset another limit").WithParam("source_id")
		case err == nil:
			line, err = reader.One(ctx, def)
			return err
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if !def.Reset.Kind.Calendar() {
			return apperr.Invalidf("limit %q must have a calendar week or month to reset", key).WithParam("limit")
		}
		calendar, err := limits.Locate(def.Reset, nil, limits.Anchors{}, now)
		if err != nil {
			return err
		}
		if err := q.RecordLimitReset(ctx, gen.RecordLimitResetParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(),
			LimitKey: def.Key, WindowStartsAt: now, WindowEndsAt: *calendar.EndsAt, SourceID: sourceID}); err != nil {
			return err
		}
		reset = true
		line, err = reader.One(ctx, def)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return &line, reset, nil
}

// lockCustomer makes the customer's row and takes its spend lock, which
// orders resets, consumptions and captures of its limits.
func lockCustomer(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) error {
	if err := db.EnsureCustomerRowQ(ctx, q, merchantID, customerID); err != nil {
		return err
	}
	_, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: customerID, MerchantID: merchantID})
	return err
}

// exactReader is limitReader for a decision under the customer's lock: the
// usage awaiting delivery to the event store is locked and read with it.
func (s *Service) exactReader(ctx context.Context, tx pgx.Tx, q *gen.Queries, merchantID, customerID uuid.UUID, now time.Time) (limits.Customer, error) {
	reader, err := s.limitReader(ctx, s.rt.DB.NewWithPgxTx(tx), q, merchantID, customerID, now)
	if err != nil {
		return reader, err
	}
	reader.Exact = true
	if s.rt.EventStore == nil {
		return reader, nil
	}
	rows, err := q.LockCustomerUsageDeliveries(ctx, gen.LockCustomerUsageDeliveriesParams{MerchantID: merchantID, CustomerID: customerID})
	if err != nil {
		return reader, err
	}
	for _, row := range rows {
		var events []eventstore.UsageEvent
		if err := json.Unmarshal(row.Events, &events); err != nil {
			return reader, fmt.Errorf("decode usage delivery %s: %w", row.ID, err)
		}
		for _, event := range events {
			if event.CustomerID.UUID() != customerID {
				continue
			}
			for _, l := range event.Limits {
				reader.Pending = append(reader.Pending, eventstore.LimitRow{CustomerID: event.CustomerID, Key: l.Key, WindowStartsAt: l.WindowStartsAt.UTC(), Units: l.Units})
			}
		}
	}
	return reader, nil
}

// Consume decides a strict admission exactly, under the customer's lock:
// p.Usage takes its units of each meter reading its event type from the
// customer's lines, all or none. A retry with idempotencyKey for the
// customer answers the consumption it took (created false); with other units
// it is idempotency_key_reused. A refusal takes nothing; a request taking no
// units is admitted with nothing recorded.
func (s *Service) Consume(ctx context.Context, idempotencyKey string, p billing.AdmitParams) (out *billing.Consumption, created bool, err error) {
	switch {
	case p.CustomerID.IsZero():
		return nil, false, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	case p.EstimatedAmount != 0:
		return nil, false, apperr.Invalidf("a strict admission states usage, not estimated_amount").WithParam("estimated_amount")
	case p.Usage == nil || strings.TrimSpace(p.Usage.EventType) == "":
		return nil, false, apperr.Invalidf("usage.event_type is required").WithParam("usage.event_type")
	}
	key, err := requestKey(idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	usage := limits.Usage{EventType: strings.TrimSpace(p.Usage.EventType), Dimensions: p.Usage.Dimensions, Metadata: p.Usage.Metadata}
	customer := p.CustomerID.UUID()
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		created = false
		q := gen.New(tx)
		meters, err := limits.Meters(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		defs, err := limits.Definitions(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		counted := map[string]bool{}
		for _, def := range defs {
			if !def.Restriction() {
				counted[def.Meter] = true
			}
		}
		// Units are taken of the meters a limit counts.
		units, read := map[string]int64{}, []string{}
		for key, m := range meters {
			if m.EventType != usage.EventType {
				continue
			}
			read = append(read, key)
			if !counted[key] {
				continue
			}
			n, err := limits.MeterUnits(m, usage)
			if err != nil {
				return err
			}
			if n > 0 {
				units[key] = n
			}
		}
		if len(read) == 0 {
			return apperr.Invalidf("the catalog declares no meter reading event type %q", usage.EventType).WithParam("usage.event_type")
		}
		for _, meter := range read {
			priced, err := q.MeterHasMeteredPrice(ctx, gen.MeterHasMeteredPriceParams{MerchantID: mid.UUID(), MeterKey: meter})
			if err != nil {
				return err
			}
			if priced {
				return apperr.New(http.StatusConflict, billing.CodeMeterPriced, fmt.Sprintf("a metered price prices meter %q: admit its usage through a Gate without Strict", meter)).WithParam("usage.event_type")
			}
		}
		if err := lockCustomer(ctx, q, mid.UUID(), customer); err != nil {
			return err
		}
		now := s.now()
		reader, err := s.exactReader(ctx, tx, q, mid.UUID(), customer, now)
		if err != nil {
			return err
		}
		prior, err := q.ListConsumptionsByKey(ctx, gen.ListConsumptionsByKeyParams{MerchantID: mid.UUID(), CustomerID: customer, IdempotencyKey: key})
		if err != nil {
			return err
		}
		if len(prior) > 0 {
			took := map[string]int64{}
			for _, row := range prior {
				if units[row.MeterKey] != row.Units {
					return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key already took other units")
				}
				took[row.MeterKey] = row.Units
			}
			out, err = consumption(ctx, reader, defs, p.CustomerID, prior[0].ID, took, prior[0].CreatedAt, prior[0].ReversedAt)
			return err
		}
		out = &billing.Consumption{CustomerID: p.CustomerID, Units: units, Limits: []billing.CustomerLimit{}}
		if len(units) == 0 {
			return nil
		}
		id := uuid.Must(uuid.NewV7())
		consumed, err := reader.Consume(ctx, defs, units, id, key)
		if err != nil {
			return err
		}
		out.Limits, out.Refusal = consumed.Lines, consumed.Refusal
		if consumed.Refusal == nil {
			out.ID, out.ConsumedAt, created = billing.ConsumptionID(id), &now, true
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, created, nil
}

// ReverseConsumption reverses a consumption: its units count no more.
// Reversing it again answers it as reversed. The reversal commits on its
// own; the customer's lines are then read best effort, empty when they
// cannot be (an event store out of reach must not undo a reversal).
func (s *Service) ReverseConsumption(ctx context.Context, id billing.ConsumptionID) (*billing.Consumption, error) {
	if id.IsZero() {
		return nil, apperr.Invalidf("id is required").WithParam("id")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var rows []gen.GetConsumptionRow
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		found, err := q.GetConsumption(ctx, gen.GetConsumptionParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return apperr.New(http.StatusNotFound, billing.CodeConsumptionNotFound, "no consumption has this id").WithParam("id")
		}
		if err := lockCustomer(ctx, q, mid.UUID(), found[0].CustomerID); err != nil {
			return err
		}
		now := s.now()
		if _, err := q.ReverseConsumption(ctx, gen.ReverseConsumptionParams{MerchantID: mid.UUID(), ID: id.UUID(), ReversedAt: now}); err != nil {
			return err
		}
		// Read under the lock: a reversal that won a race keeps its instant.
		rows, err = q.GetConsumption(ctx, gen.GetConsumptionParams{MerchantID: mid.UUID(), ID: id.UUID()})
		return err
	})
	if err != nil {
		return nil, err
	}
	r := rows[0]
	units := map[string]int64{}
	for _, row := range rows {
		units[row.MeterKey] = row.Units
	}
	out := &billing.Consumption{ID: id, CustomerID: billing.CustomerID(r.CustomerID), Units: units, Limits: []billing.CustomerLimit{}, ConsumedAt: ptrTime(r.CreatedAt.UTC()), ReversedAt: utc(r.ReversedAt)}
	database := s.rt.DB
	_ = database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		reader, err := s.limitReader(ctx, database, q, mid.UUID(), r.CustomerID, s.now())
		if err != nil {
			return err
		}
		defs, err := limits.Definitions(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		lines, err := meterLines(ctx, reader, defs, units)
		if err == nil {
			out.Limits = lines
		}
		return err
	})
	return out, nil
}

// consumption answers a recorded consumption with the customer's lines on
// its meters now.
func consumption(ctx context.Context, reader limits.Customer, defs []limits.Definition, customer billing.CustomerID, id uuid.UUID, units map[string]int64, consumedAt time.Time, reversedAt *time.Time) (*billing.Consumption, error) {
	lines, err := meterLines(ctx, reader, defs, units)
	if err != nil {
		return nil, err
	}
	return &billing.Consumption{ID: billing.ConsumptionID(id), CustomerID: customer, Units: units, Limits: lines, ConsumedAt: ptrTime(consumedAt.UTC()), ReversedAt: utc(reversedAt)}, nil
}

// meterLines are the customer's lines on the meters units names.
func meterLines(ctx context.Context, reader limits.Customer, defs []limits.Definition, units map[string]int64) ([]billing.CustomerLimit, error) {
	var counting []limits.Definition
	for _, def := range defs {
		if _, ok := units[def.Meter]; ok {
			counting = append(counting, def)
		}
	}
	return reader.Lines(ctx, counting)
}

func ptrTime(t time.Time) *time.Time { return &t }
