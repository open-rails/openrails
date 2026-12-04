package entitlements

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func validKey(key string) bool {
	return key != "" && len(key) <= syntax.MaxEntitlementKeyBytes && utf8.ValidString(key) && !strings.ContainsRune(key, 0)
}

// validatePrefix requires a byte prefix whose last byte is printable ASCII,
// so the byte after it bounds the prefix's range.
func validatePrefix(prefix string) error {
	if !validKey(prefix) {
		return apperr.Invalidf("a prefix is 1 to %d bytes of UTF-8 without NUL", syntax.MaxEntitlementKeyBytes).WithParam("prefix")
	}
	if last := prefix[len(prefix)-1]; last < 0x21 || last > 0x7E {
		return apperr.Invalidf("a prefix must end in a printable ASCII byte").WithParam("prefix")
	}
	return nil
}

// prefixUpper is the byte after a prefix's range: its last byte plus one.
func prefixUpper(prefix string) string {
	return prefix[:len(prefix)-1] + string(prefix[len(prefix)-1]+1)
}

// MaxEntitlementPage bounds one page of held keys.
const MaxEntitlementPage = 1000

// Held is one key one customer holds, and the most seats a held per-seat
// product grants it (nil: none per seat).
type Held struct {
	Customer uuid.UUID
	Key      string
	Seats    *int
}

func (h Held) less(o Held) bool {
	if c := bytes.Compare(h.Customer[:], o.Customer[:]); c != 0 {
		return c < 0
	}
	return h.Key < o.Key
}

// Query selects held keys. Customers are 1 to billing.MaxBatchItems
// customers; none reads the holders of the one key in Keys. Keys keeps only
// those keys (at most billing.MaxBatchItems), Prefix only keys under that
// byte prefix. At zero is now. After is the last row of the previous page.
type Query struct {
	Customers []uuid.UUID
	Keys      []string
	Prefix    string
	At        time.Time
	After     Held
	Limit     int
}

func (q Query) validate() error {
	if q.Limit <= 0 || q.Limit > MaxEntitlementPage {
		return apperr.Invalidf("limit must be between 1 and %d", MaxEntitlementPage).WithParam("limit")
	}
	if len(q.Customers) > billing.MaxBatchItems {
		return apperr.Invalidf("customer_id names at most %d customers", billing.MaxBatchItems).WithParam("customer_id")
	}
	if len(q.Keys) > billing.MaxBatchItems {
		return apperr.Invalidf("at most %d entitlements per read", billing.MaxBatchItems).WithParam("entitlement")
	}
	for _, key := range q.Keys {
		if strings.TrimSpace(key) == "" || !validKey(key) {
			return apperr.Invalidf("invalid entitlement key").WithParam("entitlement")
		}
	}
	if q.Prefix != "" {
		if err := validatePrefix(q.Prefix); err != nil {
			return err
		}
	}
	if len(q.Customers) == 0 && (len(q.Keys) != 1 || q.Prefix != "") {
		return apperr.Invalidf("without customer_id, name exactly one entitlement").WithParam("entitlement")
	}
	return nil
}

// customPlans plans each derived read for its own customer. A generic plan
// prices a customer holding three products and one holding fifty thousand
// alike, and its key-range scan per held product is O(held x catalog) for
// the latter.
func customPlans(ctx context.Context, q *gen.Queries) error {
	_, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "plan_cache_mode", Value: "force_custom_plan", IsLocal: true})
	return err
}

// List answers which keys customers hold at q.At, in (customer, key) byte
// order: one page after q.After, and whether another follows. It reads one
// snapshot.
func (s *EntitlementService) List(ctx context.Context, q Query) ([]Held, bool, error) {
	if err := q.validate(); err != nil {
		return nil, false, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	at := q.At
	if at.IsZero() {
		at = s.now()
	}
	if len(q.Customers) == 0 {
		return s.listHolders(ctx, mid.UUID(), q.Keys[0], at, q.After.Customer, q.Limit)
	}
	keys := q.Keys
	if q.Prefix != "" && keys != nil {
		keys = slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return !strings.HasPrefix(k, q.Prefix) })
		if len(keys) == 0 {
			return []Held{}, false, nil
		}
	}
	customers := slices.Clone(q.Customers)
	slices.SortFunc(customers, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	customers = slices.Compact(customers)
	customers = slices.DeleteFunc(customers, func(c uuid.UUID) bool { return bytes.Compare(c[:], q.After.Customer[:]) < 0 })
	if len(customers) == 0 {
		return []Held{}, false, nil
	}
	before := ""
	if q.Prefix != "" {
		before = prefixUpper(q.Prefix)
	}
	limit := int32(q.Limit + 1) // #nosec G115 -- limit is bounded above
	var rows []Held
	err = s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		gq := s.db.NewWithPgxTx(tx).Gen(ctx)
		if err := customPlans(ctx, gq); err != nil {
			return err
		}
		granted, err := s.grantedKeys(ctx, gq, mid.UUID(), customers, keys, q.Prefix, before)
		if err != nil {
			return err
		}
		for customer, held := range granted {
			for _, key := range held {
				rows = append(rows, Held{Customer: customer, Key: key})
			}
		}
		if keys != nil {
			found, err := gq.CheckDerivedEntitlements(ctx, gen.CheckDerivedEntitlementsParams{
				MerchantID: mid.UUID(), CustomerIds: customers, Entitlements: keys, AtTime: at, RowLimit: int32(len(customers) * len(keys)), // #nosec G115 -- both are bounded by MaxBatchItems
			})
			for _, f := range found {
				rows = append(rows, Held{f.CustomerID, f.Entitlement, models.SeatsOf(f.Quantity)})
			}
			return err
		}
		found, err := gq.ListDerivedEntitlementsPage(ctx, gen.ListDerivedEntitlementsPageParams{
			MerchantID: mid.UUID(), CustomerIds: customers, AfterCustomer: q.After.Customer, AfterKey: q.After.Key,
			LowKey: q.Prefix, BeforeKey: before, AtTime: at, RowLimit: limit,
		})
		for _, f := range found {
			rows = append(rows, Held{f.CustomerID, f.Entitlement, models.SeatsOf(f.Quantity)})
		}
		return err
	})
	if err != nil {
		return nil, false, err
	}
	rows = slices.DeleteFunc(rows, func(h Held) bool { return !q.After.less(h) })
	slices.SortFunc(rows, func(a, b Held) int {
		if a.less(b) {
			return -1
		}
		if b.less(a) {
			return 1
		}
		return 0
	})
	rows = foldHeld(rows)
	if len(rows) > q.Limit {
		return rows[:q.Limit], true, nil
	}
	return rows, false, nil
}

// grantedKeys are the keys catalog_grants give each customer: every
// customer's, and its trust tiers' in any currency (the default always).
// keys narrows to exact keys, low and before (” none) to a prefix's range.
func (s *EntitlementService) grantedKeys(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, keys []string, low, before string) (map[uuid.UUID][]string, error) {
	tiers := make(map[uuid.UUID][]string, len(customers))
	for _, c := range customers {
		tiers[c] = []string{"", merchantconfig.DefaultTrustLevel}
	}
	tiered, err := q.ListTierGrantedKeys(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	if len(tiered) > 0 {
		settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
		if err != nil && !errors.Is(err, merchantconfig.ErrNoSettings) {
			return nil, err
		}
		rows, err := q.ListCustomersTrust(ctx, gen.ListCustomersTrustParams{MerchantID: merchantID, CustomerIds: customers,
			RowLimit: int32(min(len(customers)*len(catalog.Currencies()), math.MaxInt32))}) // #nosec G115 -- clamped to int32
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			// The tiers allowance levels qualify on: an assigned tier never
			// hides the one earned.
			qualifying, err := settings.QualifyingTiers(r.AssignedTier, r.EarnedTier, r.TierWaiting)
			if err != nil {
				return nil, err
			}
			for _, tier := range qualifying {
				if !slices.Contains(tiers[r.CustomerID], tier) {
					tiers[r.CustomerID] = append(tiers[r.CustomerID], tier)
				}
			}
		}
	}
	var all []string
	for _, held := range tiers {
		for _, t := range held {
			if !slices.Contains(all, t) {
				all = append(all, t)
			}
		}
	}
	rows, err := q.ListGrantKeys(ctx, gen.ListGrantKeysParams{MerchantID: merchantID, Tiers: all, Keys: append([]string{}, keys...), LowKey: low, BeforeKey: before})
	if err != nil {
		return nil, err
	}
	byTier := map[string][]string{}
	for _, r := range rows {
		byTier[r.Tier] = append(byTier[r.Tier], r.Entitlement)
	}
	out := make(map[uuid.UUID][]string, len(customers))
	for c, held := range tiers {
		for _, t := range held {
			out[c] = append(out[c], byTier[t]...)
		}
	}
	return out, nil
}

// foldHeld makes sorted rows of one customer and key one row with the most
// seats: a key both granted and a product's.
func foldHeld(rows []Held) []Held {
	out := make([]Held, 0, len(rows))
	for _, h := range rows {
		n := len(out)
		if n == 0 || out[n-1].Customer != h.Customer || out[n-1].Key != h.Key {
			out = append(out, h)
			continue
		}
		if h.Seats != nil && (out[n-1].Seats == nil || *h.Seats > *out[n-1].Seats) {
			out[n-1].Seats = h.Seats
		}
	}
	return out
}

// ValidateCheck refuses an entitlement check before it reads anything.
func ValidateCheck(params billing.CheckEntitlementsParams) error {
	if params.CustomerID.IsZero() {
		return apperr.Invalidf("valid customer_id required").WithParam("customer_id")
	}
	if len(params.Entitlements) == 0 && len(params.Prefixes) == 0 {
		return apperr.Invalidf("entitlements or prefixes is required").WithParam("entitlements")
	}
	if len(params.Entitlements) > billing.MaxEntitlementChecks {
		return apperr.Invalidf("at most %d entitlements per check", billing.MaxEntitlementChecks).WithParam("entitlements")
	}
	for _, key := range params.Entitlements {
		if strings.TrimSpace(key) == "" || !validKey(key) {
			return apperr.Invalidf("invalid entitlement key").WithParam("entitlements")
		}
	}
	if len(params.Prefixes) > billing.MaxEntitlementPrefixes {
		return apperr.Invalidf("at most %d prefixes per check", billing.MaxEntitlementPrefixes).WithParam("prefixes")
	}
	for i, prefix := range params.Prefixes {
		if err := validatePrefix(prefix); err != nil {
			return apperr.Invalidf("%s", err.Error()).WithParam("prefixes")
		}
		if slices.Contains(params.Prefixes[:i], prefix) {
			return apperr.Invalidf("duplicate prefix").WithParam("prefixes")
		}
	}
	if params.PrefixLimit < 0 || params.PrefixLimit > billing.MaxHeldEntitlements {
		return apperr.Invalidf("prefix_limit must be between 0 and %d", billing.MaxHeldEntitlements).WithParam("prefix_limit")
	}
	return nil
}

// Check answers whether the customer holds each key at params.At, with its
// seats, and the first keys held under each prefix, in byte order. A current
// exact-key check with IncludeValidity also returns the next boundary.
func (s *EntitlementService) Check(ctx context.Context, customer uuid.UUID, params billing.CheckEntitlementsParams) (billing.EntitlementCheck, error) {
	out := billing.EntitlementCheck{Entitlements: map[string]bool{}, Quantities: map[string]*int{}, Held: map[string]billing.HeldEntitlements{}}
	if err := ValidateCheck(params); err != nil {
		return out, err
	}
	customers := []uuid.UUID{customer}
	keys := slices.Compact(slices.Sorted(slices.Values(params.Entitlements)))
	for _, key := range keys {
		out.Entitlements[key], out.Quantities[key] = false, nil
	}
	if params.IncludeValidity && params.At.IsZero() && len(params.Prefixes) == 0 {
		err := s.checkWithCacheMetadata(ctx, customer, keys, &out)
		return out, err
	}
	if len(keys) > 0 {
		rows, _, err := s.List(ctx, Query{Customers: customers, Keys: keys, At: params.At, Limit: len(keys)})
		if err != nil {
			return out, err
		}
		for _, row := range rows {
			out.Entitlements[row.Key], out.Quantities[row.Key] = true, row.Seats
		}
	}
	limit := params.PrefixLimit
	if limit == 0 {
		limit = billing.DefaultHeldEntitlements
	}
	for _, prefix := range params.Prefixes {
		held := billing.HeldEntitlements{Keys: []string{}}
		var after Held
		for {
			rows, more, err := s.List(ctx, Query{Customers: customers, Prefix: prefix, At: params.At, After: after, Limit: min(limit-len(held.Keys), MaxEntitlementPage)})
			if err != nil {
				return out, err
			}
			for _, row := range rows {
				held.Keys = append(held.Keys, row.Key)
			}
			if !more {
				break
			}
			if len(held.Keys) == limit {
				held.Truncated = true
				break
			}
			after = rows[len(rows)-1]
		}
		out.Held[prefix] = held
	}
	return out, nil
}

func (s *EntitlementService) checkWithCacheMetadata(ctx context.Context, customer uuid.UUID, keys []string, out *billing.EntitlementCheck) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	at := s.now()
	return s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		if err := customPlans(ctx, q); err != nil {
			return err
		}
		rows, err := q.CheckDerivedEntitlementsWithBoundary(ctx, gen.CheckDerivedEntitlementsWithBoundaryParams{
			MerchantID: mid.UUID(), CustomerID: customer, Entitlements: keys, AtTime: at,
		})
		if err != nil {
			return err
		}
		out.EvaluatedAt = &at
		for _, row := range rows {
			out.Entitlements[row.Entitlement] = row.Allowed
			out.Quantities[row.Entitlement] = models.SeatsOf(row.Quantity)
			if row.ValidUntil.After(at) && (out.ValidUntil == nil || row.ValidUntil.Before(*out.ValidUntil)) {
				boundary := row.ValidUntil.UTC()
				out.ValidUntil = &boundary
			}
		}
		// A granted key has no scheduled end.
		granted, err := s.grantedKeys(ctx, q, mid.UUID(), []uuid.UUID{customer}, keys, "", "")
		for _, key := range granted[customer] {
			out.Entitlements[key] = true
		}
		return err
	})
}

// listHolders is the reverse lookup: customers holding key at at, after
// afterID (uuid.Nil starts), in id order.
func (s *EntitlementService) listHolders(ctx context.Context, mid uuid.UUID, key string, at time.Time, afterID uuid.UUID, limit int) ([]Held, bool, error) {
	var holders []gen.ListDerivedEntitlementHoldersRow
	err := s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		if err := customPlans(ctx, q); err != nil {
			return err
		}
		var err error
		holders, err = q.ListDerivedEntitlementHolders(ctx, gen.ListDerivedEntitlementHoldersParams{
			MerchantID: mid, Entitlement: key, AtTime: at, AfterID: afterID, RowLimit: int32(limit + 1), // #nosec G115 -- bounded above
		})
		return err
	})
	if err != nil {
		return nil, false, err
	}
	out := make([]Held, 0, len(holders))
	for _, c := range holders {
		out = append(out, Held{c.CustomerID, key, models.SeatsOf(c.Quantity)})
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// ListEntitlementSources explains why the customer holds each key at at:
// every live window of a product granting it.
func (s *EntitlementService) ListEntitlementSources(ctx context.Context, customer uuid.UUID, keys []string, at time.Time) ([]gen.ListEntitlementSourcesRow, error) {
	if len(keys) == 0 {
		return nil, apperr.Invalidf("entitlements is required").WithParam("entitlements")
	}
	if err := (Query{Customers: []uuid.UUID{customer}, Keys: keys, Limit: 1}).validate(); err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if at.IsZero() {
		at = s.now()
	}
	return s.db.Gen(ctx).ListEntitlementSources(ctx, gen.ListEntitlementSourcesParams{MerchantID: mid.UUID(), CustomerID: customer, Entitlements: keys, AtTime: at})
}
