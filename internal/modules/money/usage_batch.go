package money

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/money/balance"
)

// UsageAccount is one customer's balance in a currency that usage moved.
type UsageAccount struct {
	Customer uuid.UUID `json:"customer_id"`
	Currency string    `json:"currency"`
}

// KindUsageBalances checks balances whose pending usage is the event
// store's.
const KindUsageBalances = "openrails.usage_balances"

// UsageBalancesArgs are balances to check after the transaction that moved
// them: their alerts and next balance deadline, and for usage (Usage) the
// collection threshold. Pending usage is the event store's, so no commit
// reads it: the check runs once the transaction committed, and in this job
// when that fails or the transaction is a host's, retried while the store is
// out of reach.
type UsageBalancesArgs struct {
	MerchantID uuid.UUID      `json:"merchant_id"`
	Accounts   []UsageAccount `json:"accounts"`
	Usage      bool           `json:"usage,omitempty"`
	Expired    bool           `json:"expired,omitempty"`
}

func (UsageBalancesArgs) Kind() string { return KindUsageBalances }

func (UsageBalancesArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 25}
}

// checkAfterCommit queues a check of balances in q's transaction, pending
// usage read from the event store, which no commit reads: the
// usage_balances job, due balanceCheckDelay later, so a crash after the
// commit loses nothing. Once q's transaction has committed, a fast path runs
// the check in a transaction of its own and deletes the job; when it fails
// the job runs, and retries.
func checkAfterCommit(ctx context.Context, q *gen.Queries, args UsageBalancesArgs) error {
	if len(args.Accounts) == 0 {
		return nil
	}
	opts := args.InsertOpts()
	opts.ScheduledAt = time.Now().Add(balanceCheckDelay) //openrails:clock River schedules jobs by the wall clock
	var job int64
	switch res, err := db.InsertRiverJobWith(ctx, q, args, &opts); {
	case errors.Is(err, db.ErrNoRiverProducer):
	case err != nil:
		return err
	case res != nil && res.Job != nil:
		job = res.Job.ID
	}
	if root, ok := db.UsageLedgerOf(q).(*MoneyService); ok {
		db.AfterCommit(q, func(ctx context.Context) { root.checkNow(ctx, args, job) })
	}
	return nil
}

// balanceCheckDelay is how long a queued balance check waits for the fast
// path that normally does it.
const balanceCheckDelay = 10 * time.Second

// checkNowBudget bounds the fast path: a request it runs in never waits
// longer on an account a posting holds; the queued job checks instead.
const checkNowBudget = 2 * time.Second

// checkNow checks balances in a transaction of its own, within
// checkNowBudget, then deletes the queued job that would have; when the
// check fails the job stays.
func (s *MoneyService) checkNow(ctx context.Context, args UsageBalancesArgs, job int64) {
	ctx = merchant.WithID(ctx, billing.MerchantID(args.MerchantID))
	check, cancel := context.WithTimeout(ctx, checkNowBudget)
	defer cancel()
	err := s.db.MerchantTx(check, func(ctx context.Context, tx pgx.Tx) error {
		return s.CheckUsageBalances(ctx, s.db.NewWithPgxTx(tx), args)
	})
	if err != nil {
		if s.db.Log != nil {
			s.db.Log.WarnContext(ctx, "usage balances: the check after commit failed; its job retries it", "merchant_id", args.MerchantID, logx.Err(err))
		}
		return
	}
	if job == 0 {
		return
	}
	// A job a worker already took finishes its own check.
	_ = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error { return db.DeleteRiverJobWith(ctx, gen.New(tx), job) })
}

// ViewCapacities are many customers' capacities in one currency as views
// start from: GetAdmissionCapacity's for each, read without its writes or
// lock. A customer whose usage terms do not resolve is in failed alone.
func (s *MoneyService) ViewCapacities(ctx context.Context, q *gen.Queries, customers []uuid.UUID, currency string) (out map[uuid.UUID]AdmissionCapacity, failed map[uuid.UUID]error, err error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, nil, err
	}
	cur := normalizeCurrency(currency)
	balances, err := s.capacities(ctx, q, mid.UUID(), customers, cur, nil)
	if err != nil {
		return nil, nil, err
	}
	out, failed = make(map[uuid.UUID]AdmissionCapacity, len(balances)), map[uuid.UUID]error{}
	for c, capacity := range balances {
		if capacity, err = s.usageAdmissionCapacity(ctx, q, billing.CustomerID(c), cur, capacity); err != nil {
			failed[c] = err
			continue
		}
		out[c] = capacity
	}
	return out, failed, nil
}

// capacities reads the customers' standings and their pending usage (the
// event store's, for the accounts queued for posting or with usage awaiting
// delivery, counted from awaiting, in one read).
func (s *MoneyService) capacities(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, currency string,
	awaiting map[uuid.UUID][]eventstore.UsageEvent) (map[uuid.UUID]AdmissionCapacity, error) {
	out, queued, err := s.standings(ctx, q, merchantID, customers, currency)
	if err != nil {
		return nil, err
	}
	for _, c := range customers {
		if !slices.Contains(queued, c) && slices.ContainsFunc(awaiting[c], func(e eventstore.UsageEvent) bool { return e.Currency == currency }) {
			queued = append(queued, c)
		}
	}
	pending, err := s.pendingUsage(ctx, q, merchantID, currency, queued, awaiting)
	if err != nil {
		return nil, err
	}
	for c, p := range pending {
		capacity := out[c]
		capacity.Pending = p
		out[c] = capacity
	}
	return out, nil
}

// standings reads what PostgreSQL holds of the customers' capacities: their
// balances, owed, credit settings and accrual, all of Standing but pending
// usage; and which are queued for posting, the only ones with any.
func (s *MoneyService) standings(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, currency string) (map[uuid.UUID]AdmissionCapacity, []uuid.UUID, error) {
	rows, err := q.ListViewCapacities(ctx, gen.ListViewCapacitiesParams{MerchantID: merchantID, Currency: currency, CustomerIds: customers})
	if err != nil {
		return nil, nil, err
	}
	accrued, err := balance.Accrued(ctx, q, merchantID, currency, customers, s.now())
	if err != nil {
		return nil, nil, err
	}
	out := make(map[uuid.UUID]AdmissionCapacity, len(rows))
	var queued []uuid.UUID
	for _, r := range rows {
		out[r.CustomerID] = AdmissionCapacity{Balance: r.Balance, Accrued: accrued[r.CustomerID], BillingMode: r.BillingMode,
			CreditLimit: r.CreditLimitAmount, OutstandingOwed: r.OutstandingOwed}
		if r.Queued {
			queued = append(queued, r.CustomerID)
		}
	}
	return out, queued, nil
}

// FinishUsageActions checks the balances usage moved once the transaction
// has committed (CheckUsageBalances): their alerts, and whether what they owe
// and their pending usage reach the collection threshold.
func (s *MoneyService) FinishUsageActions(ctx context.Context, q *gen.Queries, changed []UsageAccount) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return checkAfterCommit(ctx, q, UsageBalancesArgs{MerchantID: mid.UUID(), Accounts: changed, Usage: true})
}

// CheckUsageBalances checks balances in txDB's transaction, pending usage
// read from the event store once per currency: each one's alerts and next
// balance deadline, and for usage the collection threshold, account by
// account in (customer, currency) order, the order every transaction locks
// money accounts in. With args.Usage only the accounts that can cross an
// alert are checked: a first usage opens a zero balance. Usage awaiting
// delivery counts from its envelopes.
func (s *MoneyService) CheckUsageBalances(ctx context.Context, txDB *db.DB, args UsageBalancesArgs) error {
	merchantID := args.MerchantID
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	svc, q := s.WithDatabase(txDB), txDB.Gen(ctx)
	accounts := slices.Clone(args.Accounts)
	slices.SortFunc(accounts, compareAccounts)
	accounts = slices.Compact(accounts)
	customers := make([]uuid.UUID, 0, len(accounts))
	for _, a := range accounts {
		customers = append(customers, a.Customer)
	}
	awaiting, err := awaitingUsage(ctx, q, merchantID, slices.Compact(customers))
	if err != nil {
		return err
	}
	byCurrency := map[string][]uuid.UUID{}
	for _, a := range accounts {
		byCurrency[a.Currency] = append(byCurrency[a.Currency], a.Customer)
	}
	balances := make(map[UsageAccount]AdmissionCapacity, len(accounts))
	alerted, billed := map[UsageAccount]bool{}, map[string]bool{}
	for currency, customers := range byCurrency {
		capacities, err := svc.capacities(ctx, q, merchantID, customers, currency, awaiting)
		if err != nil {
			return err
		}
		for _, c := range customers {
			balances[UsageAccount{Customer: c, Currency: currency}] = capacities[c]
		}
		armed := customers
		if args.Usage {
			if armed, err = q.ListUsageBalanceAccounts(ctx, gen.ListUsageBalanceAccountsParams{
				MerchantID: merchantID, Currency: currency, CustomerIds: customers,
			}); err != nil {
				return err
			}
			_, terms, err := svc.usageBillingConfig(ctx, currency)
			if err != nil {
				return err
			}
			billed[currency] = terms != nil
		}
		for _, c := range armed {
			alerted[UsageAccount{Customer: c, Currency: currency}] = true
		}
	}
	svc.known = make(map[UsageAccount]int64, len(balances))
	for a, b := range balances {
		svc.known[a] = b.Pending
	}
	for _, a := range accounts {
		if alerted[a] {
			if err := svc.applyBalanceAction(ctx, q, db.BalanceChange{MerchantID: merchantID, CustomerID: a.Customer, Currency: a.Currency, Expired: args.Expired}); err != nil {
				return err
			}
		}
		if b := balances[a]; billed[a.Currency] && b.Pending > 0 {
			if err := svc.requestUsageBilling(ctx, q, a.Customer, a.Currency, max(b.Pending-max(b.Balance, 0), 0)); err != nil {
				return err
			}
		}
	}
	return nil
}

// compareAccounts orders accounts by customer, then currency.
func compareAccounts(x, y UsageAccount) int {
	return cmp.Or(compareUUID(x.Customer, y.Customer), strings.Compare(x.Currency, y.Currency))
}
