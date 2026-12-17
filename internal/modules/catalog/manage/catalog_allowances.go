package manage

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// declaredAllowance is an allowance declaration whole, its amounts in
// native units: a meter's in micro-units (catalog.UnitScale), a real
// currency at its registry scale, a declared unit at the scale the merchant
// declares (units).
// Overage defaults to refuse, overrun to require_estimate.
func declaredAllowance(key string, decl catalogwire.ApplyAllowance, units currency.Registry) (allowances.Definition, error) {
	if !decl.Amount.Set || decl.Amount.Null {
		return allowances.Definition{}, apperr.Invalidf("allowance %q requires amount", key).WithParam("amount")
	}
	if err := decl.Validate(); err != nil {
		return allowances.Definition{}, apperr.Invalidf("allowance %q: %s", key, err)
	}
	_, code, err := decl.Amount.Value.Split()
	if err != nil {
		return allowances.Definition{}, apperr.Invalidf("allowance %q: %s", key, err).WithParam("amount")
	}
	spends, err := catalogwire.AllowanceSpends(decl.Meter.Value, code)
	if err != nil {
		return allowances.Definition{}, apperr.Invalidf("allowance %q: %s", key, err).WithParam("amount")
	}
	scale := catalogwire.UnitScale
	switch spends {
	case catalogwire.SpendsRatedSpend:
		u, _ := currency.Lookup(code)
		code, scale = u.Code, u.Decimals
	case catalogwire.SpendsCredit:
		u, ok := units.Lookup(code)
		if !ok {
			return allowances.Definition{}, fmt.Errorf("%w: allowance %q names unit %s, which the merchant does not declare", errCurrencyUnsupported.WithParam("amount"), key, code)
		}
		code, scale = u.Code, u.Decimals
	}
	native := func(field string, a catalogwire.AllowanceAmount) (int64, error) {
		v, err := a.Native(scale)
		if err == nil && v > billing.MaxUsageValue {
			err = fmt.Errorf("amount %q is past %s", string(a), catalogwire.FormatAllowanceAmount(billing.MaxUsageValue, code, scale))
		}
		if err != nil {
			return 0, apperr.Invalidf("allowance %q %s: %s", key, field, err).WithParam(field)
		}
		return v, nil
	}
	next := allowances.Definition{Key: key, Meter: decl.Meter.Value, Overage: catalogwire.OverageRefuse, Overrun: catalogwire.OverrunRequireEstimate,
		PreserveOverageAtReset: decl.PreserveOverageAtReset.Value}
	if spends != catalogwire.SpendsMeter {
		next.Currency = code
	}
	next.Unit = cmp.Or(next.Currency, allowances.MeterUnit(next.Meter))
	if next.Amount, err = native("amount", decl.Amount.Value); err != nil {
		return next, err
	}
	for _, f := range []struct {
		name  string
		field catalogwire.Field[catalogwire.AllowanceAmount]
		into  *int64
	}{{"max_rollover_amount", decl.MaxRolloverAmount, &next.MaxRolloverAmount}, {"min_rollover_amount", decl.MinRolloverAmount, &next.MinRolloverAmount}} {
		if f.field.Set && !f.field.Null {
			if *f.into, err = native(f.name, f.field.Value); err != nil {
				return next, err
			}
		}
	}
	next.Levels = []allowances.Level{}
	for i, lv := range decl.Levels.Value {
		at := fmt.Sprintf("levels[%d]", i)
		level := allowances.Level{Entitlement: lv.Entitlement}
		if level.Amount, err = native(at+".amount", lv.Amount); err != nil {
			return next, err
		}
		for name, a := range map[string]**catalogwire.AllowanceAmount{"max_rollover_amount": &lv.MaxRolloverAmount, "min_rollover_amount": &lv.MinRolloverAmount} {
			if *a == nil {
				continue
			}
			v, err := native(at+"."+name, **a)
			if err != nil {
				return next, err
			}
			if name == "max_rollover_amount" {
				level.MaxRolloverAmount = &v
			} else {
				level.MinRolloverAmount = &v
			}
		}
		next.Levels = append(next.Levels, level)
	}
	if decl.UsagePeriod.Set && !decl.UsagePeriod.Null {
		if next.UsagePeriod, err = decl.UsagePeriod.Value.Normalized(); err != nil {
			return next, apperr.Invalidf("allowance %q: %s", key, err).WithParam("usage_period")
		}
	}
	if decl.Overage.Set {
		next.Overage = decl.Overage.Value
	}
	if decl.Overrun.Set {
		next.Overrun = decl.Overrun.Value
	}
	return next, validateAllowance(next)
}

// validateAllowance checks a whole declaration, dispatching by allowance kind
// (credit grant, rated-spend restriction, or meter allowance).
func validateAllowance(d allowances.Definition) error {
	if err := syntax.ValidateAllowanceKey(d.Key); err != nil {
		return apperr.Invalidf("%s", err).WithParam("key")
	}
	if err := d.Overage.Validate(); err != nil {
		return apperr.Invalidf("allowance %q: %s", d.Key, err).WithParam("overage")
	}
	if err := d.Overrun.Validate(); err != nil {
		return apperr.Invalidf("allowance %q: %s", d.Key, err).WithParam("overrun")
	}
	rollover := allowanceHasRollover(d)
	switch {
	case d.Credit():
		if err := validateCreditAllowance(d, rollover); err != nil {
			return err
		}
	case d.Restriction():
		if err := validateRestrictionAllowance(d, rollover); err != nil {
			return err
		}
	default:
		if err := validateMeterAllowance(d, rollover); err != nil {
			return err
		}
	}
	return validateAllowanceRolloverBounds(d)
}

func allowanceHasRollover(d allowances.Definition) bool {
	return d.MaxRolloverAmount > 0 || d.PreserveOverageAtReset || slices.ContainsFunc(d.Levels, func(l allowances.Level) bool {
		return l.MaxRolloverAmount != nil && *l.MaxRolloverAmount > 0
	})
}

func allowanceHasMinRollover(d allowances.Definition) bool {
	return d.MinRolloverAmount > 0 || slices.ContainsFunc(d.Levels, func(l allowances.Level) bool {
		return l.MinRolloverAmount != nil && *l.MinRolloverAmount > 0
	})
}

func validateCreditAllowance(d allowances.Definition, rollover bool) error {
	period := d.UsagePeriod
	if period.Rolling() || period.Rate() || period.BillingPeriod() {
		return apperr.Invalidf("allowance %q: credit issues once per fixed window (a day, a week, a month): a rolling or rate window, or one that follows the customer's pricing period, is refused", d.Key).WithParam("usage_period")
	}
	if rollover || allowanceHasMinRollover(d) {
		return apperr.Invalidf("allowance %q: credit lapses at its window's end and carries nothing over: declare no rollover amounts and no preserve_overage_at_reset", d.Key).WithParam("max_rollover_amount")
	}
	if d.Charge() {
		return apperr.Invalidf("allowance %q: overage charge includes a meter's usage, which its metered price rates past it: name a meter", d.Key).WithParam("overage")
	}
	return nil
}

func validateRestrictionAllowance(d allowances.Definition, rollover bool) error {
	if rollover && !d.Balanced() {
		return apperr.Invalidf("allowance %q: only a balance rolls over or keeps an overspend: a named meter whose usage period is longer than a day", d.Key).WithParam("max_rollover_amount")
	}
	if d.Charge() {
		return apperr.Invalidf("allowance %q: overage charge includes a meter's usage, which its metered price rates past it: name a meter", d.Key).WithParam("overage")
	}
	return nil
}

func validateMeterAllowance(d allowances.Definition, rollover bool) error {
	period := d.UsagePeriod
	if (period.Rolling() || period.Rate()) && period.Seconds() > catalogwire.MaxRateUsagePeriodSeconds {
		return apperr.Invalidf("allowance %q: usage_period.interval for a %s allowance on a meter must be at most 7 days", d.Key, period.Kind).WithParam("usage_period")
	}
	if rollover && !d.Balanced() {
		return apperr.Invalidf("allowance %q: only a balance rolls over or keeps an overspend: a named meter whose usage period is longer than a day", d.Key).WithParam("max_rollover_amount")
	}
	if !d.Charge() {
		return nil
	}
	switch {
	case period.Rolling() || period.Rate():
		return apperr.Invalidf("allowance %q: an allowance with overage charge resets in fixed windows, never rolling or rate", d.Key).WithParam("usage_period")
	case d.Overrun == catalogwire.OverrunAdmitWhilePositive:
		return apperr.Invalidf("allowance %q: overrun is how a refuse allowance admits; one with overage charge refuses nothing", d.Key).WithParam("overrun")
	case d.PreserveOverageAtReset:
		return apperr.Invalidf("allowance %q: the usage past an allowance with overage charge is paid, never carried into the next period", d.Key).WithParam("preserve_overage_at_reset")
	case allowances.Never(period):
		return apperr.Invalidf("allowance %q: an allowance with overage charge includes usage per usage period: declare one", d.Key).WithParam("usage_period")
	case rollover || allowanceHasMinRollover(d):
		return apperr.Invalidf("allowance %q: what an allowance with overage charge includes lapses with its window: it rolls nothing over", d.Key).WithParam("max_rollover_amount")
	}
	return nil
}

func validateAllowanceRolloverBounds(d allowances.Definition) error {
	if d.MinRolloverAmount > d.MaxRolloverAmount {
		return apperr.Invalidf("allowance %q: min_rollover_amount cannot exceed max_rollover_amount", d.Key).WithParam("min_rollover_amount")
	}
	for i, l := range d.Levels {
		low, high := cmp.Or(l.MinRolloverAmount, &d.MinRolloverAmount), cmp.Or(l.MaxRolloverAmount, &d.MaxRolloverAmount)
		if *low > *high {
			return apperr.Invalidf("allowance %q: levels[%d] min_rollover_amount cannot exceed its max_rollover_amount", d.Key, i).WithParam(fmt.Sprintf("levels[%d].min_rollover_amount", i))
		}
	}
	return nil
}

// writeAllowance stores next over current; declared are the other allowances a
// document declares with it, which count as they will be.
func (s *Service) writeAllowance(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, current *allowances.Definition, next allowances.Definition, declared map[string]allowances.Definition, units currency.Registry) error {
	if current != nil && bytes.Equal(catalogJSON(catalogAllowanceValues(*current, units)), catalogJSON(catalogAllowanceValues(next, units))) {
		return nil
	}
	// A balance that counted usage keeps its measurement, window and
	// overage: billing would judge that usage again under them.
	if current != nil && current.Balanced() && (current.Meter != next.Meter || current.Currency != next.Currency || current.Overage != next.Overage ||
		current.UsagePeriod != next.UsagePeriod) {
		used, err := s.allowanceUsed(ctx, q, merchantID, current.Key)
		if err != nil {
			return err
		}
		if used {
			return apperr.Conflictf("allowance %q already counts usage and keeps its measurement, window and overage: declare a new allowance", next.Key).WithParam("key")
		}
	}
	// A credit allowance keeps the unit and usage period it was declared
	// with: its revisions' amounts are in that unit, and a window's grant
	// holds the most any of them gave (one before a change would count in
	// the new unit), and its grants are keyed by the allowance and the
	// window's start alone (a window in another unit or of another length
	// would find them and issue nothing).
	if current != nil && next.Credit() && (!current.Credit() || current.Currency != next.Currency || current.UsagePeriod != next.UsagePeriod) {
		return apperr.Conflictf("allowance %q: a credit allowance keeps the unit and usage period it was declared with, and an allowance on a meter never becomes one: declare a new allowance", next.Key).WithParam("key")
	}
	granted, err := q.EntitlementKeyGranted(ctx, gen.EntitlementKeyGrantedParams{MerchantID: merchantID, Key: next.Key})
	if err != nil {
		return err
	}
	if granted {
		return apperr.Invalidf("allowance %q: a product or entitlement list grants %q; they grant boolean entitlements only: remove it there, and give the amount by levels", next.Key, next.Key).WithParam("key")
	}
	var meterKey *string
	if !next.Credit() && !next.Restriction() {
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
	levels, err := json.Marshal(next.Levels)
	if err != nil {
		return err
	}
	params := gen.UpsertCatalogAllowanceParams{MerchantID: merchantID, AllowanceKey: next.Key, MeterKey: meterKey, RatedSpend: next.Restriction(), EffectiveFrom: s.now(),
		Amount: next.Amount, Levels: levels, Overage: string(next.Overage), Overrun: string(next.Overrun),
		MaxRolloverAmount: next.MaxRolloverAmount, MinRolloverAmount: next.MinRolloverAmount, PreserveOverageAtReset: next.PreserveOverageAtReset}
	if next.Currency != "" {
		params.Currency = &next.Currency
	}
	if p := next.UsagePeriod; !allowances.Never(p) {
		kind := string(p.Kind)
		params.UsagePeriodInterval, params.UsagePeriodKind = &p.Interval, &kind
	}
	_, err = catalog.Write(ctx, q, merchantID, func(q *gen.Queries) (int64, error) { return q.UpsertCatalogAllowance(ctx, params) })
	return err
}

// allowanceUsed reports an allowance that counted usage: a customer's grant
// or log row, or synced usage in the event store no fold may have burnt yet.
func (s *Service) allowanceUsed(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, key string) (bool, error) {
	use, err := q.AllowanceUse(ctx, gen.AllowanceUseParams{MerchantID: merchantID, AllowanceKey: key})
	if err != nil || use.Used {
		return use.Used, err
	}
	store := s.catalogDatabase().EventStore()
	if store == nil {
		return false, nil
	}
	after := use.FoldedThrough.UTC()
	if !after.After(allowances.Epoch) {
		after = time.Time{}
	}
	return store.AllowanceUnfolded(ctx, key, after)
}

// merchantUnits is the merchant's currency registry: its own units' scales.
func (s *Service) merchantUnits(ctx context.Context) (currency.Registry, error) {
	return merchantconfig.NewStore(s.rt.DB).Registry(ctx)
}

func (s *Service) applyCatalogAllowances(ctx context.Context, doc catalogwire.Application, receipt *billing.CatalogApplicationReceipt) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	units, err := s.merchantUnits(ctx)
	if err != nil {
		return err
	}
	declared := map[string]allowances.Definition{}
	for key, decl := range doc.Allowances {
		if d, err := declaredAllowance(key, decl, units); err == nil {
			declared[key] = d
		}
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Allowances)) {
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
			next, err := declaredAllowance(key, doc.Allowances[key], units)
			if err != nil {
				return err
			}
			return s.writeAllowance(ctx, q, mid.UUID(), prior, next, declared, units)
		}); err != nil {
			return err
		}
	}
	return nil
}

// applyCatalogGrants stores the document's granted keys for every customer.
func (s *Service) applyCatalogGrants(ctx context.Context, doc catalogwire.Application, receipt *billing.CatalogApplicationReceipt) error {
	if !doc.DefaultEntitlements.Set {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	_, err = s.applyCatalogObject(ctx, receipt, grantObject(), func(ctx context.Context, s *Service) error {
		keys, err := syntax.NormalizeProductEntitlements(doc.DefaultEntitlements.Value)
		if err != nil {
			return apperr.Invalidf("%s", err)
		}
		q := s.catalogDatabase().Gen(ctx)
		if err := refuseAllowanceKeys(ctx, q, mid.UUID(), keys); err != nil {
			return err
		}
		_, err = catalog.Write(ctx, q, mid.UUID(), func(q *gen.Queries) (int64, error) {
			return q.UpsertCatalogGrant(ctx, gen.UpsertCatalogGrantParams{MerchantID: mid.UUID(), Entitlements: append([]string{}, keys...), EffectiveFrom: s.now()})
		})
		return err
	})
	return err
}

// refuseAllowanceKeys refuses an entitlement list or product granting an
// allowance's key: they grant boolean entitlements only.
func refuseAllowanceKeys(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	named, err := q.ListAllowanceKeysAmong(ctx, gen.ListAllowanceKeysAmongParams{MerchantID: merchantID, Keys: keys})
	if err != nil || len(named) == 0 {
		return err
	}
	return apperr.Invalidf("%q is an allowance, which no list or product grants: every customer gets its amount, and a level (entitlement:) raises it", named[0]).WithParam("entitlements")
}

// refuseGrantingAllowances refuses a product granting an allowance's key.
func (s *Service) refuseGrantingAllowances(ctx context.Context, keys []string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return refuseAllowanceKeys(ctx, s.catalogDatabase().Gen(ctx), mid.UUID(), keys)
}

func allowanceDeclaration(key string, params billing.SetAllowanceParams, units currency.Registry) (allowances.Definition, error) {
	decl := catalogwire.ApplyAllowance{Amount: catalogwire.Value(params.Amount), Levels: catalogwire.Value(params.Levels),
		PreserveOverageAtReset: catalogwire.Value(params.PreserveOverageAtReset)}
	if params.Meter != "" {
		decl.Meter = catalogwire.Value(params.Meter)
	}
	if params.UsagePeriod != nil {
		decl.UsagePeriod = catalogwire.Value(*params.UsagePeriod)
	}
	if params.Overage != "" {
		decl.Overage = catalogwire.Value(params.Overage)
	}
	if params.Overrun != "" {
		decl.Overrun = catalogwire.Value(params.Overrun)
	}
	if params.MaxRolloverAmount != "" {
		decl.MaxRolloverAmount = catalogwire.Value(params.MaxRolloverAmount)
	}
	if params.MinRolloverAmount != "" {
		decl.MinRolloverAmount = catalogwire.Value(params.MinRolloverAmount)
	}
	return declaredAllowance(key, decl, units)
}

// SetAllowance declares the allowance under key whole, as a dashboard edit.
func (s *Service) SetAllowance(ctx context.Context, key string, params billing.SetAllowanceParams) (*billing.Allowance, error) {
	units, err := s.merchantUnits(ctx)
	if err != nil {
		return nil, err
	}
	next, err := allowanceDeclaration(key, params, units)
	if err != nil {
		return nil, err
	}
	_, err = catalogCommand(ctx, s, "allowance/"+key, next, "", allowanceEditPlan(next, params.ExpectedRevision, units), func(ctx context.Context, s *Service) (struct{}, error) {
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
				return struct{}{}, scoped.writeAllowance(ctx, q, mid.UUID(), nil, next, nil, units)
			case err != nil:
				return struct{}{}, err
			}
			return struct{}{}, scoped.writeAllowance(ctx, q, mid.UUID(), &current, next, nil, units)
		})
	})
	if err != nil {
		return nil, err
	}
	return s.GetAllowance(ctx, key)
}

// allowanceEditPlan admits a change to an existing allowance; a new one is additive.
func allowanceEditPlan(next allowances.Definition, expected *int64, units currency.Registry) catalogClassification {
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
		if catalogFieldsChanged(obj, old, catalogAllowanceValues(next, units)) {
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
	units, err := s.merchantUnits(ctx)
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
			items = append(items, allowanceView(d, units))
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
	units, err := s.merchantUnits(ctx)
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
		view := allowanceView(def, units)
		out = &view
		return nil
	})
	return out, err
}

// allowanceView is an allowance as the API writes it: amounts in major
// units, at the scale of its currency (units: the merchant's own), a
// meter's from micro-units.
func allowanceView(d allowances.Definition, units currency.Registry) billing.Allowance {
	scale := catalogwire.UnitScale
	if u, ok := units.Lookup(d.Currency); ok && d.Currency != "" {
		scale = u.Decimals
	}
	written := func(v int64) catalogwire.AllowanceAmount {
		return catalogwire.FormatAllowanceAmount(v, d.Currency, scale)
	}
	out := billing.Allowance{Key: d.Key, Amount: written(d.Amount), Levels: []catalogwire.AllowanceLevel{}, Overage: d.Overage, Overrun: d.Overrun,
		MaxRolloverAmount: written(d.MaxRolloverAmount), MinRolloverAmount: written(d.MinRolloverAmount), PreserveOverageAtReset: d.PreserveOverageAtReset,
		Revision: d.Revision, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt}
	if !d.Credit() {
		out.Meter = &d.Meter
	}
	if !allowances.Never(d.UsagePeriod) {
		period := d.UsagePeriod
		out.UsagePeriod = &period
	}
	for _, l := range d.Levels {
		level := catalogwire.AllowanceLevel{Entitlement: l.Entitlement, Amount: written(l.Amount)}
		if l.MaxRolloverAmount != nil {
			v := written(*l.MaxRolloverAmount)
			level.MaxRolloverAmount = &v
		}
		if l.MinRolloverAmount != nil {
			v := written(*l.MinRolloverAmount)
			level.MinRolloverAmount = &v
		}
		out.Levels = append(out.Levels, level)
	}
	return out
}
