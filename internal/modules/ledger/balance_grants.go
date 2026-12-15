package ledger

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
)

// FundingSource is where a grant's amount came from.
type FundingSource string

const (
	// Purchase was paid by a one-off invoice line.
	Purchase FundingSource = "purchase"
	// Recurring was paid by a cycle of a recurring price.
	Recurring FundingSource = "recurring"
	// Grant and Promotion were given by the merchant.
	Grant     FundingSource = "grant"
	Promotion FundingSource = "promotion"
	// Import came from another system and may declare what was paid.
	Import FundingSource = "import"
)

// Paid reports whether grants of the source were paid for.
func (f FundingSource) Paid() bool { return f == Purchase || f == Recurring }

// Valid reports whether f is a funding source.
func (f FundingSource) Valid() bool {
	switch f {
	case Purchase, Recurring, Grant, Promotion, Import:
		return true
	}
	return false
}

// UsageReversal is the source of a grant of usage given back: in a currency
// it is worth what the grant its credit first came from was (its source_id
// names it), at face when no draw explains it.
const UsageReversal = "usage_reversal"

// The default priorities: a free grant is spent before a paid one.
const (
	FreePriority = 1
	PaidPriority = 2
	// MaxPriority is the last a grant may take.
	MaxPriority = 255
)

// Issue is a new grant.
type Issue struct {
	Customer uuid.UUID
	Currency string
	// Amount is the face value in Currency.
	Amount  int64
	Funding FundingSource
	// Priority orders spending, lowest first; nil is FreePriority for a free
	// grant, PaidPriority for a paid one.
	Priority *int
	// PaidAmount and PaidCurrency are what was paid for the grant; 0 and nil
	// for a free one.
	PaidAmount   int64
	PaidCurrency *string
	// Source and SourceID are the funding's label and once-only key ("" for
	// none); Invoker is who funded it.
	Source, SourceID, Invoker     string
	Product, InvoiceLine, Payment *uuid.UUID
	Description                   *string
	// EffectiveAt zero is now; ExpiresAt nil never lapses.
	EffectiveAt time.Time
	ExpiresAt   *time.Time
	// OriginGrantID links derived grants (such as commit rollovers) back to the
	// original funded grant for refund reclamation and test-PSP exclusion.
	OriginGrantID *uuid.UUID
	// ApplicableProductIDs, ApplicableMeterKeys and ApplicableOrigins optionally
	// restrict what this grant may pay; empty/nil means unrestricted on that axis.
	ApplicableProductIDs []uuid.UUID
	ApplicableMeterKeys  []string
	ApplicableOrigins    []billing.InvoiceOrigin
}

// priority is the grant's spending priority.
func (in Issue) priority() int {
	switch {
	case in.Priority != nil:
		return *in.Priority
	case in.PaidAmount > 0:
		return PaidPriority
	}
	return FreePriority
}

func (in Issue) validate() error {
	_, registered := unit.Lookup(in.Currency)
	switch {
	case in.Customer == uuid.Nil || in.Amount <= 0 || in.Currency == "":
		return fmt.Errorf("balance: a grant needs its customer, currency and positive amount")
	case !registered && !unit.IsUnitCode(in.Currency):
		return fmt.Errorf("balance: %q is neither a registered currency nor a merchant unit", in.Currency)
	case !in.Funding.Valid():
		return fmt.Errorf("balance: unknown funding source %q", in.Funding)
	case in.PaidAmount < 0:
		return fmt.Errorf("balance: the paid amount is never negative")
	case (in.PaidAmount > 0) != (in.PaidCurrency != nil):
		return fmt.Errorf("balance: a paid amount needs its currency, and a free grant has none")
	case in.Priority != nil && (*in.Priority < 0 || *in.Priority > MaxPriority):
		return fmt.Errorf("balance: a priority is 0 to %d", MaxPriority)
	case in.Funding != Import && in.Funding.Paid() != (in.PaidAmount > 0):
		return fmt.Errorf("balance: a %s grant is paid only when it was bought", in.Funding)
	case in.Source == "" || in.Invoker == "":
		return fmt.Errorf("balance: a grant needs its source and invoker")
	}
	return ValidateGrantScope(GrantScope{
		ProductIDs: in.ApplicableProductIDs,
		MeterKeys:  in.ApplicableMeterKeys,
		Origins:    in.ApplicableOrigins,
	})
}

// ValidInvoiceOrigin reports whether origin is a recognized billing.InvoiceOrigin.
func ValidInvoiceOrigin(origin billing.InvoiceOrigin) bool {
	switch origin {
	case billing.InvoiceOriginCheckout, billing.InvoiceOriginMerchant, billing.InvoiceOriginSubscription, billing.InvoiceOriginUsage:
		return true
	}
	return false
}

// ValidateGrantScope checks a credit grant's applicability scope invariants.
func ValidateGrantScope(scope GrantScope) error {
	if len(scope.ProductIDs) > MaxScopeItems {
		return fmt.Errorf("balance: applicable_product_ids accepts at most %d products", MaxScopeItems)
	}
	for _, id := range scope.ProductIDs {
		if id == uuid.Nil {
			return fmt.Errorf("balance: applicable_product_ids must not contain a zero UUID")
		}
	}
	if len(scope.MeterKeys) > MaxScopeItems {
		return fmt.Errorf("balance: applicable_meter_keys accepts at most %d meters", MaxScopeItems)
	}
	for _, k := range scope.MeterKeys {
		if strings.TrimSpace(k) == "" || k != strings.TrimSpace(k) {
			return fmt.Errorf("balance: applicable_meter_keys must not contain blank meter keys")
		}
		if k == "rated-spend" {
			return fmt.Errorf("balance: applicable_meter_keys must not name %q", "rated-spend")
		}
	}
	hasUsage := false
	for _, o := range scope.Origins {
		if !ValidInvoiceOrigin(o) {
			return fmt.Errorf("balance: invalid applicable_origin %q", o)
		}
		if o == billing.InvoiceOriginUsage {
			hasUsage = true
		}
	}
	if len(scope.MeterKeys) > 0 && len(scope.Origins) > 0 && !hasUsage {
		return fmt.Errorf("balance: applicable_meter_keys requires applicable_origins to include %q", billing.InvoiceOriginUsage)
	}
	return nil
}

// CanonicalizeGrantScope deduplicates, sorts, and normalizes empty slices to
// nil on all three applicability scope axes.
func CanonicalizeGrantScope(scope GrantScope) GrantScope {
	return GrantScope{
		ProductIDs: canonicalProductIDs(scope.ProductIDs),
		MeterKeys:  canonicalStrings(scope.MeterKeys),
		Origins:    canonicalOrigins(scope.Origins),
	}
}

func canonicalProductIDs(ids []uuid.UUID) []uuid.UUID {
	if len(ids) == 0 {
		return nil
	}
	out := slices.Clone(ids)
	slices.SortFunc(out, compareUUID)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func canonicalStrings(vals []string) []string {
	if len(vals) == 0 {
		return nil
	}
	out := slices.Clone(vals)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func canonicalOrigins(origins []billing.InvoiceOrigin) []billing.InvoiceOrigin {
	if len(origins) == 0 {
		return nil
	}
	out := slices.Clone(origins)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func originsToStrings(origins []billing.InvoiceOrigin) []string {
	canon := canonicalOrigins(origins)
	if len(canon) == 0 {
		return nil
	}
	out := make([]string, len(canon))
	for i, o := range canon {
		out[i] = string(o)
	}
	return out
}

func originsFromStrings(raw []string) []billing.InvoiceOrigin {
	if len(raw) == 0 {
		return nil
	}
	out := make([]billing.InvoiceOrigin, len(raw))
	for i, s := range raw {
		out[i] = billing.InvoiceOrigin(s)
	}
	return canonicalOrigins(out)
}

func grantScopeFromColumns(productIDs []uuid.UUID, meterKeys, origins []string) GrantScope {
	return GrantScope{
		ProductIDs: canonicalProductIDs(productIDs),
		MeterKeys:  canonicalStrings(meterKeys),
		Origins:    originsFromStrings(origins),
	}
}

// MatchesScope reports whether a grant with grantScope may pay a target draw
// context. Evaluation is strictly fail-closed: every restricted axis on the
// grant must be explicitly present and matched on target.
func MatchesScope(grantScope GrantScope, target DrawScope) bool {
	if len(grantScope.Origins) > 0 {
		if target.Origin == "" || !slices.Contains(grantScope.Origins, target.Origin) {
			return false
		}
	}
	if len(grantScope.ProductIDs) > 0 {
		if target.ProductID == nil || *target.ProductID == uuid.Nil || !slices.Contains(grantScope.ProductIDs, *target.ProductID) {
			return false
		}
	}
	if len(grantScope.MeterKeys) > 0 {
		if target.MeterKey == "" || !slices.Contains(grantScope.MeterKeys, target.MeterKey) {
			return false
		}
	}
	return true
}

// SpendableGrant is a live grant row used by pure drawdown planning
// (PlanScopedDraw).
type SpendableGrant struct {
	ID            uuid.UUID
	Priority      int16
	ExpiresAt     *time.Time
	CreatedAt     time.Time
	Available     int64
	FundingSource string
	Source        string
	Scope         GrantScope
}

// DrawLeg is the merged drawdown amount from one grant across all allocations
// in a single atomic spend (at most one leg per grant_id).
type DrawLeg struct {
	GrantID uuid.UUID
	Amount  int64
}

// ScopedDrawPlan is the result of planning a multi-allocation drawdown against
// a customer's live grants in waterfall order.
type ScopedDrawPlan struct {
	// Credited holds the exact amount credited to each input allocation,
	// aligned by index with the allocations slice.
	Credited []int64
	// Total is the sum of Credited (and equals the sum of Legs' amounts).
	Total int64
	// Legs holds the merged drawdown per grant in waterfall order (at most one
	// leg per grant_id, every leg Amount > 0).
	Legs []DrawLeg
}

// SpendableGrantsFromLive converts ListLiveWalletGrantsRow rows to SpendableGrant.
func SpendableGrantsFromLive(rows []gen.ListLiveWalletGrantsRow) []SpendableGrant {
	out := make([]SpendableGrant, len(rows))
	for i, r := range rows {
		out[i] = SpendableGrant{
			ID:            r.ID,
			Priority:      r.Priority,
			ExpiresAt:     r.ExpiresAt,
			CreatedAt:     r.CreatedAt,
			Available:     r.Available,
			FundingSource: r.FundingSource,
			Source:        r.Source,
			Scope:         grantScopeFromColumns(r.ApplicableProductIds, r.ApplicableMeterKeys, r.ApplicableOrigins),
		}
	}
	return out
}

// SpendableGrantsFromLocked converts LockLiveWalletGrantsRow rows to SpendableGrant.
func SpendableGrantsFromLocked(rows []gen.LockLiveWalletGrantsRow) []SpendableGrant {
	out := make([]SpendableGrant, len(rows))
	for i, r := range rows {
		out[i] = SpendableGrant{
			ID:            r.ID,
			Priority:      r.Priority,
			ExpiresAt:     r.ExpiresAt,
			CreatedAt:     r.CreatedAt,
			Available:     r.Available,
			FundingSource: r.FundingSource,
			Source:        r.Source,
			Scope:         grantScopeFromColumns(r.ApplicableProductIds, r.ApplicableMeterKeys, r.ApplicableOrigins),
		}
	}
	return out
}

func compareGrantsWaterfall(a, b SpendableGrant) int {
	if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
		return c
	}
	aScoped, bScoped := a.Scope.IsScoped(), b.Scope.IsScoped()
	if aScoped != bScoped {
		if aScoped {
			return -1
		}
		return 1
	}
	if c := compareOptionalTimeNullsLast(a.ExpiresAt, b.ExpiresAt); c != 0 {
		return c
	}
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c
	}
	return compareUUID(a.ID, b.ID)
}

func compareOptionalTimeNullsLast(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	default:
		return a.Compare(*b)
	}
}

// PlanScopedDraw computes the deterministic multi-allocation drawdown plan in
// waterfall order (priority ASC, scoped before unrestricted, expires_at ASC
// NULLS LAST, created_at ASC, id ASC). It returns per-allocation credited
// amounts and merged per-grant draw legs (at most one leg per grant_id).
func PlanScopedDraw(grants []SpendableGrant, allocations []ScopedAllocation, excludeRecurring bool) ScopedDrawPlan {
	return PlanScopedDrawCapped(grants, allocations, excludeRecurring, math.MaxInt64)
}

// PlanScopedDrawCapped is PlanScopedDraw bounded to draw at most maxTotal in
// aggregate across all allocations while preserving waterfall order.
func PlanScopedDrawCapped(grants []SpendableGrant, allocations []ScopedAllocation, excludeRecurring bool, maxTotal int64) ScopedDrawPlan {
	plan := ScopedDrawPlan{
		Credited: make([]int64, len(allocations)),
	}
	if len(grants) == 0 || len(allocations) == 0 || maxTotal <= 0 {
		return plan
	}
	remaining := make([]int64, len(allocations))
	var totalNeed int64
	for i, a := range allocations {
		if a.Amount > 0 {
			remaining[i] = a.Amount
			totalNeed = satAdd(totalNeed, a.Amount)
		}
	}
	if totalNeed <= 0 {
		return plan
	}
	ordered := slices.Clone(grants)
	slices.SortFunc(ordered, compareGrantsWaterfall)

	budget := min(totalNeed, maxTotal)
	for _, g := range ordered {
		if budget == 0 {
			break
		}
		if g.Available <= 0 {
			continue
		}
		if excludeRecurring && (g.FundingSource == string(Recurring) || g.Source == "allowance") {
			continue
		}
		avail := g.Available
		var legAmount int64
		for i, a := range allocations {
			if avail == 0 || budget == 0 {
				break
			}
			if remaining[i] <= 0 || !MatchesScope(g.Scope, a.Scope) {
				continue
			}
			take := min(avail, remaining[i], budget)
			if take <= 0 {
				continue
			}
			avail -= take
			remaining[i] -= take
			budget -= take
			plan.Credited[i] += take
			legAmount += take
		}
		if legAmount > 0 {
			plan.Total += legAmount
			plan.Legs = append(plan.Legs, DrawLeg{GrantID: g.ID, Amount: legAmount})
		}
	}
	return plan
}

// UnitScale is the decimal scale a grant of code is written at: the registry's
// for a currency; for a merchant's own unit its grants' scale, or, for its
// first grant, its declaration in the merchant's file or Vault now, read past
// any replica's cache, under UnitsLock: a settings change that would remove
// or rescale it either commits first, and this reads its result, or sees the
// grant. A path that may make a unit's first grant calls it before it locks any
// customer, so the units lock always comes first.
func (b *Book) UnitScale(ctx context.Context, code string) (int, error) {
	if !unit.IsUnitCode(code) {
		u, ok := unit.Lookup(code)
		if !ok {
			return 0, fmt.Errorf("balance: unknown currency %s", code)
		}
		return u.Decimals, nil
	}
	scale, found, err := b.grantScale(ctx, code)
	if err != nil || found {
		return scale, err
	}
	if err := b.q.LockCatalogKey(ctx, UnitsLock(b.merchant)); err != nil {
		return 0, err
	}
	if scale, found, err := b.grantScale(ctx, code); err != nil || found {
		return scale, err
	}
	return b.declaredScale(ctx, code)
}

// UnitScaleOf is the decimal scale code is counted at, read without the units
// lock: the registry's for a currency, else the merchant's unit's grants'
// scale once it has one, else the merchant's declaration. A quote reads it;
// the grant it promises takes the lock when it is issued.
func UnitScaleOf(ctx context.Context, q *gen.Queries, merchant uuid.UUID, code string) (int, error) {
	if !unit.IsUnitCode(code) {
		u, ok := unit.Lookup(code)
		if !ok {
			return 0, fmt.Errorf("balance: unknown currency %s", code)
		}
		return u.Decimals, nil
	}
	b := NewBook(q, merchant, nil)
	if scale, found, err := b.grantScale(ctx, code); err != nil || found {
		return scale, err
	}
	return b.declaredScale(ctx, code)
}

// declaredScale is the scale the merchant's configuration declares for code.
func (b *Book) declaredScale(ctx context.Context, code string) (int, error) {
	config := db.MerchantConfigOf(b.q)
	if config == nil {
		return 0, fmt.Errorf("%w: %s (no merchant configuration is bound)", ErrUndeclaredUnit, code)
	}
	declared, err := config.StoredCurrencies(ctx, billing.MerchantID(b.merchant))
	if err != nil {
		return 0, fmt.Errorf("balance: read the merchant's units: %w", err)
	}
	i := slices.IndexFunc(declared, func(u billing.PricingUnit) bool { return strings.EqualFold(string(u.Code), code) })
	if i < 0 || declared[i].Scale < 0 || declared[i].Scale > unit.MaxUnitScale {
		return 0, fmt.Errorf("%w: %s", ErrUndeclaredUnit, code)
	}
	return declared[i].Scale, nil
}

func (b *Book) grantScale(ctx context.Context, code string) (int, bool, error) {
	scale, err := b.q.GetGrantUnitScale(ctx, gen.GetGrantUnitScaleParams{MerchantID: b.merchant, Unit: code})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return int(scale), err == nil, err
}

// Issue appends a grant with its deposit, under the customer's lock. A
// grant in a unit effective now first settles what it can of the wallet's
// overdraft.
func (b *Book) Issue(ctx context.Context, in Issue) (gen.BillingCreditGrant, error) {
	if err := in.validate(); err != nil {
		return gen.BillingCreditGrant{}, err
	}
	scale, err := b.UnitScale(ctx, in.Currency)
	if err != nil {
		return gen.BillingCreditGrant{}, err
	}
	if err := b.LockCustomer(ctx, in.Customer); err != nil {
		return gen.BillingCreditGrant{}, err
	}
	effective := in.EffectiveAt
	if effective.IsZero() {
		effective = b.now()
	}
	var sourceID *string
	if in.SourceID != "" {
		sourceID = &in.SourceID
	}
	if in.Description != nil && *in.Description == "" {
		in.Description = nil
	}
	scope := CanonicalizeGrantScope(GrantScope{
		ProductIDs: in.ApplicableProductIDs,
		MeterKeys:  in.ApplicableMeterKeys,
		Origins:    in.ApplicableOrigins,
	})
	grant, err := b.q.InsertWalletGrant(ctx, gen.InsertWalletGrantParams{
		MerchantID: b.merchant, CustomerID: in.Customer, Currency: in.Currency, UnitScale: int16(scale), Amount: in.Amount, // #nosec G115 -- a scale is at most 18
		Priority: int16(in.priority()), FundingSource: string(in.Funding), PaidAmount: in.PaidAmount, PaidCurrency: in.PaidCurrency, // #nosec G115 -- validated 0 to 255
		Source: in.Source, SourceID: sourceID, Invoker: in.Invoker, ProductID: in.Product, InvoiceLineID: in.InvoiceLine,
		PaymentID: in.Payment, Description: in.Description, EffectiveAt: effective, ExpiresAt: in.ExpiresAt, OriginGrantID: in.OriginGrantID,
		ApplicableProductIds: scope.ProductIDs, ApplicableMeterKeys: scope.MeterKeys, ApplicableOrigins: originsToStrings(scope.Origins),
	})
	if err != nil {
		return grant, fmt.Errorf("balance: record the grant: %w", err)
	}
	if _, _, err := b.Post(ctx, Transaction{Customer: grant.CustomerID, Currency: grant.Currency, Type: Deposit, Grant: grant.ID, Amount: grant.Amount,
		Coord: Coord{Operation: OpDeposit, Source: "grant", SourceID: grant.ID.String()}, Invoker: &grant.Invoker}); err != nil {
		return grant, fmt.Errorf("balance: deposit grant %s: %w", grant.ID, err)
	}
	if err := b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantCreated, grant, grant.Amount, b.now(), "credit_grant.created:"+grant.ID.String()); err != nil {
		return grant, err
	}
	// It pays first for usage the unit's earlier grants could not, revenue
	// as it is spent.
	if unit.IsUnitCode(grant.Currency) && !effective.After(b.now()) {
		settled, err := b.SettleOverdraft(ctx, grant.CustomerID, grant.Currency, grant.ID.String())
		if err != nil {
			return grant, err
		}
		if settled > 0 {
			if grant, err = b.Grant(ctx, grant.ID); err != nil {
				return grant, fmt.Errorf("balance: reload grant %s: %w", grant.ID, err)
			}
		}
	}
	return grant, nil
}

// SettleOverdraft pays what a unit's usage overdrew from the customer's
// grants live now, in spending order: one overdraft_settle spend per grant
// drawn, at sourceID (the new grant, or the posting that overdrew). An
// overdraft never stands beside live credit, which admission would hold back
// until it lapsed. It answers what it settled.
func (b *Book) SettleOverdraft(ctx context.Context, customer uuid.UUID, currency, sourceID string) (int64, error) {
	if !unit.IsUnitCode(currency) {
		return 0, nil
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return 0, err
	}
	w, err := b.q.GetWallet(ctx, gen.GetWalletParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("balance: read the overdraft: %w", err)
	}
	if w.Overdraft == 0 {
		return 0, nil
	}
	usageOrigin := string(billing.InvoiceOriginUsage)
	grants, err := b.q.LockSpendableWalletGrants(ctx, gen.LockSpendableWalletGrantsParams{
		MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: b.now(), Origin: &usageOrigin,
	})
	if err != nil {
		return 0, fmt.Errorf("balance: list grants: %w", err)
	}
	left := w.Overdraft
	for _, g := range grants {
		take := min(g.Available, left)
		if take <= 0 {
			continue
		}
		if _, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Spend, Grant: g.ID, Amount: -take,
			Coord: Coord{Operation: OpOverdraftSettle, Source: "overdraft", SourceID: sourceID}}); err != nil {
			return 0, fmt.Errorf("balance: settle the overdraft from grant %s: %w", g.ID, err)
		}
		if left -= take; left == 0 {
			break
		}
	}
	settled := w.Overdraft - left
	if settled == 0 {
		return 0, nil
	}
	if _, err := b.q.ReduceWalletOverdraft(ctx, gen.ReduceWalletOverdraftParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency, Amount: settled}); err != nil {
		return 0, fmt.Errorf("balance: settle the overdraft: %w", err)
	}
	return settled, nil
}

// Grant reads a grant.
func (b *Book) Grant(ctx context.Context, id uuid.UUID) (gen.BillingCreditGrant, error) {
	return b.q.GetWalletGrantByID(ctx, gen.GetWalletGrantByIDParams{MerchantID: b.merchant, ID: id})
}

const DuplicateRefundReturnSource = "duplicate_refund_return"
const DuplicateRefundReturnKeyPrefix = "dupr-return:"

// RestoreDuplicateRefund issues a failed refund slice on the terms of the original free grant.
func (b *Book) RestoreDuplicateRefund(ctx context.Context, from gen.BillingCreditGrant, amount int64, sourceID string) error {
	priority := int(from.Priority)
	scope := grantScopeFromColumns(from.ApplicableProductIds, from.ApplicableMeterKeys, from.ApplicableOrigins)
	_, err := b.Issue(ctx, Issue{
		Customer: from.CustomerID, Currency: from.Currency, Amount: amount,
		Funding: FundingSource(from.FundingSource), Priority: &priority,
		Source: DuplicateRefundReturnSource, SourceID: sourceID, Invoker: "openrails",
		Description: from.Description, ExpiresAt: from.ExpiresAt,
		ApplicableProductIDs: scope.ProductIDs, ApplicableMeterKeys: scope.MeterKeys, ApplicableOrigins: scope.Origins,
	})
	return err
}

// GiveBack returns to the customer, as a new grant lapsing at expiresAt
// (nil: never), credit a price fall gives back: a positive spend at the
// posting's source under the grant's own source_id, apart from the posting's
// draws. sourceID is the grant's once-only key: the posting's id, the grant
// the credit came from and the grant it first came from, after colons
// (usage given back of usage given back names its origin), or the posting's
// id alone for what no draw explains. A replay finds the grant already given.
func (b *Book) GiveBack(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, sourceID string, expiresAt *time.Time,
	invoice *uuid.UUID) (gen.BillingCreditGrant, error) {
	return b.giveBack(ctx, customer, currency, amount, coord, sourceID, b.now(), expiresAt, false, invoice, nil, nil, GrantScope{})
}

// Draw names the spends that drew credit into something that may give it
// back: those at Coord or, with Invoice set, those at Coord's operation and
// source naming Invoice.
type Draw struct {
	Coord   Coord
	Invoice uuid.UUID
}

// GiveBackDrawn returns amount from the end of the credit still held from
// draw. Earlier returns took from its end, leaving the first held in spending
// order. Each part lapses with the grant it came from. Compose inside a
// transaction.
func (b *Book) GiveBackDrawn(ctx context.Context, customer uuid.UUID, currency string, draw Draw, held, amount int64, coord Coord, invoice *uuid.UUID) error {
	if amount <= 0 {
		return nil
	}
	if amount > held {
		return fmt.Errorf("balance: cannot give back %d of %d held", amount, held)
	}
	var spends []gen.BillingCreditTransaction
	var err error
	if draw.Invoice == uuid.Nil {
		spends, err = b.atKey(ctx, customer, currency, Spend, draw.Coord)
	} else {
		spends, err = b.q.ListInvoiceWalletDraws(ctx, gen.ListInvoiceWalletDrawsParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency,
			InvoiceID: draw.Invoice, Operation: string(draw.Coord.Operation), Source: draw.Coord.Source})
	}
	if err != nil {
		return fmt.Errorf("balance: read spends to give back: %w", err)
	}

	start := held - amount
	parts := make(map[uuid.UUID]int64)
	var grants []uuid.UUID
	var drawn int64
	for _, spend := range spends {
		end := drawn + min(-spend.Amount, held-drawn)
		if part := end - max(start, drawn); part > 0 {
			if parts[spend.GrantID] == 0 {
				grants = append(grants, spend.GrantID)
			}
			parts[spend.GrantID] += part
		}
		drawn = end
		if drawn == held {
			break
		}
	}
	if drawn < held {
		return fmt.Errorf("balance: %d held exceeds the %d drawn", held, drawn)
	}

	for _, id := range grants {
		grant, err := b.Grant(ctx, id)
		if err != nil {
			return fmt.Errorf("balance: read drawn grant %s: %w", id, err)
		}
		origin := creditOrigin(grant.ID, grant.OriginGrantID)
		key := coord.SourceID + "/" + grant.ID.String() + ":" + origin.String()
		effective := b.now()
		lapsed := grant.ExpiresAt != nil && !grant.ExpiresAt.After(effective)
		if lapsed {
			effective = grant.EffectiveAt
		}
		scope := grantScopeFromColumns(grant.ApplicableProductIds, grant.ApplicableMeterKeys, grant.ApplicableOrigins)
		_, err = b.giveBack(ctx, customer, currency, parts[id], coord, key, effective, grant.ExpiresAt, lapsed, invoice, &grant, origin, scope)
		if err != nil {
			return err
		}
	}
	return nil
}

func creditOrigin(id uuid.UUID, origin *uuid.UUID) *uuid.UUID {
	if origin != nil {
		return origin
	}
	return &id
}

func (b *Book) giveBack(ctx context.Context, customer uuid.UUID, currency string, amount int64, coord Coord, sourceID string, effective time.Time, expiresAt *time.Time,
	lapsed bool, invoice *uuid.UUID, from *gen.BillingCreditGrant, origin *uuid.UUID, scope GrantScope) (gen.BillingCreditGrant, error) {
	coord.SourceID = sourceID + "/given_back"
	if err := coord.Validate(); err != nil {
		return gen.BillingCreditGrant{}, err
	}
	scale, err := b.UnitScale(ctx, currency)
	if err != nil {
		return gen.BillingCreditGrant{}, err
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return gen.BillingCreditGrant{}, err
	}
	key := sourceID
	grant, err := b.q.GetWalletGrantBySourceID(ctx, gen.GetWalletGrantBySourceIDParams{MerchantID: b.merchant, CustomerID: customer, SourceID: key})
	if err == nil {
		return grant, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return grant, err
	}
	canonScope := CanonicalizeGrantScope(scope)
	in := gen.InsertWalletGrantParams{
		MerchantID: b.merchant, CustomerID: customer, Currency: currency, UnitScale: int16(scale), Amount: amount, // #nosec G115 -- a scale is at most 18
		Priority: FreePriority, FundingSource: string(Grant), Source: UsageReversal, SourceID: &key, Invoker: "openrails", EffectiveAt: effective, ExpiresAt: expiresAt,
		OriginGrantID:        origin,
		ApplicableProductIds: canonScope.ProductIDs,
		ApplicableMeterKeys:  canonScope.MeterKeys,
		ApplicableOrigins:    originsToStrings(canonScope.Origins),
	}
	movement := Spend
	if from != nil {
		movement = Deposit
		in.Priority, in.FundingSource = from.Priority, from.FundingSource
		in.ProductID, in.Description = from.ProductID, from.Description
		if from.PaidAmount > 0 {
			in.PaidAmount = MulDiv(from.PaidAmount, amount, from.Amount)
			if FundingSource(from.FundingSource).Paid() {
				// A fractional unit of paid basis still belongs to a paid grant.
				// The report values this slice from its original grant.
				in.PaidAmount = max(in.PaidAmount, 1)
			}
			if in.PaidAmount > 0 {
				in.PaidCurrency = from.PaidCurrency
			}
		}
	}
	grant, err = b.q.InsertWalletGrant(ctx, in)
	if err != nil {
		return grant, fmt.Errorf("balance: record the usage given back: %w", err)
	}
	if _, _, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: movement, Grant: grant.ID, Amount: amount, Coord: coord, Invoice: invoice}); err != nil {
		return grant, err
	}
	if err := b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantCreated, grant, amount, b.now(), "credit_grant.created:"+grant.ID.String()); err != nil {
		return grant, err
	}
	if lapsed {
		if _, applied, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Expire, Grant: grant.ID, Amount: -amount,
			Coord: Coord{Operation: OpCreditExpire, Source: "credit_expiry", SourceID: grant.ID.String()}}); err != nil {
			return grant, fmt.Errorf("balance: expire grant %s: %w", grant.ID, err)
		} else if applied {
			if err := b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantExpired, grant, amount, b.now(), "credit_grant.expired:"+grant.ID.String()); err != nil {
				return grant, err
			}
		}
	}
	if !lapsed && grant.OriginGrantID != nil {
		if err := b.reclaimReturnedCredit(ctx, grant); err != nil {
			return grant, err
		}
	}
	return grant, nil
}

// SpendLine is an invoice line a spend of credit pays, carrying its invoice
// and applicability scope: its movements name its invoice.
type SpendLine struct {
	Invoice     uuid.UUID
	InvoiceLine uuid.UUID
	Product     *uuid.UUID
	Origin      billing.InvoiceOrigin
	MeterKey    string
}

// Scope returns the drawdown scope represented by l (empty/fail-closed if nil).
func (l *SpendLine) Scope() DrawScope {
	if l == nil {
		return DrawScope{}
	}
	var productID *uuid.UUID
	if l.Product != nil && *l.Product != uuid.Nil {
		p := *l.Product
		productID = &p
	}
	return DrawScope{
		Origin:    l.Origin,
		ProductID: productID,
		MeterKey:  l.MeterKey,
	}
}

func scopeOriginArg(origin billing.InvoiceOrigin) *string {
	if origin == "" {
		return nil
	}
	s := string(origin)
	return &s
}

func scopeProductArg(id *uuid.UUID) *uuid.UUID {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	p := *id
	return &p
}

func scopeStringArg(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Spend consumes amount from the customer's live grants in spending order
// (priority, then scoped before unrestricted, then the soonest expiry, none
// last, then the oldest), locked in that order: one spend per grant drawn,
// each at the caller's key. It is the one spending path; every read that
// projects spending uses the same order. Nothing is applied unless the grants
// cover amount; compose inside a transaction.
func (b *Book) Spend(ctx context.Context, customer uuid.UUID, currency string, amount int64, invoker, resource string, coord Coord) (bool, error) {
	return b.SpendInto(ctx, customer, currency, amount, invoker, resource, coord, nil)
}

// SpendInto is Spend paying an invoice line priced in the grant's unit; nil is
// an unscoped draw (matches unrestricted grants only).
func (b *Book) SpendInto(ctx context.Context, customer uuid.UUID, currency string, amount int64, invoker, resource string, coord Coord, into *SpendLine) (applied bool, err error) {
	if amount <= 0 {
		return false, fmt.Errorf("balance: spend amount must be positive, got %d", amount)
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return false, err
	}
	// A spend committed at this key replays, whatever grants it drew.
	if prior, err := b.atKey(ctx, customer, currency, Spend, coord); err != nil || len(prior) > 0 {
		return false, err
	}
	scope := into.Scope()
	grants, err := b.q.LockSpendableWalletGrants(ctx, gen.LockSpendableWalletGrantsParams{
		MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: b.now(), LiveAt: b.liveAt,
		Origin: scopeOriginArg(scope.Origin), ProductID: scopeProductArg(scope.ProductID), MeterKey: scopeStringArg(scope.MeterKey),
	})
	if err != nil {
		return false, fmt.Errorf("balance: list grants: %w", err)
	}
	var total int64
	spendable := grants
	if b.excludeRecurring {
		spendable = grants[:0]
		for _, grant := range grants {
			if grant.FundingSource == string(Recurring) || grant.Source == "allowance" {
				continue
			}
			spendable = append(spendable, grant)
		}
	}
	for _, grant := range spendable {
		total += grant.Available
	}
	if total < amount {
		return false, fmt.Errorf("%w (need %d, have %d %s)", ErrInsufficientCredits, amount, total, currency)
	}
	var invoice *uuid.UUID
	if into != nil && into.Invoice != uuid.Nil {
		invoice = &into.Invoice
	}
	left := amount
	for _, grant := range spendable {
		if left == 0 {
			break
		}
		take := min(grant.Available, left)
		if take <= 0 {
			continue
		}
		id, inv, res := grant.ID, invoker, resource
		_, grantApplied, err := b.Post(ctx, Transaction{Customer: customer, Currency: currency, Type: Spend, Grant: id, Amount: -take,
			Coord: coord, Invoker: &inv, Resource: &res, Invoice: invoice})
		if err != nil {
			return applied, fmt.Errorf("balance: spend from grant %s: %w", grant.ID, err)
		}
		// One movement per grant: any that inserted moved money now; all
		// replaying means the spend was committed at this key.
		applied = applied || grantApplied
		left -= take
	}
	return applied, nil
}

// SpendAllocations draws as much as matching live grants cover across
// allocations under one idempotency coordinate: it locks live grants via
// LockLiveWalletGrants, plans with PlanScopedDraw, and posts at most one
// credit_transactions row per grant_id.
func (b *Book) SpendAllocations(ctx context.Context, customer uuid.UUID, currency string, allocations []ScopedAllocation, invoker, resource string, coord Coord, invoice *uuid.UUID) (ScopedDrawPlan, bool, error) {
	return b.spendAllocations(ctx, customer, currency, allocations, math.MaxInt64, invoker, resource, coord, invoice)
}

// SpendAllocationsUpTo is SpendAllocations bounded to draw at most maxTotal in
// aggregate across all allocations.
func (b *Book) SpendAllocationsUpTo(ctx context.Context, customer uuid.UUID, currency string, allocations []ScopedAllocation, maxTotal int64, invoker, resource string, coord Coord, invoice *uuid.UUID) (ScopedDrawPlan, bool, error) {
	return b.spendAllocations(ctx, customer, currency, allocations, maxTotal, invoker, resource, coord, invoice)
}

func (b *Book) spendAllocations(ctx context.Context, customer uuid.UUID, currency string, allocations []ScopedAllocation, maxTotal int64, invoker, resource string, coord Coord, invoice *uuid.UUID) (ScopedDrawPlan, bool, error) {
	empty := ScopedDrawPlan{Credited: make([]int64, len(allocations))}
	if len(allocations) == 0 || maxTotal <= 0 {
		return empty, false, nil
	}
	hasPositive := false
	for _, a := range allocations {
		if a.Amount > 0 {
			hasPositive = true
			break
		}
	}
	if !hasPositive {
		return empty, false, nil
	}
	if err := b.LockCustomer(ctx, customer); err != nil {
		return empty, false, err
	}
	// A spend committed at this key replays, whatever grants it drew.
	if prior, err := b.atKey(ctx, customer, currency, Spend, coord); err != nil || len(prior) > 0 {
		return empty, false, err
	}
	rows, err := b.q.LockLiveWalletGrants(ctx, gen.LockLiveWalletGrantsParams{
		MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: b.now(), LiveAt: b.liveAt,
	})
	if err != nil {
		return empty, false, fmt.Errorf("balance: list grants: %w", err)
	}
	plan := PlanScopedDrawCapped(SpendableGrantsFromLocked(rows), allocations, b.excludeRecurring, maxTotal)
	if plan.Total == 0 {
		return plan, false, nil
	}
	var applied bool
	for _, leg := range plan.Legs {
		inv, res := invoker, resource
		_, grantApplied, err := b.Post(ctx, Transaction{
			Customer: customer, Currency: currency, Type: Spend, Grant: leg.GrantID, Amount: -leg.Amount,
			Coord: coord, Invoker: &inv, Resource: &res, Invoice: invoice,
		})
		if err != nil {
			return plan, applied, fmt.Errorf("balance: spend from grant %s: %w", leg.GrantID, err)
		}
		applied = applied || grantApplied
	}
	return plan, applied, nil
}

// SettleRunningCharges posts the customer's usage before an instant and what
// its running charges accrued through it, before a grant is expired, revoked
// or refunded at it: the grant funds what accrued while it lived. An instant
// not before now posts all the usage, after expiring the grants that lapsed by
// now, each once what came before its lapse posted.
func (b *Book) SettleRunningCharges(ctx context.Context, customer uuid.UUID, currency string, through time.Time) (bool, error) {
	if !through.Before(b.now()) {
		if _, idle, err := b.issueAndExpire(ctx, customer, currency, b.now()); err != nil || idle {
			return false, err
		}
	}
	return b.settleUsage(ctx, customer, currency, through, through)
}

// settleUsage posts the customer's usage that occurred before cut and its
// running charges through through (none when zero), drawing the grants live
// just before cut; a cut not before now posts all the usage. The usage
// poster bound to the transaction posts them into the period's usage invoice.
func (b *Book) settleUsage(ctx context.Context, customer uuid.UUID, currency string, cut, through time.Time) (bool, error) {
	if !cut.Before(b.now()) {
		cut = time.Time{}
	}
	if usage := db.UsageLedgerOf(b.q); usage != nil {
		return usage.PostUsage(ctx, b.q, b.merchant, customer, currency, cut, through, b.now(), false)
	}
	_, err := b.q.GetUsagePosting(ctx, gen.GetUsagePostingParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return false, fmt.Errorf("balance: customer %s has usage or running charges to post first, and no usage ledger is bound", customer)
}

// ExpireLapsed lapses what is left on every grant past its expiry, one expire
// per grant, and returns the total. Idempotent: an expired grant has none left.
// It takes the customer's lock.
func (b *Book) ExpireLapsed(ctx context.Context, customer uuid.UUID, currency string) (int64, error) {
	return b.ExpireLapsedBy(ctx, customer, currency, b.now())
}

// ExpireLapsedBy is ExpireLapsed for the grants that lapsed by an instant. Each
// grant first funds the customer's usage and what its running charges accrued
// until it lapsed; the usage since waits for its period's end. A credit
// allowance's grant lapses AllowanceFoldDelay after its window ends, so usage
// admitted in the window and synced late still draws it. The credit
// allowances in currency first issue the windows the customer's usage was
// stamped in (IssueCredit), so each window's usage posts against its grant.
func (b *Book) ExpireLapsedBy(ctx context.Context, customer uuid.UUID, currency string, by time.Time) (int64, error) {
	expired, _, err := b.issueAndExpire(ctx, customer, currency, by)
	return expired, err
}

// issueAndExpire is ExpireLapsedBy, reporting an account the issuer found
// idle: its lapsed grants expire with nothing posted, and the transaction
// posts none of its usage.
func (b *Book) issueAndExpire(ctx context.Context, customer uuid.UUID, currency string, by time.Time) (expired int64, idle bool, err error) {
	if idle, err = b.issueCredit(ctx, customer, currency, false); err != nil {
		return 0, false, err
	}
	expired, err = b.expireLapsedBy(ctx, customer, currency, by, !idle)
	return expired, idle, err
}

// IssueCredit issues what the customer's credit allowances in currency owe it
// now (Service.IssueAllowanceCredit through the usage ledger bound to the
// transaction): the windows its usage was stamped in, and with current the
// window now falls in, as the customer's own read or a spend does.
func (b *Book) IssueCredit(ctx context.Context, customer uuid.UUID, currency string, current bool) error {
	_, err := b.issueCredit(ctx, customer, currency, current)
	return err
}

func (b *Book) issueCredit(ctx context.Context, customer uuid.UUID, currency string, current bool) (idle bool, err error) {
	l := db.UsageLedgerOf(b.q)
	if l == nil {
		return false, nil
	}
	return l.IssueAllowanceCredit(ctx, b.q, b.merchant, customer, currency, b.now(), current)
}

// settleBefore posts the customer's usage before at: each grant that lapsed
// by then once what came before its lapse posted, then the rest. Without
// post (an idle account) the lapsed grants expire with nothing posted.
func (b *Book) settleBefore(ctx context.Context, customer uuid.UUID, currency string, at time.Time, post bool) error {
	if _, err := b.expireLapsedBy(ctx, customer, currency, at, post); err != nil {
		return err
	}
	if !post || !at.Before(b.now()) {
		return nil
	}
	_, err := b.settleUsage(ctx, customer, currency, at, at)
	return err
}

// expireLapsedBy is ExpireLapsedBy without issuing credit: a credit
// allowance's grant that expired by by lapses once AllowanceFoldDelay has
// passed since. Without post nothing posts first.
func (b *Book) expireLapsedBy(ctx context.Context, customer uuid.UUID, currency string, by time.Time, post bool) (int64, error) {
	if err := b.LockCustomer(ctx, customer); err != nil {
		return 0, err
	}
	lapsed, err := b.q.ListLapsedWalletGrants(ctx, gen.ListLapsedWalletGrantsParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency, AsOf: by,
		AllowanceAsOf: earlier(by, b.now().Add(-AllowanceFoldDelay))})
	if err != nil {
		return 0, fmt.Errorf("balance: list lapsed grants: %w", err)
	}
	if len(lapsed) == 0 {
		return 0, nil
	}
	var expired int64
	for _, grant := range lapsed {
		if post {
			if _, err := b.settleUsage(ctx, customer, currency, grant.ExpiresAt, grant.ExpiresAt); err != nil {
				return expired, fmt.Errorf("balance: settle running charges at grant %s: %w", grant.ID, err)
			}
		}
		// What settled at an earlier grant's lapse may have drawn this one.
		current, err := b.Grant(ctx, grant.ID)
		if err != nil {
			return expired, fmt.Errorf("balance: reload grant %s: %w", grant.ID, err)
		}
		if current.Remaining <= 0 {
			continue
		}
		broken, err := b.expireGrant(ctx, current)
		if err != nil {
			return expired, err
		}
		expired += broken
	}
	return expired, nil
}

// RolloverSplit computes the exact rolled-over amount, breakage amount, and
// paid basis conservation when a grant with face amount, paid basis, and
// remaining balance lapses under rolloverCap.
// Exact conservation invariant: brokenWorth + rollPaid == Worth(paid, amount, remaining).
func RolloverSplit(paid, amount, remaining, rolloverCap int64) (roll, broken, rollPaid, brokenWorth int64) {
	if remaining <= 0 {
		return 0, 0, 0, 0
	}
	if rolloverCap > 0 {
		roll = min(remaining, rolloverCap)
	}
	broken = remaining - roll
	totalWorth := Worth(paid, amount, remaining)
	brokenWorth = Worth(paid, amount, broken)
	rollPaid = totalWorth - brokenWorth
	return roll, broken, rollPaid, brokenWorth
}

func (b *Book) expireGrant(ctx context.Context, grant gen.BillingCreditGrant) (int64, error) {
	remaining := grant.Remaining
	if remaining <= 0 {
		return 0, nil
	}
	if grant.ExpiresAt != nil {
		inst, err := b.q.GetCommitInstallmentByGrantID(ctx, gen.GetCommitInstallmentByGrantIDParams{
			MerchantID:    b.merchant,
			CreditGrantID: grant.ID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("balance: check commit rollover for grant %s: %w", grant.ID, err)
		}
		if err == nil && inst.RolloverCap != nil && *inst.RolloverCap > 0 && inst.RolloverDurationDays != nil && inst.RolloverGrantID == nil {
			roll, broken, rollPaid, _ := RolloverSplit(grant.PaidAmount, grant.Amount, remaining, *inst.RolloverCap)
			if roll > 0 {
				if _, _, err := b.Post(ctx, Transaction{
					Customer: grant.CustomerID,
					Currency: grant.Currency,
					Type:     Rollover,
					Grant:    grant.ID,
					Amount:   -roll,
					Coord:    Coord{Operation: OpCreditRollover, Source: "commit_rollover", SourceID: grant.ID.String()},
				}); err != nil {
					return 0, fmt.Errorf("balance: rollover grant %s: %w", grant.ID, err)
				}
				rollSourceID := "rollover:" + grant.ID.String()
				rolloverGrant, err := b.q.GetWalletGrantBySourceID(ctx, gen.GetWalletGrantBySourceIDParams{
					MerchantID: b.merchant,
					CustomerID: grant.CustomerID,
					SourceID:   rollSourceID,
				})
				if errors.Is(err, pgx.ErrNoRows) {
					prio := int(grant.Priority)
					funding := Grant
					var paidCur *string
					if rollPaid > 0 {
						funding = Purchase
						paidCur = grant.PaidCurrency
					}
					scope := grantScopeFromColumns(grant.ApplicableProductIds, grant.ApplicableMeterKeys, grant.ApplicableOrigins)
					exp := grant.ExpiresAt.AddDate(0, 0, int(*inst.RolloverDurationDays))
					rolloverGrant, err = b.Issue(ctx, Issue{
						Customer:             grant.CustomerID,
						Currency:             grant.Currency,
						Amount:               roll,
						Funding:              funding,
						Priority:             &prio,
						PaidAmount:           rollPaid,
						PaidCurrency:         paidCur,
						Source:               "commit_rollover",
						SourceID:             rollSourceID,
						Invoker:              "openrails",
						Product:              grant.ProductID,
						Description:          grant.Description,
						EffectiveAt:          *grant.ExpiresAt,
						ExpiresAt:            &exp,
						OriginGrantID:        creditOrigin(grant.ID, grant.OriginGrantID),
						ApplicableProductIDs: scope.ProductIDs,
						ApplicableMeterKeys:  scope.MeterKeys,
						ApplicableOrigins:    scope.Origins,
					})
				}
				if err != nil {
					return 0, fmt.Errorf("balance: issue rollover grant for %s: %w", grant.ID, err)
				}
				if _, err := b.q.SetCommitInstallmentRolloverGrant(ctx, gen.SetCommitInstallmentRolloverGrantParams{
					MerchantID:      b.merchant,
					ID:              inst.ID,
					RolloverGrantID: rolloverGrant.ID,
					Now:             b.now(),
				}); err != nil {
					return 0, fmt.Errorf("balance: link rollover grant %s to installment %s: %w", rolloverGrant.ID, inst.ID, err)
				}
				remaining = broken
			}
		}
	}
	if remaining <= 0 {
		return 0, nil
	}
	_, applied, err := b.Post(ctx, Transaction{Customer: grant.CustomerID, Currency: grant.Currency, Type: Expire, Grant: grant.ID, Amount: -remaining,
		Coord: Coord{Operation: OpCreditExpire, Source: "credit_expiry", SourceID: grant.ID.String()}})
	if err != nil {
		return 0, fmt.Errorf("balance: expire grant %s: %w", grant.ID, err)
	}
	if applied {
		if err := b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantExpired, grant, remaining, b.now(), "credit_grant.expired:"+grant.ID.String()); err != nil {
			return 0, err
		}
	}
	return remaining, nil
}

// DebitRefundGrant posts an exact refund debit after the caller settled usage and locked the customer.
func (b *Book) DebitRefundGrant(ctx context.Context, grant gen.BillingCreditGrant, amount int64, coord Coord, payment *uuid.UUID) (bool, error) {
	_, applied, err := b.Post(ctx, Transaction{Customer: grant.CustomerID, Currency: grant.Currency, Type: Refund, Grant: grant.ID, Amount: -amount, Coord: coord, Payment: payment})
	if err != nil || !applied {
		return false, err
	}
	return true, b.recordCreditGrantEvent(ctx, billing.HostEventCreditGrantRevoked, grant, amount, b.now(), "credit_grant.revoked:"+grant.ID.String()+":"+coord.String())
}

func (b *Book) recordCreditGrantEvent(ctx context.Context, kind billing.HostEventType, grant gen.BillingCreditGrant, amount int64, at time.Time, dedupeKey string) error {
	eff := grant.EffectiveAt
	payload := hostevents.CreditGrant{
		CreditGrantID: billing.CreditGrantID(grant.ID),
		CustomerID:    billing.CustomerID(grant.CustomerID),
		Currency:      catalog.Currency(grant.Currency),
		Amount:        amount,
		FundingSource: billing.CreditFundingSource(grant.FundingSource),
		ProductID:     (*billing.ProductID)(grant.ProductID),
		PaymentID:     (*billing.PaymentID)(grant.PaymentID),
		EffectiveAt:   &eff,
		ExpiresAt:     grant.ExpiresAt,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	cur := grant.Currency
	if err := hostevents.Record(ctx, b.q, hostevents.Fact{
		MerchantID:  grant.MerchantID,
		EventType:   string(kind),
		SubjectType: "credit_grant",
		SubjectID:   grant.ID,
		Amount:      &amount,
		Currency:    &cur,
		OccurredAt:  at.UTC(),
		Data:        raw,
		DedupeKey:   dedupeKey,
	}); err != nil {
		return fmt.Errorf("balance: %s %s: %w", kind, grant.ID, err)
	}
	return nil
}

// atKey lists the customer's movements of typ at coord, one per grant drawn.
func (b *Book) atKey(ctx context.Context, customer uuid.UUID, currency string, typ Type, coord Coord) ([]gen.BillingCreditTransaction, error) {
	rows, err := b.q.ListWalletTransactionsAtKey(ctx, gen.ListWalletTransactionsAtKeyParams{MerchantID: b.merchant, CustomerID: customer, Currency: currency,
		Type: string(typ), Operation: string(coord.Operation), Source: coord.Source, SourceID: coord.SourceID})
	if err != nil {
		return nil, fmt.Errorf("balance: read movements at %s/%s/%s: %w", coord.Operation, coord.Source, coord.SourceID, err)
	}
	return rows, nil
}
