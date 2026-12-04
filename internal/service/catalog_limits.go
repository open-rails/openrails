package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// declaredLimit is a limit declaration whole: its unit defaults to its
// meter's, its overrun to require_estimate.
func declaredLimit(key string, decl catalogwire.ApplyLimit) (limits.Definition, error) {
	if !decl.Meter.Set || !decl.Capacity.Set || !decl.Reset.Set {
		return limits.Definition{}, apperr.Invalidf("limit %q requires meter, capacity and reset", key)
	}
	next := limits.Definition{Key: key, Meter: decl.Meter.Value, Unit: decl.Unit.Value, Capacity: int64(decl.Capacity.Value),
		Reset: decl.Reset.Value, Overrun: catalogwire.OverrunRequireEstimate, Rollover: decl.Rollover.Value, MaxBalance: int64(decl.MaxBalance.Value)}
	if next.Unit == "" && next.Meter != catalogwire.RatedSpendMeter {
		next.Unit = strings.ReplaceAll(next.Meter, "-", "_")
	}
	if decl.Overrun.Set {
		next.Overrun = decl.Overrun.Value
	}
	return next, validateLimit(next)
}

// validateLimit checks a whole declaration.
func validateLimit(d limits.Definition) error {
	if err := syntax.ValidateLimitKey(d.Key); err != nil {
		return apperr.Invalidf("%s", err).WithParam("key")
	}
	if d.Capacity < 0 {
		return apperr.Invalidf("limit %q capacity cannot be negative", d.Key).WithParam("capacity")
	}
	if err := syntax.ValidateLimitUnit(d.Unit); err != nil {
		return apperr.Invalidf("limit %q: %s", d.Key, err).WithParam("unit")
	}
	if err := d.Reset.Validate(); err != nil {
		return apperr.Invalidf("limit %q: %s", d.Key, err).WithParam("reset")
	}
	if err := d.Overrun.Validate(); err != nil {
		return apperr.Invalidf("limit %q: %s", d.Key, err).WithParam("overrun")
	}
	if err := syntax.ValidateLimitMeasurement(d.Meter, d.Unit); err != nil {
		return apperr.Invalidf("limit %q: %s", d.Key, err).WithParam("meter")
	}
	switch {
	case d.Restriction() && limits.FirstUse(d.Reset):
		return apperr.Invalidf("limit %q: rated spend resets by the clock or subscription, not at first use", d.Key).WithParam("reset")
	case d.Rollover != (d.MaxBalance != 0):
		return apperr.Invalidf("limit %q: rollover and max_balance are declared together", d.Key).WithParam("max_balance")
	case d.Rollover && !d.Allowance():
		return apperr.Invalidf("limit %q: only a metered entitlement (a named meter with neither a rolling nor a rate reset) rolls over", d.Key).WithParam("rollover")
	case !d.Restriction() && d.Capacity > billing.MaxUsageValue:
		return apperr.Invalidf("limit %q: capacity must be at most %s", d.Key, catalogwire.FormatQuantity(billing.MaxUsageValue)).WithParam("capacity")
	case d.Rollover && (d.MaxBalance < d.Capacity || d.MaxBalance > billing.MaxUsageValue):
		return apperr.Invalidf("limit %q: max_balance must be from capacity to %s", d.Key, catalogwire.FormatQuantity(billing.MaxUsageValue)).WithParam("max_balance")
	}
	return nil
}

// writeLimit stores next over current; declared are the other limits a
// document declares with it, which count as they will be.
func writeLimit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, current *limits.Definition, next limits.Definition, declared map[string]limits.Definition) error {
	if current != nil && bytes.Equal(catalogJSON(catalogLimitValues(*current)), catalogJSON(catalogLimitValues(next))) {
		return nil
	}
	if next.Allowance() {
		stored, err := limits.Definitions(ctx, q, merchantID)
		if err != nil {
			return err
		}
		others := make(map[string]limits.Definition, len(stored)+len(declared))
		for _, d := range stored {
			others[d.Key] = d
		}
		maps.Copy(others, declared)
		for _, key := range slices.Sorted(maps.Keys(others)) {
			other := others[key]
			if other.Key != next.Key && other.Allowance() && other.Meter == next.Meter && other.Reset != next.Reset {
				return apperr.New(http.StatusConflict, billing.CodeAllowanceResetMismatch,
					fmt.Sprintf("limit %q resets unlike %q on meter %q: metered entitlements on one meter share a reset", next.Key, other.Key, next.Meter)).WithParam("reset")
			}
		}
	}
	// A metered entitlement with balances keeps its measurement and window;
	// a session may change its length.
	resized := current != nil && current.Reset.Kind == catalogwire.ResetSession && next.Reset.Kind == catalogwire.ResetSession
	if current != nil && current.Allowance() && (current.Meter != next.Meter || current.Unit != next.Unit || current.Reset != next.Reset && !resized) {
		used, err := q.LimitHasBalances(ctx, gen.LimitHasBalancesParams{MerchantID: merchantID, LimitKey: current.Key})
		if err != nil {
			return err
		}
		if used {
			return apperr.Conflictf("limit %q already counts usage and keeps its measurement and window", next.Key).WithParam("key")
		}
	}
	var meterKey *string
	if next.Meter != catalogwire.RatedSpendMeter {
		meters, err := q.ListCatalogMeters(ctx, merchantID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(meters, func(m gen.ListCatalogMetersRow) bool { return m.Key == next.Meter })
		if i < 0 {
			return apperr.Invalidf("limit %q names undeclared meter %q", next.Key, next.Meter).WithParam("meter")
		}
		if !catalogrules.BillingSupported(catalogwire.Aggregation(meters[i].Aggregation)) {
			return apperr.Invalidf("limit %q requires a sum or count meter", next.Key).WithParam("meter")
		}
		meterKey = &next.Meter
	}
	params := gen.UpsertCatalogLimitParams{MerchantID: merchantID, LimitKey: next.Key, MeterKey: meterKey,
		Capacity: next.Capacity, Unit: next.Unit, ResetKind: string(next.Reset.Kind), Overrun: string(next.Overrun), Rollover: next.Rollover}
	if next.Rollover {
		params.MaxBalance = &next.MaxBalance
	}
	if next.Reset.WindowSeconds != 0 {
		seconds := int32(next.Reset.WindowSeconds) // #nosec G115 -- bounded by catalog.MaxLimitWindowSeconds
		params.WindowSeconds = &seconds
	}
	if next.Reset.Anchor != "" {
		anchor := string(next.Reset.Anchor)
		params.ResetAnchor = &anchor
	}
	_, err := catalogrev.Write(ctx, q, merchantID, func(q *gen.Queries) (int64, error) { return q.UpsertCatalogLimit(ctx, params) })
	return err
}

func (s *Service) applyCatalogLimits(ctx context.Context, doc catalogwire.Application, receipt *billing.CatalogApplicationReceipt) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	declared := map[string]limits.Definition{}
	for key, decl := range doc.Limits {
		if d, err := declaredLimit(key, decl); err == nil {
			declared[key] = d
		}
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Limits)) {
		if _, err := s.applyCatalogObject(ctx, receipt, limitObject(key), func(ctx context.Context, s *Service) error {
			q := s.catalogDatabase().Gen(ctx)
			current, err := limits.Get(ctx, q, mid.UUID(), key)
			var prior *limits.Definition
			switch {
			case err == nil:
				prior = &current
			case !errors.Is(err, limits.ErrNotFound):
				return err
			}
			next, err := declaredLimit(key, doc.Limits[key])
			if err != nil {
				return err
			}
			return writeLimit(ctx, q, mid.UUID(), prior, next, declared)
		}); err != nil {
			return err
		}
	}
	return nil
}

// applyCatalogGrants stores the document's granted keys: every customer's
// and each trust tier's.
func (s *Service) applyCatalogGrants(ctx context.Context, doc catalogwire.Application, receipt *billing.CatalogApplicationReceipt) error {
	grants := maps.Clone(doc.TierEntitlements)
	if doc.DefaultEntitlements.Set {
		grants = putDeclaration(grants, "", doc.DefaultEntitlements.Value)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	for _, tier := range slices.Sorted(maps.Keys(grants)) {
		if _, err := s.applyCatalogObject(ctx, receipt, grantObject(tier), func(ctx context.Context, s *Service) error {
			keys, err := syntax.NormalizeProductEntitlements(grants[tier])
			if err != nil {
				return apperr.Invalidf("%s", err)
			}
			q := s.catalogDatabase().Gen(ctx)
			_, err = catalogrev.Write(ctx, q, mid.UUID(), func(q *gen.Queries) (int64, error) {
				return q.UpsertCatalogGrant(ctx, gen.UpsertCatalogGrantParams{MerchantID: mid.UUID(), Tier: tier, Entitlements: append([]string{}, keys...)})
			})
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func limitDeclaration(key string, params billing.SetLimitParams) (limits.Definition, error) {
	decl := catalogwire.ApplyLimit{Meter: catalogwire.Value(params.Meter), Unit: catalogwire.Value(params.Unit),
		Capacity: catalogwire.Value(catalogwire.Capacity(params.Capacity)), Reset: catalogwire.Value(params.Reset), Rollover: catalogwire.Value(params.Rollover)}
	if params.MaxBalance != nil {
		decl.MaxBalance = catalogwire.Value(catalogwire.Capacity(*params.MaxBalance))
	}
	if params.Overrun != "" {
		decl.Overrun = catalogwire.Value(params.Overrun)
	}
	return declaredLimit(key, decl)
}

// SetLimit declares the limit under key whole, as a dashboard edit.
func (s *Service) SetLimit(ctx context.Context, key string, params billing.SetLimitParams) (*billing.Limit, error) {
	next, err := limitDeclaration(key, params)
	if err != nil {
		return nil, err
	}
	_, err = catalogCommand(ctx, s, "limit/"+key, next, "", limitEditPlan(next, params.ExpectedRevision), func(ctx context.Context, s *Service) (struct{}, error) {
		return catalogMutation(ctx, s, func(ctx context.Context, scoped *Service) (struct{}, error) {
			if err := scoped.expectCatalogRevision(limitObject(key), params.ExpectedRevision); err != nil {
				return struct{}{}, err
			}
			mid, err := merchant.Require(ctx)
			if err != nil {
				return struct{}{}, err
			}
			q := scoped.catalogDatabase().Gen(ctx)
			current, err := limits.Get(ctx, q, mid.UUID(), key)
			switch {
			case errors.Is(err, limits.ErrNotFound):
				return struct{}{}, writeLimit(ctx, q, mid.UUID(), nil, next, nil)
			case err != nil:
				return struct{}{}, err
			}
			return struct{}{}, writeLimit(ctx, q, mid.UUID(), &current, next, nil)
		})
	})
	if err != nil {
		return nil, err
	}
	return s.GetLimit(ctx, key)
}

// limitEditPlan admits a change to an existing limit; a new one is additive.
func limitEditPlan(next limits.Definition, expected *int64) catalogClassification {
	return func(_ context.Context, _ *Service, state catalogState) ([]catalogObject, error) {
		obj := limitObject(next.Key)
		old := state[obj]
		var revision int64
		if old != nil {
			revision = old.revision
		}
		if err := checkRevision(obj.String(), expected, revision); err != nil {
			return nil, err
		}
		if catalogFieldsChanged(obj, old, catalogLimitValues(next)) {
			return []catalogObject{obj}, nil
		}
		return nil, nil
	}
}

// limitPosition is a limit list's keyset position.
type limitPosition struct {
	Key string `json:"k"`
}

// ListLimits is one page of the merchant's limits, by key.
func (s *Service) ListLimits(ctx context.Context, page billing.PageRequest) (billing.ListPage[billing.Limit], error) {
	var out billing.ListPage[billing.Limit]
	limit, err := pagination.Limit(page)
	if err != nil {
		return out, err
	}
	var position limitPosition
	present, err := pagination.Decode(page.Cursor, &position)
	if err != nil {
		return out, err
	}
	var after *string
	if present {
		if position.Key == "" {
			return out, pagination.ErrInvalidCursor
		}
		after = &position.Key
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
	database := s.catalogDatabase()
	err = database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		rows, err := q.PageCatalogLimits(ctx, gen.PageCatalogLimitsParams{MerchantID: mid.UUID(), AfterKey: after, FetchLimit: pagination.Fetch(limit)})
		if err != nil {
			return err
		}
		items := make([]billing.Limit, 0, len(rows))
		for _, row := range rows {
			d, err := limits.Row(row).Decode()
			if err != nil {
				return err
			}
			items = append(items, limitView(d))
		}
		out = pagination.Cut(items, limit, func(l billing.Limit) any { return limitPosition{Key: l.Key} })
		return nil
	})
	return out, err
}

// GetLimit reads one metered limit.
func (s *Service) GetLimit(ctx context.Context, key string) (*billing.Limit, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var out *billing.Limit
	database := s.catalogDatabase()
	err = database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		def, err := limits.Get(ctx, q, mid.UUID(), key)
		if err != nil {
			return err
		}
		view := limitView(def)
		out = &view
		return nil
	})
	return out, err
}

func limitView(d limits.Definition) billing.Limit {
	out := billing.Limit{Key: d.Key, Meter: d.Meter, Unit: d.Unit, Capacity: d.Capacity, Reset: d.Reset, Overrun: d.Overrun, Rollover: d.Rollover,
		Revision: d.Revision, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt}
	if d.Rollover {
		out.MaxBalance = &d.MaxBalance
	}
	return out
}
