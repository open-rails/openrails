package service

import (
	"cmp"
	"context"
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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// limitReader reads the stored tiers and product allowances from the same
// connection as the allowance balances.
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
	return limits.Customer{Q: q, MerchantID: merchantID, CustomerID: customerID,
		Tiers: tiers, CurrencyTiers: currencies, Now: now, Spend: money.RatedSpend(customerID, s.rt.FXProvider), Admission: s.rt.Admission,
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

// ResetCustomerLimit refills the customer's metered entitlement on the
// limit's meter now; reset reports whether this call did, false when its
// source_id replayed an earlier refill. The line answered is the
// entitlement that applies there, the largest the customer holds.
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
		if !def.Allowance() {
			return apperr.Invalidf("limit %q must be a metered entitlement (a named meter with neither a rolling nor a rate reset) to refill", key).WithParam("limit")
		}
		// Order refills, consumptions and synced usage under the same
		// customer lock.
		if err := lockCustomer(ctx, q, mid.UUID(), customer.UUID()); err != nil {
			return err
		}
		reader, err := s.limitReader(ctx, s.rt.DB.NewWithPgxTx(tx), q, mid.UUID(), customer.UUID(), s.now())
		if err != nil {
			return err
		}
		defs, err := limits.Definitions(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		// A retry answers the current standing without refilling again.
		prior, err := q.GetAllowanceRefill(ctx, gen.GetAllowanceRefillParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), SourceID: sourceID})
		switch {
		case err == nil && prior.MeterKey != def.Meter:
			return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused,
				"source_id was already used to refill another meter").WithParam("source_id")
		case err == nil:
			line, err = meterLine(ctx, reader, defs, def.Meter)
			return err
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		_, ok, err := reader.Refill(ctx, defs, def, uuid.Must(uuid.NewV7()), sourceID)
		if err != nil {
			return err
		}
		if !ok {
			return apperr.New(http.StatusConflict, billing.CodeAllowanceNotGranted,
				fmt.Sprintf("the customer holds no metered entitlement on meter %q", def.Meter)).WithParam("limit")
		}
		reset = true
		line, err = meterLine(ctx, reader, defs, def.Meter)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return &line, reset, nil
}

// meterLine is the customer's metered entitlement line on meter.
func meterLine(ctx context.Context, reader limits.Customer, defs []limits.Definition, meter string) (billing.CustomerLimit, error) {
	lines, err := meterLines(ctx, reader, defs, map[string]int64{meter: 0})
	if err != nil {
		return billing.CustomerLimit{}, err
	}
	for _, l := range lines {
		if i := slices.IndexFunc(defs, func(d limits.Definition) bool { return d.Key == l.Limit }); i >= 0 && defs[i].Allowance() {
			return l, nil
		}
	}
	return billing.CustomerLimit{}, apperr.New(http.StatusConflict, billing.CodeAllowanceNotGranted, fmt.Sprintf("the customer holds no metered entitlement on meter %q", meter))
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

// Consume decides a strict admission exactly, under the customer's lock:
// p.Usage takes its units of each meter reading its event type from the
// customer's metered entitlement balances and rate limits, all or none. A retry with idempotencyKey for the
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
		reader, err := s.limitReader(ctx, s.rt.DB.NewWithPgxTx(tx), q, mid.UUID(), customer, now)
		if err != nil {
			return err
		}
		prior, err := q.ListConsumedByKey(ctx, gen.ListConsumedByKeyParams{MerchantID: mid.UUID(), CustomerID: customer, IdempotencyKey: key})
		if err != nil {
			return err
		}
		if len(prior) > 0 {
			took := map[string]int64{}
			for _, row := range prior {
				if units[row.MeterKey] != -row.Units {
					return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key already took other units")
				}
				took[row.MeterKey] = -row.Units
			}
			rows, err := q.GetConsumption(ctx, gen.GetConsumptionParams{MerchantID: mid.UUID(), ID: prior[0].ID})
			if err != nil {
				return err
			}
			out, err = consumption(ctx, reader, defs, p.CustomerID, prior[0].ID, took, prior[0].CreatedAt, reversedAt(rows))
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

// ReverseConsumption gives a consumption's units back: to each balance
// whose window it was taken in still lasts. Reversing it again answers it
// as reversed. The reversal commits on its own; the customer's lines are
// then read best effort, empty when they cannot be.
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
		customer := found[0].CustomerID
		if err := lockCustomer(ctx, q, mid.UUID(), customer); err != nil {
			return err
		}
		// Read under the lock: a reversal that won a race keeps its instant.
		if rows, err = q.GetConsumption(ctx, gen.GetConsumptionParams{MerchantID: mid.UUID(), ID: id.UUID()}); err != nil || reversedAt(rows) != nil {
			return err
		}
		reader, err := s.limitReader(ctx, s.rt.DB.NewWithPgxTx(tx), q, mid.UUID(), customer, s.now())
		if err != nil {
			return err
		}
		defs, err := limits.Definitions(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		var taken []limits.Taken
		for _, r := range rows {
			taken = append(taken, limits.Taken{Meter: r.MeterKey, Units: -r.Units, At: r.CreatedAt.UTC()})
		}
		if err := reader.Reverse(ctx, defs, id.UUID(), taken); err != nil {
			return err
		}
		rows, err = q.GetConsumption(ctx, gen.GetConsumptionParams{MerchantID: mid.UUID(), ID: id.UUID()})
		return err
	})
	if err != nil {
		return nil, err
	}
	units := map[string]int64{}
	var consumedAt time.Time
	for _, row := range rows {
		if row.Type == "consume" {
			units[row.MeterKey], consumedAt = -row.Units, row.CreatedAt.UTC()
		}
	}
	customer := rows[0].CustomerID
	out := &billing.Consumption{ID: id, CustomerID: billing.CustomerID(customer), Units: units, Limits: []billing.CustomerLimit{}, ConsumedAt: &consumedAt, ReversedAt: reversedAt(rows)}
	database := s.rt.DB
	_ = database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		reader, err := s.limitReader(ctx, database, q, mid.UUID(), customer, s.now())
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

// reversedAt is when a consumption's rows were reversed; nil while they
// stand.
func reversedAt(rows []gen.GetConsumptionRow) *time.Time {
	for _, r := range rows {
		if r.Type == "reversal" {
			return ptrTime(r.CreatedAt.UTC())
		}
	}
	return nil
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
