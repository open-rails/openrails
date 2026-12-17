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
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// allowanceReader reads product allowances and the merchant's limits from
// the same connection as the allowance grants, and the event store's usage
// of them.
func (s *Service) allowanceReader(ctx context.Context, database *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, now time.Time) (allowances.Customer, error) {
	reg, err := s.merchantUnits(ctx)
	if err != nil {
		return allowances.Customer{}, err
	}
	l := s.ledgerService().WithDatabase(database)
	settings, err := s.merchantSettings(ctx)
	if err != nil {
		return allowances.Customer{}, err
	}
	dunningPolicy, err := entitlements.LoadDunningAccessPolicy(ctx, s.rt.DB)
	if err != nil {
		return allowances.Customer{}, err
	}
	reader := allowances.Customer{Q: q, MerchantID: merchantID, CustomerID: customerID, MerchantLimits: settings.LimitDefinitions(),
		DunningPolicy: allowances.AccessPolicy{SuspendDuringDunning: dunningPolicy.SuspendDuringDunning, SuspendWhenHeld: dunningPolicy.SuspendWhenHeld},
		Now:           now, Spend: l.RatedSpend(customerID, s.rt.FXProvider.Convert), Admission: s.rt.Admission,
		Units: reg,
		Period: func(ctx context.Context, unit string, at time.Time) (time.Time, time.Time, error) {
			return l.PricingPeriod(ctx, q, merchantID, customerID, unit, at)
		},
		Charges: func(ctx context.Context) (map[string]allowances.ChargeStanding, error) {
			standings, err := l.ChargeStandings(ctx, q, merchantID, []uuid.UUID{customerID}, now)
			return standings[customerID], err
		}}
	if store := s.rt.DB.EventStore(); store != nil {
		reader.Store = store
	}
	return reader, nil
}

// ListMyAllowances is ListCustomerAllowances for the customer's own read: its
// credit allowances issue what they owe first.
func (s *Service) ListMyAllowances(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerAllowance], error) {
	if !customer.IsZero() {
		if err := s.issueWalletCredit(ctx, customer, ""); err != nil {
			return billing.ListPage[billing.CustomerAllowance]{}, err
		}
	}
	return s.ListCustomerAllowances(ctx, customer)
}

// ListCustomerAllowances is where the customer stands on every declared allowance
// and on balance in each currency it holds one in, by key, in one page. Its
// balance lines count what credit allowances owe and have not issued, as
// views do; a staff or host read issues nothing.
func (s *Service) ListCustomerAllowances(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerAllowance], error) {
	var out billing.ListPage[billing.CustomerAllowance]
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
		reader, err := s.allowanceReader(ctx, database, q, mid.UUID(), customer.UUID(), s.now())
		if err != nil {
			return err
		}
		items, err := reader.List(ctx)
		if err != nil {
			return err
		}
		balances, err := s.ledgerService().WithDatabase(database).BalanceAllowances(ctx, q, customer.UUID())
		if err != nil {
			return err
		}
		out.Items = append(items, balances...)
		slices.SortStableFunc(out.Items, func(a, b billing.CustomerAllowance) int {
			return cmp.Or(cmp.Compare(a.Allowance, b.Allowance), cmp.Compare(a.Unit, b.Unit))
		})
		return nil
	})
	return out, err
}

// RefillCustomerAllowance refills the customer's allowance now; refilled
// reports whether this call did, false when its source_id replayed an earlier
// refill. The line answered is the allowance at the amount its levels give
// the customer.
func (s *Service) RefillCustomerAllowance(ctx context.Context, customer billing.CustomerID, params billing.RefillCustomerAllowanceParams) (out *billing.CustomerAllowance, refilled bool, err error) {
	if customer.IsZero() {
		return nil, false, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	key := strings.TrimSpace(params.Allowance)
	if key == "" {
		return nil, false, apperr.Invalidf("allowance is required").WithParam("allowance")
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
	var line billing.CustomerAllowance
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		refilled = false
		q := gen.New(tx)
		def, err := allowances.Get(ctx, q, mid.UUID(), key)
		if err != nil {
			var refusal *apperr.Error
			if errors.As(err, &refusal) {
				return refusal.WithParam("allowance")
			}
			return err
		}
		if !def.Balanced() {
			return apperr.Invalidf("allowance %q must keep a balance (a named meter whose usage period is longer than a day, or anchored to a subscription or first use) to refill", key).WithParam("allowance")
		}
		if def.Charge() {
			return apperr.Invalidf("allowance %q has overage charge: the usage past it is paid, and a refill would not give it back", key).WithParam("allowance")
		}
		// Order refills, consumptions and synced usage under the same
		// customer lock.
		if err := lockCustomer(ctx, q, mid.UUID(), customer.UUID()); err != nil {
			return err
		}
		reader, err := s.allowanceReader(ctx, s.rt.DB.NewWithPgxTx(tx), q, mid.UUID(), customer.UUID(), s.now())
		if err != nil {
			return err
		}
		defs, err := allowances.Definitions(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		defs = slices.Concat(defs, reader.MerchantLimits)
		// A retry answers the current standing without refilling again.
		prior, err := q.GetAllowanceRefill(ctx, gen.GetAllowanceRefillParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), SourceID: sourceID})
		switch {
		case err == nil && prior.AllowanceKey != def.Key:
			return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused,
				"source_id was already used to refill another allowance").WithParam("source_id")
		case err == nil:
			line, err = allowanceLine(ctx, reader, defs, def)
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
				fmt.Sprintf("allowance %q gives the customer none (its amount is 0 for it)", def.Key)).WithParam("allowance")
		}
		refilled = true
		line, err = allowanceLine(ctx, reader, defs, def)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return &line, refilled, nil
}

// allowanceLine is the customer's line of the metered entitlement def.
func allowanceLine(ctx context.Context, reader allowances.Customer, defs []allowances.Definition, def allowances.Definition) (billing.CustomerAllowance, error) {
	lines, err := meterLines(ctx, reader, defs, map[string]int64{def.Meter: 0})
	if err != nil {
		return billing.CustomerAllowance{}, err
	}
	for _, l := range lines {
		if l.Allowance == def.Key {
			return l, nil
		}
	}
	return billing.CustomerAllowance{}, apperr.New(http.StatusConflict, billing.CodeAllowanceNotGranted, fmt.Sprintf("allowance %q gives the customer none", def.Key))
}

// lockCustomer makes the customer's row and takes its spend lock, which
// orders refills, consumptions and captures of its allowances.
func lockCustomer(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) error {
	if err := db.EnsureCustomerRowQ(ctx, q, merchantID, customerID); err != nil {
		return err
	}
	_, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: customerID, MerchantID: merchantID})
	return err
}

// Consume decides a strict admission exactly, under the customer's lock:
// p.Usage takes its units of each meter reading its event type from the
// customer's metered entitlement grants and rate allowances, all or none.
// Each grant is folded through now and its balance read with the event
// store's usage of it; with the store out of reach it answers 503. A retry with idempotencyKey for the
// customer answers the consumption it took (created false); with other units
// it is idempotency_key_reused. A refusal takes nothing; a request taking no
// units is admitted with nothing recorded.
func (s *Service) Consume(ctx context.Context, idempotencyKey string, p billing.AdmitParams) (out *billing.Reservation, created bool, err error) {
	switch {
	case p.CustomerID.IsZero():
		return nil, false, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	case p.EstimatedAmount != "" && !p.EstimatedAmount.IsZero():
		return nil, false, apperr.Invalidf("a strict admission states usage, not estimated_amount").WithParam("estimated_amount")
	case p.Usage == nil || strings.TrimSpace(p.Usage.EventType) == "":
		return nil, false, apperr.Invalidf("usage.event_type is required").WithParam("usage.event_type")
	}
	key, err := idempotency.RequireRequestKey(idempotencyKey)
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
	settings, err := s.merchantSettings(ctx)
	if err != nil {
		return nil, false, err
	}
	usage := allowances.Usage{EventType: strings.TrimSpace(p.Usage.EventType), Properties: p.Usage.Properties, Estimate: true}
	customer := p.CustomerID.UUID()
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		created = false
		q := gen.New(tx)
		meters, err := allowances.Meters(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		defs, err := allowances.Definitions(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		defs = slices.Concat(defs, settings.LimitDefinitions())
		counted := map[string]bool{}
		for _, def := range defs {
			if !def.Restriction() {
				counted[def.Meter] = true
			}
		}
		// Units are taken of the meters an allowance counts.
		units, read := map[string]int64{}, []string{}
		for key, m := range meters {
			if m.EventType != usage.EventType {
				continue
			}
			read = append(read, key)
			if !counted[key] {
				continue
			}
			n, err := allowances.MeterUnits(m, usage)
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
		reader, err := s.allowanceReader(ctx, s.rt.DB.NewWithPgxTx(tx), q, mid.UUID(), customer, now)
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
		out = &billing.Reservation{CustomerID: p.CustomerID, Units: formatMeterUnits(units), Allowances: []billing.CustomerAllowance{}}
		// A customer whose usage is suspended takes nothing.
		suspended, err := q.ListCustomersUsageSuspension(ctx, gen.ListCustomersUsageSuspensionParams{MerchantID: mid.UUID(), CustomerIds: []uuid.UUID{customer}})
		if err != nil {
			return err
		}
		if len(suspended) > 0 {
			out.Refusal = &billing.Refusal{DenyCode: billing.DenyUsageSuspended}
			return nil
		}
		if len(units) == 0 {
			return nil
		}
		id := uuid.Must(uuid.NewV7())
		consumed, err := reader.Consume(ctx, defs, units, id, key)
		if err != nil {
			return err
		}
		out.Allowances, out.Refusal = consumed.Lines, consumed.Refusal
		if consumed.Refusal == nil {
			out.ID, out.ReservedAt, created = billing.ReservationID(id), &now, true
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, created, nil
}

// ReverseConsumption gives a consumption's units back: to each grant
// whose window it was taken in still lasts. It needs no event store. Reversing it again answers it
// as reversed. The reversal commits on its own; the customer's lines are
// then read best effort, empty when they cannot be.
func (s *Service) ReverseConsumption(ctx context.Context, id billing.ReservationID) (*billing.Reservation, error) {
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
	var (
		rows  []gen.GetConsumptionRow
		defs  []allowances.Definition
		revAt *time.Time
	)
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		found, err := q.GetConsumption(ctx, gen.GetConsumptionParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "no consumption has this id").WithParam("consumption")
		}
		customer := found[0].CustomerID
		if err := lockCustomer(ctx, q, mid.UUID(), customer); err != nil {
			return err
		}
		// Read under the lock: a reversal that won a race keeps its instant.
		if rows, err = q.GetConsumption(ctx, gen.GetConsumptionParams{MerchantID: mid.UUID(), ID: id.UUID()}); err != nil {
			return err
		}
		if existing := reversedAt(rows); existing != nil {
			revAt = existing
			return nil
		}
		now := s.now().UTC()
		reader, err := s.allowanceReader(ctx, s.rt.DB.NewWithPgxTx(tx), q, mid.UUID(), customer, now)
		if err != nil {
			return err
		}
		loaded, err := allowances.Definitions(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		defs = slices.Concat(loaded, reader.MerchantLimits)
		var taken []allowances.Taken
		for _, r := range rows {
			taken = append(taken, allowances.Taken{Key: r.AllowanceKey, Meter: r.MeterKey, Units: -r.Units, At: r.CreatedAt.UTC()})
		}
		if err := reader.Reverse(ctx, defs, id.UUID(), taken); err != nil {
			return err
		}
		revAt = ptrTime(now)
		return nil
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
	out := &billing.Reservation{ID: id, CustomerID: billing.CustomerID(customer), Units: formatMeterUnits(units), Allowances: []billing.CustomerAllowance{}, ReservedAt: &consumedAt, ReversedAt: revAt}
	database := s.rt.DB
	_ = database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		reader, err := s.allowanceReader(ctx, database, q, mid.UUID(), customer, s.now())
		if err != nil {
			return err
		}
		if defs == nil {
			loaded, err := allowances.Definitions(ctx, q, mid.UUID())
			if err != nil {
				return err
			}
			defs = slices.Concat(loaded, reader.MerchantLimits)
		}
		lines, err := meterLines(ctx, reader, defs, units)
		if err == nil {
			out.Allowances = lines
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
func consumption(ctx context.Context, reader allowances.Customer, defs []allowances.Definition, customer billing.CustomerID, id uuid.UUID, units map[string]int64, consumedAt time.Time, reversedAt *time.Time) (*billing.Reservation, error) {
	lines, err := meterLines(ctx, reader, defs, units)
	if err != nil {
		return nil, err
	}
	return &billing.Reservation{ID: billing.ReservationID(id), CustomerID: customer, Units: formatMeterUnits(units), Allowances: lines, ReservedAt: ptrTime(consumedAt.UTC()), ReversedAt: utc(reversedAt)}, nil
}

func formatMeterUnits(units map[string]int64) map[string]catalog.Decimal {
	out := make(map[string]catalog.Decimal, len(units))
	for k, v := range units {
		out[k] = catalog.FormatQuantity(v)
	}
	return out
}

// meterLines are the customer's lines on the meters units names.
func meterLines(ctx context.Context, reader allowances.Customer, defs []allowances.Definition, units map[string]int64) ([]billing.CustomerAllowance, error) {
	var counting []allowances.Definition
	for _, def := range defs {
		if _, ok := units[def.Meter]; ok {
			counting = append(counting, def)
		}
	}
	return reader.Lines(ctx, counting)
}

func ptrTime(t time.Time) *time.Time { return &t }
