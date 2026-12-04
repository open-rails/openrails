package ledger

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// foldBatch bounds the customers one fold transaction locks.
const foldBatch = 500

// AllowanceFoldDelay is how long after a window closes the fold job folds
// it: the syncs in flight at its end count. Usage reaching a window after
// its fold is billed but not counted.
const AllowanceFoldDelay = 30 * time.Second

// AllowanceFoldLookback is how far back a fold job with no mark reads ended
// windows; one older still is folded by the customer's next Consume.
const AllowanceFoldLookback = 48 * time.Hour

// FoldAllowances folds the allowance windows of the context's merchant that
// ended after since (zero: AllowanceFoldLookback ago) and
// AllowanceFoldDelay before now, and answers that instant, the next call's
// since. Every customer with one has its grants folded through now under its
// lock (allowances.Customer.Fold), foldBatch customers to a transaction: the
// work grows with the windows that closed, not with customers. A fold is
// once: a grant's stored window moves past the windows it burnt, and usage
// the store places before it is not counted again.
func (s *Service) FoldAllowances(ctx context.Context, since time.Time) (time.Time, error) {
	through := s.now().Add(-AllowanceFoldDelay)
	if since.IsZero() || since.After(through) {
		since = through.Add(-AllowanceFoldLookback)
	}
	store := s.db.EventStore()
	if store == nil {
		return through, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return since, err
	}
	ended, err := store.AllowanceWindowsEnded(ctx, since, through)
	if err != nil {
		return since, err
	}
	customers := make([]uuid.UUID, len(ended))
	for i, c := range ended {
		customers[i] = c.UUID()
	}
	slices.SortFunc(customers, compareUUID)
	for batch := range slices.Chunk(customers, foldBatch) {
		if err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return s.WithDatabase(s.db.NewWithPgxTx(tx)).foldCustomers(ctx, gen.New(tx), mid.UUID(), batch, store)
		}); err != nil {
			return since, err
		}
	}
	return through, nil
}

// foldCustomers folds customers' grants in the caller's transaction, under
// their locks taken at once: their grants, tiers and the store's usage read
// once for all of them.
func (s *Service) foldCustomers(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, store *eventstore.Store) error {
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return err
	}
	meters := allowances.BalancedMeters(defs)
	if len(meters) == 0 {
		return nil
	}
	if err := q.LockBalanceCustomers(ctx, gen.LockBalanceCustomersParams{MerchantID: merchantID, CustomerIds: customers}); err != nil {
		return err
	}
	now := s.now()
	levels, err := s.CustomersTrustLevels(ctx, customers)
	if err != nil {
		return err
	}
	tiers := make(map[uuid.UUID][]string, len(customers))
	currencyTiers := make(map[uuid.UUID]map[string]string, len(customers))
	for _, c := range customers {
		tiers[c], currencyTiers[c] = []string{merchantconfig.DefaultTrustLevel}, map[string]string{}
		for _, l := range levels[c] {
			if !slices.Contains(tiers[c], l.TrustLevel) {
				tiers[c] = append(tiers[c], l.TrustLevel)
			}
			currencyTiers[c][string(l.Currency)] = l.TrustLevel
		}
	}
	grants, err := allowances.LoadGrants(ctx, q, merchantID, now, customers, tiers)
	if err != nil {
		return err
	}
	var subscriptions map[uuid.UUID][]allowances.Subscription
	if keys := allowances.SubscriptionAnchored(defs); len(keys) > 0 {
		if subscriptions, err = allowances.LoadSubscriptions(ctx, q, merchantID, customers, keys); err != nil {
			return err
		}
	}
	stored, err := allowances.LoadBalances(ctx, q, merchantID, customers)
	if err != nil {
		return err
	}
	uses, err := allowances.LoadUses(ctx, store, stored, customers, meters, now)
	if err != nil {
		return err
	}
	var saved []allowances.Saved
	var folds []allowances.Folded
	for _, c := range customers {
		reader := allowances.Customer{Q: q, MerchantID: merchantID, CustomerID: c, Now: now, Tiers: tiers[c], CurrencyTiers: currencyTiers[c],
			Grants: grants[c], Subscriptions: subscriptions[c], Balances: stored[c], Uses: uses[c],
			Period: func(ctx context.Context, unit string, at time.Time) (time.Time, time.Time, error) {
				return s.PricingPeriod(ctx, q, merchantID, c, unit, at)
			}}
		moved, logged, err := reader.Fold(ctx, defs)
		if err != nil {
			return err
		}
		saved, folds = append(saved, moved...), append(folds, logged...)
	}
	if err := allowances.SaveBalances(ctx, q, merchantID, saved); err != nil {
		return err
	}
	return allowances.LogFolds(ctx, q, merchantID, now, folds)
}
