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
	"github.com/open-rails/openrails/internal/retention"
)

// foldBatch bounds the customers one fold transaction locks.
const foldBatch = 500

// AllowanceFoldDelay is how long after a window closes the fold job folds
// it: the syncs in flight at its end and the clock skew intake allows count.
// Usage reaching a window after its fold (a later capture of a request
// admitted in it, or a Consume folding at once) is billed but not counted.
const AllowanceFoldDelay = retention.UsageClockSkew + time.Minute

// AllowanceFoldLookback is how far back a merchant's first fold pass reads
// ended windows; one older still is folded by the customer's next Consume.
const AllowanceFoldLookback = 48 * time.Hour

// FoldAllowances folds the allowance windows of the context's merchant that
// ended after since (zero: AllowanceFoldLookback ago) and AllowanceFoldDelay
// before now, and records that instant as the merchant's mark
// (merchants.allowances_folded_through), the next pass's since. Every
// customer with one has its grants folded through that instant under its
// lock (allowances.Customer.Fold), foldBatch customers to a transaction: the
// work grows with the windows that closed, not with customers. A fold is
// once: a grant's stored window moves past the windows it burnt, and usage
// the store places before it is not counted again.
func (s *Service) FoldAllowances(ctx context.Context, since time.Time) error {
	through := s.now().Add(-AllowanceFoldDelay)
	if since.IsZero() || since.After(through) {
		since = through.Add(-AllowanceFoldLookback)
	}
	store := s.db.EventStore()
	if store == nil {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ended, err := store.AllowanceWindowsEnded(ctx, since, through)
	if err != nil {
		return err
	}
	customers := make([]uuid.UUID, len(ended))
	for i, c := range ended {
		customers[i] = c.UUID()
	}
	slices.SortFunc(customers, compareUUID)
	for batch := range slices.Chunk(customers, foldBatch) {
		if err := s.foldCustomers(ctx, mid.UUID(), batch, store, through); err != nil {
			return err
		}
	}
	return s.db.Gen(ctx).SetAllowancesFoldedThrough(ctx, gen.SetAllowancesFoldedThroughParams{MerchantID: mid.UUID(), FoldedThrough: through})
}

// foldCustomers folds customers' grants through at. The event store's usage
// is read first, from the grants as they stood then, so no lock is held
// across it; under their locks, taken at once, the grants are read again
// (they only move forward, so what was read covers them) with the
// customers' grants and tiers, once for all of them. The usage history the
// decision of what allowances with overage charge include walks is read
// before the locks too: their marks only move forward, so it covers them.
func (s *Service) foldCustomers(ctx context.Context, merchantID uuid.UUID, customers []uuid.UUID, store *eventstore.Store, at time.Time) error {
	q := s.db.Gen(ctx)
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return err
	}
	keys := allowances.BalancedKeys(defs)
	if len(keys) == 0 {
		return nil
	}
	before, err := allowances.LoadBalances(ctx, q, merchantID, customers)
	if err != nil {
		return err
	}
	uses, err := allowances.LoadUses(ctx, store, before, customers, keys, at)
	if err != nil {
		return err
	}
	history, err := s.includedHistory(ctx, q, merchantID, customers, s.now())
	if err != nil {
		return err
	}
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		s := s.WithDatabase(s.db.NewWithPgxTx(tx))
		q := gen.New(tx)
		if err := q.LockBalanceCustomers(ctx, gen.LockBalanceCustomersParams{MerchantID: merchantID, CustomerIds: customers}); err != nil {
			return err
		}
		// What allowances with overage charge include is decided through the
		// fold first, from the grants as they stood, over the usage history
		// read before the locks.
		if err := s.decideIncluded(ctx, q, merchantID, customers, s.now(), at, history); err != nil {
			return err
		}
		currencyTiers, err := s.CustomersQualifyingTiers(ctx, customers)
		if err != nil {
			return err
		}
		order, err := s.TierOrder(ctx)
		if err != nil {
			return err
		}
		tiers := make(map[uuid.UUID][]string, len(customers))
		for _, c := range customers {
			tiers[c] = []string{merchantconfig.DefaultTrustLevel}
			for _, set := range currencyTiers[c] {
				for _, tier := range set {
					if !slices.Contains(tiers[c], tier) {
						tiers[c] = append(tiers[c], tier)
					}
				}
			}
		}
		entitled, err := allowances.LoadEntitled(ctx, q, merchantID, at, customers, tiers)
		if err != nil {
			return err
		}
		var subscriptions map[uuid.UUID][]allowances.Subscription
		if allowances.SubscriptionAnchored(defs) {
			if subscriptions, err = allowances.LoadSubscriptions(ctx, q, merchantID, customers); err != nil {
				return err
			}
		}
		stored, err := allowances.LoadBalances(ctx, q, merchantID, customers)
		if err != nil {
			return err
		}
		var saved []allowances.Saved
		var folds []allowances.Folded
		for _, c := range customers {
			var held *allowances.Entitled
			if e, ok := entitled[c]; ok {
				held = &e
			}
			reader := allowances.Customer{Q: q, MerchantID: merchantID, CustomerID: c, Now: at, Tiers: tiers[c], CurrencyTiers: currencyTiers[c], TierOrder: order,
				Entitled: held, Subscriptions: subscriptions[c], Balances: stored[c], Uses: uses[c],
				Period: func(ctx context.Context, unit string, when time.Time) (time.Time, time.Time, error) {
					return s.PricingPeriod(ctx, q, merchantID, c, unit, when)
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
		return allowances.LogFolds(ctx, q, merchantID, at, folds)
	})
}
