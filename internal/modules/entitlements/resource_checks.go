package entitlements

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/entitlementrules"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func validKey(key string) bool {
	return entitlementrules.ValidKey(key)
}

// validatePrefix requires a byte prefix whose last byte is printable ASCII,
// so the byte after it bounds the prefix's range.
func validatePrefix(prefix string) error {
	return entitlementrules.ValidatePrefix(prefix)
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

// customPlanDBTX forces PostgreSQL's unnamed-statement protocol
// (pgx.QueryExecModeCacheDescribe) on every read so each derived query is
// planned for its own customer without a SET LOCAL plan_cache_mode round trip.
// A generic plan prices a customer holding three products and one holding
// fifty thousand alike, and its key-range scan per held product is
// O(held x catalog) for the latter.
type customPlanDBTX struct {
	inner gen.DBTX
}

func (c customPlanDBTX) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return c.inner.Exec(ctx, sql, append([]any{pgx.QueryExecModeCacheDescribe}, args...)...)
}

func (c customPlanDBTX) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return c.inner.Query(ctx, sql, append([]any{pgx.QueryExecModeCacheDescribe}, args...)...)
}

func (c customPlanDBTX) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return c.inner.QueryRow(ctx, sql, append([]any{pgx.QueryExecModeCacheDescribe}, args...)...)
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
	policy, err := LoadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return nil, false, err
	}
	if len(q.Customers) == 0 {
		return s.listHolders(ctx, mid.UUID(), q.Keys[0], at, q.After.Customer, q.Limit, policy)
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
	dbtx := customPlanDBTX{s.db.ReadQx(ctx)}
	var rows []Held
	if keys != nil {
		found, err := checkDerivedEntitlementsWithGrants(ctx, dbtx, gen.CheckDerivedEntitlementsParams{
			MerchantID: mid.UUID(), CustomerIds: customers, Entitlements: keys, AtTime: at,
			SuspendDuringDunning: policy.SuspendDuringDunning, SuspendWhenHeld: policy.SuspendWhenHeld,
			RowLimit: int32(len(customers) * len(keys)), // #nosec G115 -- both are bounded by MaxBatchItems
		})
		if err != nil {
			return nil, false, err
		}
		rows = make([]Held, 0, len(found))
		for _, f := range found {
			rows = append(rows, Held{f.CustomerID, f.Entitlement, models.SeatsOf(f.Quantity)})
		}
	} else {
		found, err := listDerivedEntitlementsPageWithGrants(ctx, dbtx, gen.ListDerivedEntitlementsPageParams{
			MerchantID: mid.UUID(), CustomerIds: customers, AfterCustomer: q.After.Customer, AfterKey: q.After.Key,
			LowKey: q.Prefix, BeforeKey: before, AtTime: at,
			SuspendDuringDunning: policy.SuspendDuringDunning, SuspendWhenHeld: policy.SuspendWhenHeld,
			RowLimit: limit,
		})
		if err != nil {
			return nil, false, err
		}
		rows = make([]Held, 0, len(found))
		for _, f := range found {
			rows = append(rows, Held{f.CustomerID, f.Entitlement, models.SeatsOf(f.Quantity)})
		}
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
	return entitlementrules.ValidateCheck(params)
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
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	at := params.At
	if at.IsZero() {
		at = s.now()
	}
	limit := params.PrefixLimit
	if limit == 0 {
		limit = billing.DefaultHeldEntitlements
	}
	policy, err := LoadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return out, err
	}
	if len(params.Prefixes) == 0 && len(keys) > 0 {
		found, err := checkDerivedEntitlementsWithGrants(ctx, customPlanDBTX{s.db.ReadQx(ctx)}, gen.CheckDerivedEntitlementsParams{
			MerchantID: mid.UUID(), CustomerIds: customers, Entitlements: keys, AtTime: at,
			SuspendDuringDunning: policy.SuspendDuringDunning, SuspendWhenHeld: policy.SuspendWhenHeld,
			RowLimit: int32(len(keys)), // #nosec G115 -- bounded by MaxBatchItems
		})
		if err != nil {
			return out, err
		}
		for _, f := range found {
			out.Entitlements[f.Entitlement], out.Quantities[f.Entitlement] = true, models.SeatsOf(f.Quantity)
		}
		return out, nil
	}
	if len(keys) == 0 && len(params.Prefixes) == 1 && limit <= MaxEntitlementPage {
		prefix := params.Prefixes[0]
		found, err := listDerivedEntitlementsPageWithGrants(ctx, customPlanDBTX{s.db.ReadQx(ctx)}, gen.ListDerivedEntitlementsPageParams{
			MerchantID: mid.UUID(), CustomerIds: customers, AfterCustomer: customer, AfterKey: "",
			LowKey: prefix, BeforeKey: prefixUpper(prefix), AtTime: at,
			SuspendDuringDunning: policy.SuspendDuringDunning, SuspendWhenHeld: policy.SuspendWhenHeld,
			RowLimit: int32(limit + 1), // #nosec G115 -- bounded above
		})
		if err != nil {
			return out, err
		}
		held := billing.HeldEntitlements{Keys: make([]string, 0, min(len(found), limit))}
		if len(found) > limit {
			held.Truncated = true
			found = found[:limit]
		}
		for _, f := range found {
			held.Keys = append(held.Keys, f.Entitlement)
		}
		out.Held[prefix] = held
		return out, nil
	}
	grantParams := gen.ListGrantKeysParams{MerchantID: mid.UUID(), Keys: []string{}}
	switch {
	case len(params.Prefixes) == 0:
		grantParams.Keys = append(grantParams.Keys, keys...)
	case len(keys) == 0 && len(params.Prefixes) == 1:
		grantParams.LowKey = params.Prefixes[0]
		grantParams.BeforeKey = prefixUpper(params.Prefixes[0])
	}
	err = s.db.ReadOnlySnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		gq := gen.New(customPlanDBTX{s.db.NewWithPgxTx(tx).Qx(ctx)})
		granted, err := gq.ListGrantKeys(ctx, grantParams)
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			for _, g := range granted {
				if _, want := out.Entitlements[g]; want {
					out.Entitlements[g] = true
				}
			}
			found, err := gq.CheckDerivedEntitlements(ctx, gen.CheckDerivedEntitlementsParams{
				MerchantID: mid.UUID(), CustomerIds: customers, Entitlements: keys, AtTime: at,
				SuspendDuringDunning: policy.SuspendDuringDunning, SuspendWhenHeld: policy.SuspendWhenHeld,
				RowLimit: int32(len(keys)), // #nosec G115 -- bounded by MaxBatchItems
			})
			if err != nil {
				return err
			}
			for _, f := range found {
				out.Entitlements[f.Entitlement], out.Quantities[f.Entitlement] = true, models.SeatsOf(f.Quantity)
			}
		}
		for _, prefix := range params.Prefixes {
			before := prefixUpper(prefix)
			var prefixGranted []string
			for _, g := range granted {
				if g >= prefix && g < before {
					prefixGranted = append(prefixGranted, g)
				}
			}
			held := billing.HeldEntitlements{Keys: []string{}}
			var afterKey string
			for {
				pageLimit := min(limit-len(held.Keys), MaxEntitlementPage)
				found, err := gq.ListDerivedEntitlementsPage(ctx, gen.ListDerivedEntitlementsPageParams{
					MerchantID: mid.UUID(), CustomerIds: customers, AfterCustomer: customer, AfterKey: afterKey,
					LowKey: prefix, BeforeKey: before, AtTime: at,
					SuspendDuringDunning: policy.SuspendDuringDunning, SuspendWhenHeld: policy.SuspendWhenHeld,
					RowLimit: int32(pageLimit + 1), // #nosec G115 -- bounded above
				})
				if err != nil {
					return err
				}
				pageKeys := make([]string, 0, len(found)+len(prefixGranted))
				for _, g := range prefixGranted {
					if g > afterKey {
						pageKeys = append(pageKeys, g)
					}
				}
				for _, f := range found {
					if f.Entitlement > afterKey {
						pageKeys = append(pageKeys, f.Entitlement)
					}
				}
				slices.Sort(pageKeys)
				pageKeys = slices.Compact(pageKeys)
				more := len(pageKeys) > pageLimit
				if more {
					pageKeys = pageKeys[:pageLimit]
				}
				held.Keys = append(held.Keys, pageKeys...)
				if !more {
					break
				}
				if len(held.Keys) == limit {
					held.Truncated = true
					break
				}
				afterKey = pageKeys[len(pageKeys)-1]
			}
			out.Held[prefix] = held
		}
		return nil
	})
	return out, err
}

func (s *EntitlementService) checkWithCacheMetadata(ctx context.Context, customer uuid.UUID, keys []string, out *billing.EntitlementCheck) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	policy, err := LoadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return err
	}
	at := s.now()
	rows, err := checkDerivedEntitlementsWithBoundaryAndGrants(ctx, customPlanDBTX{s.db.ReadQx(ctx)}, gen.CheckDerivedEntitlementsWithBoundaryParams{
		MerchantID: mid.UUID(), CustomerID: customer, Entitlements: keys, AtTime: at,
		SuspendDuringDunning: policy.SuspendDuringDunning, SuspendWhenHeld: policy.SuspendWhenHeld,
	})
	if err != nil {
		return err
	}
	out.EvaluatedAt = &at
	for _, row := range rows {
		out.Entitlements[row.Entitlement] = row.Allowed
		out.Quantities[row.Entitlement] = models.SeatsOf(row.Quantity)
		if row.ValidUntil != nil && row.ValidUntil.After(at) && (out.ValidUntil == nil || row.ValidUntil.Before(*out.ValidUntil)) {
			boundary := row.ValidUntil.UTC()
			out.ValidUntil = &boundary
		}
	}
	return nil
}

// listHolders is the reverse lookup: customers holding key at at, after
// afterID (uuid.Nil starts), in id order.
func (s *EntitlementService) listHolders(ctx context.Context, mid uuid.UUID, key string, at time.Time, afterID uuid.UUID, limit int, policy DunningAccessPolicy) ([]Held, bool, error) {
	q := gen.New(customPlanDBTX{s.db.ReadQx(ctx)})
	holders, err := q.ListDerivedEntitlementHolders(ctx, gen.ListDerivedEntitlementHoldersParams{
		MerchantID: mid, Entitlement: key, AtTime: at, AfterID: afterID,
		SuspendDuringDunning: policy.SuspendDuringDunning, SuspendWhenHeld: policy.SuspendWhenHeld,
		RowLimit: int32(limit + 1), // #nosec G115 -- bounded above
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
