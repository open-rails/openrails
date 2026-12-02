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
	identity "github.com/open-rails/openrails/internal/billingidentity"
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
		Tiers: tiers, CurrencyTiers: currencies, Now: now,
		Period: func(ctx context.Context, unit string, at time.Time) (time.Time, time.Time, error) {
			return money.PricingPeriod(ctx, q, merchantID, customerID, unit, at)
		}}, nil
}

// ListCustomerLimits is where the customer stands on every declared limit
// and on balance in each currency it holds one in, by key, in one page.
func (s *Service) ListCustomerLimits(ctx context.Context, customer identity.CustomerID) (billing.ListPage[billing.CustomerLimit], error) {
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
	database := s.rt.DB
	err = database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		reader, err := s.limitReader(ctx, database, q, mid.UUID(), customer.UUID(), s.now())
		if err != nil {
			return err
		}
		items, err := reader.List(ctx)
		if err != nil {
			return err
		}
		balances, err := s.moneyService().BalanceLimits(ctx, q, customer.UUID())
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
func (s *Service) ResetCustomerLimit(ctx context.Context, customer identity.CustomerID, params billing.ResetCustomerLimitParams) (out *billing.CustomerLimit, reset bool, err error) {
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
		now := s.now().UTC().Truncate(time.Microsecond)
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

// Consume takes params.Quantity units of a named meter from the customer's
// lines exactly, under its lock. A retry with idempotencyKey for the customer
// answers the consumption it took (created false); with another meter or
// quantity it is idempotency_key_reused. A refusal takes nothing.
func (s *Service) Consume(ctx context.Context, idempotencyKey string, params billing.ConsumeParams) (out *billing.Consumption, created bool, err error) {
	meter := strings.TrimSpace(params.Meter)
	quantity := params.Quantity
	if quantity == 0 {
		quantity = 1
	}
	switch {
	case params.CustomerID.IsZero():
		return nil, false, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	case meter == "":
		return nil, false, apperr.Invalidf("meter is required").WithParam("meter")
	case quantity < 0 || quantity > limits.MaxUnits:
		return nil, false, apperr.Invalidf("quantity must be from 1 to %d", limits.MaxUnits).WithParam("quantity")
	case idempotencyKey == "" || len(idempotencyKey) > 255:
		return nil, false, apperr.New(http.StatusBadRequest, billing.CodeIdempotencyKeyRequired, "an Idempotency-Key of 1 to 255 bytes is required")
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
	customer := params.CustomerID.UUID()
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		created = false
		q := gen.New(tx)
		if err := lockCustomer(ctx, q, mid.UUID(), customer); err != nil {
			return err
		}
		now := s.now().UTC().Truncate(time.Microsecond)
		reader, err := s.exactReader(ctx, tx, q, mid.UUID(), customer, now)
		if err != nil {
			return err
		}
		defs, err := limits.Definitions(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		prior, err := q.ListConsumptionsByKey(ctx, gen.ListConsumptionsByKeyParams{MerchantID: mid.UUID(), CustomerID: customer, IdempotencyKey: idempotencyKey})
		if err != nil {
			return err
		}
		if len(prior) > 0 {
			if prior[0].MeterKey != meter || prior[0].Units != quantity {
				return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key already consumed another meter or quantity")
			}
			out, err = consumption(ctx, reader, defs, params.CustomerID, meter, prior[0].ID, prior[0].Units, prior[0].CreatedAt, prior[0].ReleasedAt)
			return err
		}
		meters, err := limits.Meters(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		if _, ok := meters[meter]; !ok {
			return apperr.Invalidf("the catalog declares no meter %q", meter).WithParam("meter")
		}
		priced, err := q.MeterHasMeteredPrice(ctx, gen.MeterHasMeteredPriceParams{MerchantID: mid.UUID(), MeterKey: meter})
		if err != nil {
			return err
		}
		if priced {
			return apperr.New(http.StatusConflict, billing.CodeMeterPriced, fmt.Sprintf("a metered price prices meter %q: report its usage through a Gate", meter)).WithParam("meter")
		}
		id := uuid.Must(uuid.NewV7())
		consumed, err := reader.Consume(ctx, defs, meter, quantity, id, idempotencyKey)
		if err != nil {
			return err
		}
		out = &billing.Consumption{CustomerID: params.CustomerID, Meter: meter, Quantity: quantity, Limits: consumed.Lines, Refusal: consumed.Refusal}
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

// ReleaseConsumption gives a consumption's units back: they count no
// more. Releasing it again answers it as released. The release commits on
// its own; the customer's lines are then read best effort, empty when they
// cannot be (an event store out of reach must not undo a release).
func (s *Service) ReleaseConsumption(ctx context.Context, id billing.ConsumptionID) (*billing.Consumption, error) {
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
		now := s.now().UTC().Truncate(time.Microsecond)
		if _, err := q.ReleaseConsumption(ctx, gen.ReleaseConsumptionParams{MerchantID: mid.UUID(), ID: id.UUID(), ReleasedAt: now}); err != nil {
			return err
		}
		// Read under the lock: a release that won a race keeps its instant.
		rows, err = q.GetConsumption(ctx, gen.GetConsumptionParams{MerchantID: mid.UUID(), ID: id.UUID()})
		return err
	})
	if err != nil {
		return nil, err
	}
	r := rows[0]
	out := &billing.Consumption{ID: id, CustomerID: billing.CustomerID(r.CustomerID), Meter: r.MeterKey, Quantity: r.Units, ConsumedAt: ptrTime(r.CreatedAt.UTC())}
	if r.ReleasedAt != nil {
		out.ReleasedAt = ptrTime(r.ReleasedAt.UTC())
	}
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
		out.Limits, err = meterLines(ctx, reader, defs, r.MeterKey)
		if err != nil {
			out.Limits = nil
		}
		return err
	})
	return out, nil
}

// consumption answers a recorded consumption with the customer's lines on
// its meter now.
func consumption(ctx context.Context, reader limits.Customer, defs []limits.Definition, customer billing.CustomerID, meter string, id uuid.UUID, quantity int64, consumedAt time.Time, releasedAt *time.Time) (*billing.Consumption, error) {
	lines, err := meterLines(ctx, reader, defs, meter)
	if err != nil {
		return nil, err
	}
	out := &billing.Consumption{ID: billing.ConsumptionID(id), CustomerID: customer, Meter: meter, Quantity: quantity, Limits: lines, ConsumedAt: ptrTime(consumedAt.UTC())}
	if releasedAt != nil {
		out.ReleasedAt = ptrTime(releasedAt.UTC())
	}
	return out, nil
}

// meterLines are the customer's lines on a meter.
func meterLines(ctx context.Context, reader limits.Customer, defs []limits.Definition, meter string) ([]billing.CustomerLimit, error) {
	var counting []limits.Definition
	for _, def := range defs {
		if def.Meter == meter {
			counting = append(counting, def)
		}
	}
	return reader.Lines(ctx, counting)
}

func ptrTime(t time.Time) *time.Time { return &t }
