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
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// declaredAllowance is an allowance declaration whole: its unit defaults to its
// meter's, its overrun to require_estimate.
func declaredAllowance(key string, decl catalogwire.ApplyAllowance) (allowances.Definition, error) {
	if !decl.Meter.Set || !decl.IssueAfterReset.Set || !decl.UsagePeriod.Set {
		return allowances.Definition{}, apperr.Invalidf("allowance %q requires meter, issue_after_reset and usage_period", key)
	}
	next := allowances.Definition{Key: key, Meter: decl.Meter.Value, Unit: decl.Unit.Value, Amount: int64(decl.IssueAfterReset.Value.Amount),
		UsagePeriod: decl.UsagePeriod.Value, Overrun: catalogwire.OverrunRequireEstimate, Rollover: decl.Rollover.Value, MaxBalance: int64(decl.MaxBalance.Value)}
	if next.Unit == "" && next.Meter != catalogwire.RatedSpendMeter {
		next.Unit = strings.ReplaceAll(next.Meter, "-", "_")
	}
	if decl.Overrun.Set {
		next.Overrun = decl.Overrun.Value
	}
	return next, validateAllowance(next)
}

// validateAllowance checks a whole declaration.
func validateAllowance(d allowances.Definition) error {
	if err := syntax.ValidateAllowanceKey(d.Key); err != nil {
		return apperr.Invalidf("%s", err).WithParam("key")
	}
	if d.Amount < 0 {
		return apperr.Invalidf("allowance %q issue_after_reset.amount cannot be negative", d.Key).WithParam("issue_after_reset.amount")
	}
	if err := syntax.ValidateAllowanceUnit(d.Unit); err != nil {
		return apperr.Invalidf("allowance %q: %s", d.Key, err).WithParam("unit")
	}
	if err := d.UsagePeriod.Validate(); err != nil {
		return apperr.Invalidf("allowance %q: %s", d.Key, err).WithParam("usage_period")
	}
	if err := d.Overrun.Validate(); err != nil {
		return apperr.Invalidf("allowance %q: %s", d.Key, err).WithParam("overrun")
	}
	if err := syntax.ValidateAllowanceMeasurement(d.Meter, d.Unit); err != nil {
		return apperr.Invalidf("allowance %q: %s", d.Key, err).WithParam("meter")
	}
	switch {
	case d.Restriction() && allowances.FirstUse(d.UsagePeriod):
		return apperr.Invalidf("allowance %q: rated spend resets by the clock or subscription, not at first use", d.Key).WithParam("usage_period")
	case d.Rollover != (d.MaxBalance != 0):
		return apperr.Invalidf("allowance %q: rollover and max_balance are declared together", d.Key).WithParam("max_balance")
	case d.Rollover && !d.Balanced():
		return apperr.Invalidf("allowance %q: only a metered entitlement (a named meter with neither a rolling nor a rate usage period) rolls over", d.Key).WithParam("rollover")
	case d.Rollover && (d.MaxBalance < d.Amount || d.MaxBalance > allowances.MaxUnits):
		return apperr.Invalidf("allowance %q: max_balance must be from issue_after_reset.amount to %d", d.Key, allowances.MaxUnits).WithParam("max_balance")
	}
	return nil
}

// writeAllowance stores next over current; declared are the other allowances a
// document declares with it, which count as they will be.
func writeAllowance(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, current *allowances.Definition, next allowances.Definition, declared map[string]allowances.Definition) error {
	if current != nil && bytes.Equal(catalogJSON(catalogAllowanceValues(*current)), catalogJSON(catalogAllowanceValues(next))) {
		return nil
	}
	if next.Balanced() {
		stored, err := allowances.Definitions(ctx, q, merchantID)
		if err != nil {
			return err
		}
		for _, other := range stored {
			if d, ok := declared[other.Key]; ok {
				other = d
			}
			if other.Key != next.Key && other.Balanced() && other.Meter == next.Meter && other.UsagePeriod != next.UsagePeriod {
				return apperr.New(http.StatusConflict, billing.CodeAllowanceUsagePeriodMismatch,
					fmt.Sprintf("allowance %q has another usage period than %q on meter %q: metered entitlements on one meter share a usage period", next.Key, other.Key, next.Meter)).WithParam("usage_period")
			}
		}
	}
	// A metered entitlement with balances keeps its measurement and window;
	// a session may change its length.
	resized := current != nil && current.UsagePeriod.Kind == catalogwire.PeriodSession && next.UsagePeriod.Kind == catalogwire.PeriodSession
	if current != nil && current.Balanced() && (current.Meter != next.Meter || current.Unit != next.Unit || current.UsagePeriod != next.UsagePeriod && !resized) {
		used, err := q.AllowanceHasBalances(ctx, gen.AllowanceHasBalancesParams{MerchantID: merchantID, AllowanceKey: current.Key})
		if err != nil {
			return err
		}
		if used {
			return apperr.Conflictf("allowance %q already counts usage and keeps its measurement and window", next.Key).WithParam("key")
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
			return apperr.Invalidf("allowance %q names undeclared meter %q", next.Key, next.Meter).WithParam("meter")
		}
		if !catalogrules.BillingSupported(catalogwire.Aggregation(meters[i].Aggregation)) {
			return apperr.Invalidf("allowance %q requires a sum or count meter", next.Key).WithParam("meter")
		}
		meterKey = &next.Meter
	}
	params := gen.UpsertCatalogAllowanceParams{MerchantID: merchantID, AllowanceKey: next.Key, MeterKey: meterKey,
		IssueAfterResetAmount: next.Amount, Unit: next.Unit, UsagePeriodKind: string(next.UsagePeriod.Kind), Overrun: string(next.Overrun), Rollover: next.Rollover}
	if next.Rollover {
		params.MaxBalance = &next.MaxBalance
	}
	if next.UsagePeriod.WindowSeconds != 0 {
		seconds := int32(next.UsagePeriod.WindowSeconds) // #nosec G115 -- bounded by catalog.MaxUsagePeriodSeconds
		params.UsagePeriodWindowSeconds = &seconds
	}
	if next.UsagePeriod.Anchor != "" {
		anchor := string(next.UsagePeriod.Anchor)
		params.UsagePeriodAnchor = &anchor
	}
	_, err := catalogrev.Write(ctx, q, merchantID, func(q *gen.Queries) (int64, error) { return q.UpsertCatalogAllowance(ctx, params) })
	return err
}

func (s *Service) applyCatalogAllowances(ctx context.Context, doc catalogwire.Application, receipt *billing.CatalogApplicationReceipt) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	declared := map[string]allowances.Definition{}
	for key, decl := range doc.Entitlements {
		if d, err := declaredAllowance(key, decl); err == nil {
			declared[key] = d
		}
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Entitlements)) {
		if _, err := s.applyCatalogObject(ctx, receipt, allowanceObject(key), func(ctx context.Context, s *Service) error {
			q := s.catalogDatabase().Gen(ctx)
			current, err := allowances.Get(ctx, q, mid.UUID(), key)
			var prior *allowances.Definition
			switch {
			case err == nil:
				prior = &current
			case !errors.Is(err, allowances.ErrNotFound):
				return err
			}
			next, err := declaredAllowance(key, doc.Entitlements[key])
			if err != nil {
				return err
			}
			return writeAllowance(ctx, q, mid.UUID(), prior, next, declared)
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

func allowanceDeclaration(key string, params billing.SetAllowanceParams) (allowances.Definition, error) {
	decl := catalogwire.ApplyAllowance{Meter: catalogwire.Value(params.Meter), Unit: catalogwire.Value(params.Unit),
		IssueAfterReset: catalogwire.Value(params.IssueAfterReset), UsagePeriod: catalogwire.Value(params.UsagePeriod), Rollover: catalogwire.Value(params.Rollover)}
	if params.MaxBalance != nil {
		decl.MaxBalance = catalogwire.Value(catalogwire.AllowanceAmount(*params.MaxBalance))
	}
	if params.Overrun != "" {
		decl.Overrun = catalogwire.Value(params.Overrun)
	}
	return declaredAllowance(key, decl)
}

// SetAllowance declares the allowance under key whole, as a dashboard edit.
func (s *Service) SetAllowance(ctx context.Context, key string, params billing.SetAllowanceParams) (*billing.Allowance, error) {
	next, err := allowanceDeclaration(key, params)
	if err != nil {
		return nil, err
	}
	_, err = catalogCommand(ctx, s, "allowance/"+key, next, "", allowanceEditPlan(next, params.ExpectedRevision), func(ctx context.Context, s *Service) (struct{}, error) {
		return catalogMutation(ctx, s, func(ctx context.Context, scoped *Service) (struct{}, error) {
			if err := scoped.expectCatalogRevision(allowanceObject(key), params.ExpectedRevision); err != nil {
				return struct{}{}, err
			}
			mid, err := merchant.Require(ctx)
			if err != nil {
				return struct{}{}, err
			}
			q := scoped.catalogDatabase().Gen(ctx)
			current, err := allowances.Get(ctx, q, mid.UUID(), key)
			switch {
			case errors.Is(err, allowances.ErrNotFound):
				return struct{}{}, writeAllowance(ctx, q, mid.UUID(), nil, next, nil)
			case err != nil:
				return struct{}{}, err
			}
			return struct{}{}, writeAllowance(ctx, q, mid.UUID(), &current, next, nil)
		})
	})
	if err != nil {
		return nil, err
	}
	return s.GetAllowance(ctx, key)
}

// allowanceEditPlan admits a change to an existing allowance; a new one is additive.
func allowanceEditPlan(next allowances.Definition, expected *int64) catalogClassification {
	return func(_ context.Context, _ *Service, state catalogState) ([]catalogObject, error) {
		obj := allowanceObject(next.Key)
		old := state[obj]
		var revision int64
		if old != nil {
			revision = old.revision
		}
		if err := checkRevision(obj.String(), expected, revision); err != nil {
			return nil, err
		}
		if catalogFieldsChanged(obj, old, catalogAllowanceValues(next)) {
			return []catalogObject{obj}, nil
		}
		return nil, nil
	}
}

// allowancePosition is an allowance list's keyset position.
type allowancePosition struct {
	Key string `json:"k"`
}

// ListAllowances is one page of the merchant's allowances, by key.
func (s *Service) ListAllowances(ctx context.Context, page billing.PageRequest) (billing.ListPage[billing.Allowance], error) {
	var out billing.ListPage[billing.Allowance]
	limit, err := pagination.Limit(page)
	if err != nil {
		return out, err
	}
	var position allowancePosition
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
		rows, err := q.PageCatalogAllowances(ctx, gen.PageCatalogAllowancesParams{MerchantID: mid.UUID(), AfterKey: after, FetchLimit: pagination.Fetch(limit)})
		if err != nil {
			return err
		}
		items := make([]billing.Allowance, 0, len(rows))
		for _, row := range rows {
			d, err := allowances.Row(row).Decode()
			if err != nil {
				return err
			}
			items = append(items, allowanceView(d))
		}
		out = pagination.Cut(items, limit, func(l billing.Allowance) any { return allowancePosition{Key: l.Key} })
		return nil
	})
	return out, err
}

// GetAllowance reads one allowance.
func (s *Service) GetAllowance(ctx context.Context, key string) (*billing.Allowance, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var out *billing.Allowance
	database := s.catalogDatabase()
	err = database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		def, err := allowances.Get(ctx, q, mid.UUID(), key)
		if err != nil {
			return err
		}
		view := allowanceView(def)
		out = &view
		return nil
	})
	return out, err
}

func allowanceView(d allowances.Definition) billing.Allowance {
	out := billing.Allowance{Key: d.Key, Meter: d.Meter, Unit: d.Unit, IssueAfterReset: catalogwire.IssueAfterReset{Amount: catalogwire.AllowanceAmount(d.Amount)}, UsagePeriod: d.UsagePeriod, Overrun: d.Overrun, Rollover: d.Rollover,
		Revision: d.Revision, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt}
	if d.Rollover {
		out.MaxBalance = &d.MaxBalance
	}
	return out
}
