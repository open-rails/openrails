package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/ratecard"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// CustomerPriceOverrideService manages bi-temporal per-customer negotiated
// metered rate overrides. Overrides are customer-scoped commercial terms and
// are deliberately NOT gated by catalog_source = 'file', so file-catalog
// merchants can negotiate enterprise overrides without cloning products.
type CustomerPriceOverrideService struct {
	db    *db.DB
	clock clockwork.Clock
}

// NewCustomerPriceOverrideService creates a CustomerPriceOverrideService.
func NewCustomerPriceOverrideService(database *db.DB, clock clockwork.Clock) *CustomerPriceOverrideService {
	return &CustomerPriceOverrideService{
		db:    database,
		clock: timeutil.FirstClock(clock),
	}
}

func (s *CustomerPriceOverrideService) now() time.Time {
	return s.clock.Now().UTC()
}

// Create inserts a new immutable bi-temporal rate override for customerID.
func (s *CustomerPriceOverrideService) Create(
	ctx context.Context,
	customerID billing.CustomerID,
	params billing.CreateCustomerPriceOverrideParams,
) (*billing.CustomerPriceOverride, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if customerID.IsZero() {
		return nil, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	reg, err := s.registryFor(ctx, string(params.Currency))
	if err != nil {
		return nil, err
	}
	prep, err := prepareCustomerPriceOverride(reg, params)
	if err != nil {
		return nil, err
	}
	now := s.now()
	var row gen.BillingCustomerPriceOverride
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: customerID.UUID()}); err != nil {
			if db.IsNotFound(err) {
				return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "customer not found").WithParam("customer_id")
			}
			return err
		}
		var insertErr error
		row, insertErr = insertCustomerPriceOverride(ctx, q, mid.UUID(), customerID.UUID(), uuidutil.NewV7(), prep, now)
		return insertErr
	})
	if err != nil {
		return nil, err
	}
	return customerPriceOverrideView(reg, row)
}

// Get reads one customer price override.
func (s *CustomerPriceOverrideService) Get(
	ctx context.Context,
	customerID billing.CustomerID,
	id billing.CustomerPriceOverrideID,
) (*billing.CustomerPriceOverride, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if customerID.IsZero() {
		return nil, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	if id.IsZero() {
		return nil, apperr.Invalidf("id is required").WithParam("id")
	}
	row, err := s.db.Gen(ctx).GetCustomerPriceOverride(ctx, gen.GetCustomerPriceOverrideParams{
		MerchantID: mid.UUID(),
		CustomerID: customerID.UUID(),
		ID:         id.UUID(),
	})
	if err != nil {
		if db.IsNotFound(err) {
			return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "customer price override not found").WithParam("id")
		}
		return nil, err
	}
	code := ""
	if row.Currency != nil {
		code = *row.Currency
	}
	reg, err := s.registryFor(ctx, code)
	if err != nil {
		return nil, err
	}
	return customerPriceOverrideView(reg, row)
}

// List returns one keyset page of a customer's price overrides, newest first.
func (s *CustomerPriceOverrideService) List(
	ctx context.Context,
	customerID billing.CustomerID,
	params billing.CustomerPriceOverrideListParams,
) (billing.ListPage[billing.CustomerPriceOverride], error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.CustomerPriceOverride]{}, err
	}
	if customerID.IsZero() {
		return billing.ListPage[billing.CustomerPriceOverride]{}, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return billing.ListPage[billing.CustomerPriceOverride]{}, err
	}
	afterAt, afterID, err := pagination.After(params.PageRequest.Cursor)
	if err != nil {
		return billing.ListPage[billing.CustomerPriceOverride]{}, err
	}
	var meterKey *string
	if trimmed := strings.TrimSpace(params.MeterKey); trimmed != "" {
		if err := syntax.ValidateApplicationKey(trimmed, "meter"); err != nil {
			return billing.ListPage[billing.CustomerPriceOverride]{}, apperr.Invalidf("%v", err).WithParam("meter_key")
		}
		meterKey = &trimmed
	}
	var effectiveAt, asOf *time.Time
	if params.EffectiveAt != nil {
		t := params.EffectiveAt.UTC()
		effectiveAt = &t
	}
	if params.AsOf != nil {
		t := params.AsOf.UTC()
		asOf = &t
	}
	rows, err := s.db.Gen(ctx).ListCustomerPriceOverrides(ctx, gen.ListCustomerPriceOverridesParams{
		MerchantID:        mid.UUID(),
		CustomerID:        customerID.UUID(),
		MeterKey:          meterKey,
		IncludeSuperseded: params.IncludeSuperseded,
		EffectiveAt:       effectiveAt,
		AsOf:              asOf,
		AfterAt:           afterAt,
		AfterID:           afterID,
		FetchLimit:        pagination.Fetch(limit),
	})
	if err != nil {
		return billing.ListPage[billing.CustomerPriceOverride]{}, err
	}
	var reg currency.Registry
	loadedUnits := false
	items := make([]billing.CustomerPriceOverride, 0, len(rows))
	for _, row := range rows {
		if !loadedUnits && row.Currency != nil && currency.IsUnitCode(*row.Currency) {
			if reg, err = s.merchantUnits(ctx); err != nil {
				return billing.ListPage[billing.CustomerPriceOverride]{}, err
			}
			loadedUnits = true
		}
		view, err := customerPriceOverrideView(reg, row)
		if err != nil {
			return billing.ListPage[billing.CustomerPriceOverride]{}, err
		}
		items = append(items, *view)
	}
	return pagination.Cut(items, limit, func(o billing.CustomerPriceOverride) any {
		return pagination.TimeID{At: o.CreatedAt, ID: o.ID.UUID()}
	}), nil
}

// Supersede atomically retires an active override (setting superseded_at) and
// optionally creates a replacement override linked via superseded_by. Returns
// the superseded override row.
func (s *CustomerPriceOverrideService) Supersede(
	ctx context.Context,
	customerID billing.CustomerID,
	id billing.CustomerPriceOverrideID,
	params billing.SupersedeCustomerPriceOverrideParams,
) (*billing.CustomerPriceOverride, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if customerID.IsZero() {
		return nil, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	if id.IsZero() {
		return nil, apperr.Invalidf("id is required").WithParam("id")
	}
	reason, err := normalizeOverrideReason(params.Reason, "reason")
	if err != nil {
		return nil, err
	}
	var reg currency.Registry
	var prep *preparedCustomerPriceOverride
	if params.Replacement != nil {
		repl := *params.Replacement
		if repl.Reason == nil && reason != nil {
			repl.Reason = reason
		}
		if reg, err = s.registryFor(ctx, string(repl.Currency)); err != nil {
			return nil, err
		}
		p, err := prepareCustomerPriceOverride(reg, repl)
		if err != nil {
			return nil, err
		}
		prep = &p
	}
	now := s.now()
	var superseded gen.BillingCustomerPriceOverride
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		existing, err := q.GetCustomerPriceOverrideForUpdate(ctx, gen.GetCustomerPriceOverrideForUpdateParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
			ID:         id.UUID(),
		})
		if err != nil {
			if db.IsNotFound(err) {
				return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "customer price override not found").WithParam("id")
			}
			return err
		}
		if existing.SupersededAt != nil {
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "customer price override is already superseded").WithParam("id")
		}
		var replacementID *uuid.UUID
		if prep != nil {
			rid := uuidutil.NewV7()
			replacementID = &rid
		}
		// Mark old row superseded FIRST (superseded_by FK is DEFERRABLE
		// INITIALLY DEFERRED) so inserting an overlapping replacement succeeds
		// past the active-window overlap guard.
		superseded, err = q.SupersedeCustomerPriceOverride(ctx, gen.SupersedeCustomerPriceOverrideParams{
			MerchantID:   mid.UUID(),
			CustomerID:   customerID.UUID(),
			ID:           id.UUID(),
			SupersededAt: now,
			SupersededBy: replacementID,
		})
		if err != nil {
			return err
		}
		if prep != nil {
			if _, err := insertCustomerPriceOverride(ctx, q, mid.UUID(), customerID.UUID(), *replacementID, *prep, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	code := ""
	if superseded.Currency != nil {
		code = *superseded.Currency
	}
	if currency.IsUnitCode(code) {
		if reg, err = s.merchantUnits(ctx); err != nil {
			return nil, err
		}
	}
	return customerPriceOverrideView(reg, superseded)
}

type preparedCustomerPriceOverride struct {
	meterKey       string
	currency       *string
	filter         map[string][]string
	filterJSON     []byte
	pricing        ratecard.RatePrice
	pricingJSON    []byte
	effectiveFrom  time.Time
	effectiveUntil *time.Time
	reason         *string
}

func prepareCustomerPriceOverride(reg currency.Registry, params billing.CreateCustomerPriceOverrideParams) (preparedCustomerPriceOverride, error) {
	meterKey := strings.TrimSpace(params.MeterKey)
	if err := syntax.ValidateApplicationKey(meterKey, "meter"); err != nil {
		return preparedCustomerPriceOverride{}, apperr.Invalidf("%v", err).WithParam("meter_key")
	}
	cur := moneyutil.NormalizeCurrency(string(params.Currency))
	var curPtr *string
	var decimals int
	if cur != "" {
		if err := moneyutil.ValidateBalanceCurrency(cur); err != nil {
			return preparedCustomerPriceOverride{}, apperr.Invalidf("%v", err).WithParam("currency")
		}
		u, ok := reg.Lookup(cur)
		if !ok {
			return preparedCustomerPriceOverride{}, apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, fmt.Sprintf("unsupported currency %q", cur)).WithParam("currency")
		}
		decimals = u.Decimals
		curPtr = &cur
	} else if params.Pricing.Model != catalogwire.ModelDynamic {
		return preparedCustomerPriceOverride{}, apperr.Invalidf("currency is required unless pricing model is dynamic").WithParam("currency")
	}

	nativePricing, err := ratecard.PriceFromWire(params.Pricing, decimals)
	if err != nil {
		return preparedCustomerPriceOverride{}, apperr.Invalidf("pricing: %v", err).WithParam("pricing")
	}
	if err := catalogrules.ValidateUsagePrice("customer price override", &nativePricing); err != nil {
		return preparedCustomerPriceOverride{}, apperr.Invalidf("%v", err).WithParam("pricing")
	}

	var filter map[string][]string
	if len(params.DimensionFilter) > 0 {
		filter = make(map[string][]string, len(params.DimensionFilter))
		for k, vals := range params.DimensionFilter {
			filter[k] = slices.Clone(vals)
		}
		if err := catalogrules.ValidateFilter("customer price override", &filter); err != nil {
			return preparedCustomerPriceOverride{}, apperr.Invalidf("%v", err).WithParam("dimension_filter")
		}
		for _, vals := range filter {
			slices.Sort(vals)
		}
	}
	filterForJSON := filter
	if filterForJSON == nil {
		filterForJSON = map[string][]string{}
	}
	filterJSON, err := json.Marshal(filterForJSON)
	if err != nil {
		return preparedCustomerPriceOverride{}, err
	}
	pricingJSON, err := json.Marshal(nativePricing)
	if err != nil {
		return preparedCustomerPriceOverride{}, err
	}

	if params.EffectiveFrom.IsZero() {
		return preparedCustomerPriceOverride{}, apperr.Invalidf("effective_from is required").WithParam("effective_from")
	}
	effFrom := params.EffectiveFrom.UTC()
	var effUntil *time.Time
	if params.EffectiveUntil != nil {
		t := params.EffectiveUntil.UTC()
		if !t.After(effFrom) {
			return preparedCustomerPriceOverride{}, apperr.Invalidf("effective_until must be strictly after effective_from").WithParam("effective_until")
		}
		effUntil = &t
	}

	reason, err := normalizeOverrideReason(params.Reason, "reason")
	if err != nil {
		return preparedCustomerPriceOverride{}, err
	}

	return preparedCustomerPriceOverride{
		meterKey:       meterKey,
		currency:       curPtr,
		filter:         filter,
		filterJSON:     filterJSON,
		pricing:        nativePricing,
		pricingJSON:    pricingJSON,
		effectiveFrom:  effFrom,
		effectiveUntil: effUntil,
		reason:         reason,
	}, nil
}

func normalizeOverrideReason(in *string, param string) (*string, error) {
	if in == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*in)
	if trimmed == "" {
		return nil, apperr.Invalidf("%s cannot be blank", param).WithParam(param)
	}
	if len(trimmed) > 1024 {
		return nil, apperr.Invalidf("%s must be at most 1024 bytes", param).WithParam(param)
	}
	return &trimmed, nil
}

func insertCustomerPriceOverride(
	ctx context.Context,
	q *gen.Queries,
	merchantID, customerID, overrideID uuid.UUID,
	prep preparedCustomerPriceOverride,
	now time.Time,
) (gen.BillingCustomerPriceOverride, error) {
	meterRow, err := q.GetUsageMeterForUpdate(ctx, gen.GetUsageMeterForUpdateParams{
		MerchantID: merchantID,
		MeterKey:   prep.meterKey,
	})
	if err != nil {
		if db.IsNotFound(err) {
			return gen.BillingCustomerPriceOverride{}, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "meter not found").WithParam("meter_key")
		}
		return gen.BillingCustomerPriceOverride{}, err
	}
	agg := catalogwire.Aggregation(meterRow.Aggregation)
	if agg == "" {
		agg = catalogwire.AggregationSum
	}
	if err := catalogrules.ValidateMeterPrice("customer price override", agg, prep.pricing); err != nil {
		return gen.BillingCustomerPriceOverride{}, apperr.Invalidf("%v", err).WithParam("pricing")
	}
	var meterDims map[string]string
	if err := json.Unmarshal(meterRow.Dimensions, &meterDims); err != nil {
		return gen.BillingCustomerPriceOverride{}, fmt.Errorf("decode meter %q dimensions: %w", prep.meterKey, err)
	}
	if err := catalogrules.ValidateDimensions("customer price override", meterDims, prep.filter, &prep.pricing); err != nil {
		return gen.BillingCustomerPriceOverride{}, apperr.Invalidf("%v", err)
	}

	row, err := q.CreateCustomerPriceOverride(ctx, gen.CreateCustomerPriceOverrideParams{
		ID:              overrideID,
		MerchantID:      merchantID,
		CustomerID:      customerID,
		MeterKey:        prep.meterKey,
		Currency:        prep.currency,
		DimensionFilter: prep.filterJSON,
		Pricing:         prep.pricingJSON,
		EffectiveFrom:   prep.effectiveFrom,
		EffectiveUntil:  prep.effectiveUntil,
		Reason:          prep.reason,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	if err != nil {
		if db.IsExclusionViolation(err) || db.IsUniqueViolation(err) {
			return gen.BillingCustomerPriceOverride{}, apperr.New(
				http.StatusConflict,
				billing.CodeResourceConflict,
				"an active customer price override already overlaps this effective window for the same meter, currency, and dimension filter",
			)
		}
		return gen.BillingCustomerPriceOverride{}, err
	}
	return row, nil
}

func customerPriceOverrideView(reg currency.Registry, row gen.BillingCustomerPriceOverride) (*billing.CustomerPriceOverride, error) {
	var code catalogwire.Currency
	var decimals int
	if row.Currency != nil && *row.Currency != "" {
		code = catalogwire.Currency(*row.Currency)
		u, ok := reg.Lookup(string(code))
		if !ok {
			return nil, fmt.Errorf("customer price override %s: unknown currency %q", row.ID, code)
		}
		decimals = u.Decimals
	}
	var nativePricing ratecard.RatePrice
	if err := json.Unmarshal(row.Pricing, &nativePricing); err != nil {
		return nil, fmt.Errorf("customer price override %s pricing: %w", row.ID, err)
	}
	var filter map[string][]string
	if len(row.DimensionFilter) > 0 {
		if err := json.Unmarshal(row.DimensionFilter, &filter); err != nil {
			return nil, fmt.Errorf("customer price override %s dimension_filter: %w", row.ID, err)
		}
	}
	if filter == nil {
		filter = map[string][]string{}
	} else {
		filter = maps.Clone(filter)
	}
	var supersededBy *billing.CustomerPriceOverrideID
	if row.SupersededBy != nil {
		id := billing.CustomerPriceOverrideID(*row.SupersededBy)
		supersededBy = &id
	}
	return &billing.CustomerPriceOverride{
		ID:              billing.CustomerPriceOverrideID(row.ID),
		CustomerID:      billing.CustomerID(row.CustomerID),
		MeterKey:        row.MeterKey,
		Currency:        code,
		DimensionFilter: filter,
		Pricing:         ratecard.PriceToWire(nativePricing, decimals),
		EffectiveFrom:   row.EffectiveFrom.UTC(),
		EffectiveUntil:  row.EffectiveUntil,
		SupersededAt:    row.SupersededAt,
		SupersededBy:    supersededBy,
		Reason:          row.Reason,
		CreatedAt:       row.CreatedAt.UTC(),
		UpdatedAt:       row.UpdatedAt.UTC(),
	}, nil
}

func (s *CustomerPriceOverrideService) registryFor(ctx context.Context, code string) (currency.Registry, error) {
	if !currency.IsUnitCode(code) {
		return currency.Registry{}, nil
	}
	return s.merchantUnits(ctx)
}

func (s *CustomerPriceOverrideService) merchantUnits(ctx context.Context) (currency.Registry, error) {
	if s.db == nil || s.db.MerchantConfig() == nil {
		return currency.Registry{}, nil
	}
	return merchantconfig.NewStore(s.db).Registry(ctx)
}
