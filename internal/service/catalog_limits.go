package service

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/usagedelivery"
)

// declaredLimit applies a document's fields to one catalog limit.
func declaredLimit(key string, current *limits.Definition, decl catalogwire.ApplyLimit) (limits.Definition, error) {
	next := limits.Definition{Key: key, Overrun: catalogwire.OverrunRequireEstimate}
	if current != nil {
		next = *current
	} else if !decl.Meter.Set || !decl.Capacity.Set || !decl.Reset.Set {
		return next, apperr.Invalidf("new limit %q requires meter, capacity and reset", key)
	}
	switch {
	case decl.Product.Set && decl.Tier.Set:
		return next, apperr.Invalidf("limit %q requires exactly one of product or tier", key)
	case decl.Product.Set:
		next.Product, next.Tier = decl.Product.Value, ""
	case decl.Tier.Set:
		next.Product, next.ProductID, next.Tier = "", uuid.Nil, strings.TrimSpace(decl.Tier.Value)
	}
	if decl.Meter.Set {
		next.Meter = decl.Meter.Value
	}
	if decl.Unit.Set {
		next.Unit = decl.Unit.Value
	}
	if next.Unit == "" && next.Meter != "" && next.Meter != catalogwire.RatedSpendMeter {
		next.Unit = strings.ReplaceAll(next.Meter, "-", "_")
	}
	if decl.Capacity.Set {
		next.Capacity = int64(decl.Capacity.Value)
	}
	if decl.Reset.Set {
		next.Reset = decl.Reset.Value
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
	if (d.Product == "") == (d.Tier == "") {
		return apperr.Invalidf("limit %q requires exactly one of product or tier", d.Key)
	}
	if len(d.Tier) > 64 {
		return apperr.Invalidf("limit %q tier exceeds 64 bytes", d.Key).WithParam("tier")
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
	if d.Tier != "" && (d.Reset.Kind == catalogwire.ResetFixed || d.Reset.Kind == catalogwire.ResetSession) {
		return apperr.Invalidf("limit %q uses a tier, which needs a window independent of first use or a subscription", d.Key).WithParam("reset")
	}
	if err := d.Overrun.Validate(); err != nil {
		return apperr.Invalidf("limit %q: %s", d.Key, err).WithParam("overrun")
	}
	if err := syntax.ValidateLimitMeasurement(d.Meter, d.Unit); err != nil {
		return apperr.Invalidf("limit %q: %s", d.Key, err).WithParam("meter")
	}
	return nil
}

func writeLimit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, current *limits.Definition, next limits.Definition) error {
	if current != nil && bytes.Equal(catalogJSON(catalogLimitValues(*current)), catalogJSON(catalogLimitValues(next))) {
		return nil
	}
	var productID *uuid.UUID
	var tier *string
	if next.Product != "" {
		product, err := q.GetProductByKey(ctx, gen.GetProductByKeyParams{MerchantID: merchantID, Key: next.Product})
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.Invalidf("limit %q names undeclared product %q", next.Key, next.Product).WithParam("product")
		}
		if err != nil {
			return err
		}
		productID = &product.ID
	} else {
		tier = &next.Tier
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
	if current != nil && (current.Unit != next.Unit || current.Meter != next.Meter || current.Product != next.Product || current.Tier != next.Tier || current.Reset != next.Reset) {
		used, err := q.CatalogLimitHasWindows(ctx, gen.CatalogLimitHasWindowsParams{MerchantID: merchantID, LimitKey: next.Key})
		if err != nil {
			return err
		}
		if store := db.EventStoreOf(q); !used && store != nil {
			pending, err := q.HasPendingUsageDeliveries(ctx, merchantID)
			if err != nil {
				return err
			}
			if pending {
				return usagedelivery.ErrPending
			}
			if used, err = store.LimitUsed(ctx, next.Key); err != nil {
				return err
			}
		}
		if used {
			return apperr.Conflictf("limit %q already counts usage and keeps its audience, measurement and window", next.Key).WithParam("key")
		}
	}
	params := gen.UpsertCatalogLimitParams{MerchantID: merchantID, LimitKey: next.Key, ProductID: productID, Tier: tier, MeterKey: meterKey,
		Capacity: next.Capacity, Unit: next.Unit, ResetKind: string(next.Reset.Kind), Overrun: string(next.Overrun)}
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

func (s *Service) applyCatalogLimits(ctx context.Context, doc catalogwire.Application) error {
	if len(doc.Limits) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := s.catalogDatabase().Gen(ctx)
	for _, key := range slices.Sorted(maps.Keys(doc.Limits)) {
		current, err := limits.Get(ctx, q, mid.UUID(), key)
		var prior *limits.Definition
		switch {
		case err == nil:
			prior = &current
		case !errors.Is(err, limits.ErrNotFound):
			return err
		}
		next, err := declaredLimit(key, prior, doc.Limits[key])
		if err != nil {
			return err
		}
		if err := writeLimit(ctx, q, mid.UUID(), prior, next); err != nil {
			return err
		}
	}
	return nil
}

func limitDeclaration(key string, params billing.SetLimitParams) (limits.Definition, error) {
	decl := catalogwire.ApplyLimit{Meter: catalogwire.Value(params.Meter), Unit: catalogwire.Value(params.Unit),
		Capacity: catalogwire.Value(catalogwire.Capacity(params.Capacity)), Reset: catalogwire.Value(params.Reset)}
	if params.Product != "" {
		decl.Product = catalogwire.Value(params.Product)
	}
	if params.Tier != "" {
		decl.Tier = catalogwire.Value(params.Tier)
	}
	if params.Overrun != "" {
		decl.Overrun = catalogwire.Value(params.Overrun)
	}
	return declaredLimit(key, nil, decl)
}

// SetLimit declares the limit under key whole, as an edit: a document skips
// a field this sets differently.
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
				return struct{}{}, writeLimit(ctx, q, mid.UUID(), nil, next)
			case err != nil:
				return struct{}{}, err
			}
			return struct{}{}, writeLimit(ctx, q, mid.UUID(), &current, next)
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
	var productID *billing.ProductID
	if d.ProductID != uuid.Nil {
		id := billing.ProductID(d.ProductID)
		productID = &id
	}
	return billing.Limit{Key: d.Key, ProductID: productID, ProductKey: d.Product, Tier: d.Tier, Meter: d.Meter,
		Unit: d.Unit, Capacity: d.Capacity, Reset: d.Reset, Overrun: d.Overrun, Revision: d.Revision,
		CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt}
}
