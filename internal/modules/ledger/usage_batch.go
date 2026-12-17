package ledger

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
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
// commit loses nothing. Once q's transaction has committed, the replica
// that committed checks, workers or none, and deletes the job; when the check
// fails the job runs, and retries. A usage sync's accounts are handed to the
// replica's balance checks, which run after it answers; any other change's
// are checked before its caller goes on.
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
	root, ok := db.UsageLedgerOf(q).(*Service)
	switch {
	case !ok:
	case args.Usage && root.checks != nil:
		db.AfterCommit(q, func(context.Context) { root.checks.hand(args, job) })
	default:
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
func (s *Service) checkNow(ctx context.Context, args UsageBalancesArgs, job int64) {
	ctx = merchant.WithID(ctx, billing.MerchantID(args.MerchantID))
	check, cancel := context.WithTimeout(ctx, checkNowBudget)
	defer cancel()
	var err error
	if args.Usage {
		err = s.CheckUsageBalancesScreened(check, args)
	} else {
		err = s.db.MerchantTx(check, func(ctx context.Context, tx pgx.Tx) error {
			return s.CheckUsageBalances(ctx, s.db.NewWithPgxTx(tx), args)
		})
	}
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

// ViewStandings holds the PostgreSQL snapshot state for one currency's views
// before resolving pending usage from the event store outside the snapshot
// transaction.
type ViewStandings struct {
	merchant   uuid.UUID
	currency   string
	balances   map[uuid.UUID]AdmissionCapacity
	failed     map[uuid.UUID]error
	queued     []uuid.UUID
	fresh      map[uuid.UUID]*customerUsage
	positions  map[uuid.UUID][]gen.ListUsagePositionsRow
	postedGens map[uuid.UUID]uint64
	recorded   bool
}

// ReadViewStandings reads all PostgreSQL state for customers' views in one
// currency inside q's snapshot without calling ClickHouse. For queued accounts,
// fresh cached entries are cloned from viewPending inside the snapshot, and
// ListUsagePositions is preloaded inside the snapshot for every remaining
// account (including any currently fetching), so a posting committing between
// Phase 1 and Phase 2 can never pair pre-posting balance with post-posting
// usage_totals.
func (s *Service) ReadViewStandings(ctx context.Context, q *gen.Queries, customers []uuid.UUID, currency string) (*ViewStandings, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	merchantID := mid.UUID()
	cur := normalizeCurrency(currency)
	balances, queued, err := s.standings(ctx, q, merchantID, customers, cur)
	if err != nil {
		return nil, err
	}
	reads := s.newLineReads(merchantID, customers)
	out, failed := make(map[uuid.UUID]AdmissionCapacity, len(balances)), map[uuid.UUID]error{}
	for c, capacity := range balances {
		if capacity, err = s.admissionCapacity(ctx, q, reads, billing.CustomerID(c), cur, capacity); err != nil {
			failed[c] = err
			continue
		}
		out[c] = capacity
	}
	st := &ViewStandings{
		merchant: merchantID,
		currency: cur,
		balances: out,
		failed:   failed,
		queued:   queued,
	}
	if len(queued) > 0 {
		store := s.eventStore(q)
		if store == nil {
			recorded, err := q.EventStoreRecorded(ctx)
			if err != nil {
				return nil, err
			}
			st.recorded = recorded
		} else {
			cold := queued
			if s.views != nil {
				st.fresh, cold, st.postedGens = s.views.snapshotFresh(merchantID, cur, queued)
			}
			if len(cold) > 0 {
				since := usageOpenSince(s.now())
				rows, err := q.ListUsagePositions(ctx, gen.ListUsagePositionsParams{
					MerchantID:  merchantID,
					CustomerIds: cold,
					Currency:    cur,
					StartedFrom: since,
				})
				if err != nil {
					return nil, err
				}
				st.positions = make(map[uuid.UUID][]gen.ListUsagePositionsRow, len(cold))
				for _, c := range cold {
					st.positions[c] = nil
				}
				for _, r := range rows {
					st.positions[r.CustomerID] = append(st.positions[r.CustomerID], r)
				}
			}
		}
	}
	return st, nil
}

// ResolveViewPending resolves pending usage for st from viewPending and the
// event store, holding no PostgreSQL snapshot transaction. q is used only as
// a fallback for uncached immutable price versions (or if chargeSnap is nil).
func (s *Service) ResolveViewPending(ctx context.Context, q *gen.Queries, st *ViewStandings, chargeSnap *ChargeSnapshot) (map[uuid.UUID]AdmissionCapacity, map[uuid.UUID]error, error) {
	if st == nil {
		return nil, nil, nil
	}
	if len(st.queued) == 0 {
		return st.balances, st.failed, nil
	}
	if s.eventStore(q) == nil {
		if st.recorded {
			return nil, nil, eventstore.Required("usage not yet posted")
		}
		return st.balances, st.failed, nil
	}
	pending, err := s.viewPendingUsage(ctx, q, st.merchant, st.currency, st.queued, st.fresh, st.positions, st.postedGens, chargeSnap)
	if err != nil {
		return nil, nil, err
	}
	for c, p := range pending {
		if capacity, ok := st.balances[c]; ok {
			capacity.Pending = p
			st.balances[c] = capacity
		}
	}
	return st.balances, st.failed, nil
}

// ViewCapacities are many customers' capacities in one currency as views
// start from: GetAdmissionCapacity's for each, read without its writes or
// lock, pending usage as the replica knows it (viewPending). A customer
// whose usage terms do not resolve is in failed alone.
func (s *Service) ViewCapacities(ctx context.Context, q *gen.Queries, customers []uuid.UUID, currency string) (out map[uuid.UUID]AdmissionCapacity, failed map[uuid.UUID]error, err error) {
	st, err := s.ReadViewStandings(ctx, q, customers, currency)
	if err != nil {
		return nil, nil, err
	}
	return s.ResolveViewPending(ctx, q, st, nil)
}

// capacities reads the customers' standings and their pending usage (the
// event store's, for the accounts queued for posting, in one read).
func (s *Service) capacities(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, currency string) (map[uuid.UUID]AdmissionCapacity, error) {
	out, queued, err := s.standings(ctx, q, merchantID, customers, currency)
	if err != nil {
		return nil, err
	}
	pending, err := s.pendingUsage(ctx, q, merchantID, currency, queued)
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
func (s *Service) standings(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, currency string) (map[uuid.UUID]AdmissionCapacity, []uuid.UUID, error) {
	rows, err := q.ListViewCapacities(ctx, gen.ListViewCapacitiesParams{MerchantID: merchantID, Currency: currency, CustomerIds: customers})
	if err != nil {
		return nil, nil, err
	}
	accrued, err := Accrued(ctx, q, merchantID, currency, customers, s.now())
	if err != nil {
		return nil, nil, err
	}
	out := make(map[uuid.UUID]AdmissionCapacity, len(rows))
	var queued []uuid.UUID
	for _, r := range rows {
		out[r.CustomerID] = AdmissionCapacity{Balance: r.Balance, Overdraft: r.Overdraft, Accrued: accrued[r.CustomerID], BillingMode: r.BillingMode,
			CreditLimit: r.CreditLimit, OutstandingOwed: r.AmountDue}
		if r.Queued {
			queued = append(queued, r.CustomerID)
		}
	}
	return out, queued, nil
}

type currencyCheckScope struct {
	armed []uuid.UUID
	read  []uuid.UUID
	terms *models.UsageBillingCurrencyConfiguration
}

func normalizeUsageAccounts(accounts []UsageAccount) ([]UsageAccount, map[string][]uuid.UUID) {
	sorted := slices.Clone(accounts)
	slices.SortFunc(sorted, compareAccounts)
	sorted = slices.Compact(sorted)
	byCurrency := map[string][]uuid.UUID{}
	for _, a := range sorted {
		byCurrency[a.Currency] = append(byCurrency[a.Currency], a.Customer)
	}
	return sorted, byCurrency
}

func (s *Service) resolveCurrencyCheckScope(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID, usageOnly bool) (currencyCheckScope, error) {
	scope := currencyCheckScope{armed: customers, read: customers}
	if !usageOnly {
		return scope, nil
	}
	armed, err := q.ListUsageBalanceAccounts(ctx, gen.ListUsageBalanceAccountsParams{
		MerchantID: merchantID, Currency: currency, CustomerIds: customers,
	})
	if err != nil {
		return currencyCheckScope{}, err
	}
	_, terms, err := s.usageBillingConfig(ctx, currency)
	if err != nil {
		return currencyCheckScope{}, err
	}
	scope.armed = armed
	scope.terms = terms
	if terms != nil {
		scope.read = customers
	} else {
		scope.read = armed
	}
	return scope, nil
}

func (s *Service) applyUsageBalanceActions(
	ctx context.Context,
	txDB *db.DB,
	merchantID uuid.UUID,
	expired bool,
	accounts []UsageAccount,
	alertAccounts map[UsageAccount]bool,
	billingAccounts map[UsageAccount]bool,
	balances map[UsageAccount]AdmissionCapacity,
) error {
	svc, txQ := s.WithDatabase(txDB), txDB.Gen(ctx)
	svc.known = make(map[UsageAccount]int64, len(balances))
	for a, b := range balances {
		svc.known[a] = b.Pending
	}
	for _, a := range accounts {
		if alertAccounts[a] {
			if err := svc.applyBalanceAction(ctx, txQ, db.BalanceChange{
				MerchantID: merchantID,
				CustomerID: a.Customer,
				Currency:   a.Currency,
				Expired:    expired,
			}); err != nil {
				return err
			}
		}
		if b := balances[a]; billingAccounts[a] && b.Pending > 0 {
			if err := svc.requestUsageBilling(ctx, txQ, a.Customer, a.Currency, max(b.Pending-max(b.Balance, 0), 0)); err != nil {
				return err
			}
		}
	}
	return nil
}

// CheckUsageBalances checks balances in txDB's transaction, pending usage
// read from the event store once per currency: each one's alerts and next
// balance deadline, and for usage the collection threshold, account by
// account in (customer, currency) order, the order every transaction locks
// money accounts in. With args.Usage only the accounts that can cross an
// alert are checked: a first usage opens a zero balance.
func (s *Service) CheckUsageBalances(ctx context.Context, txDB *db.DB, args UsageBalancesArgs) error {
	merchantID := args.MerchantID
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	svc, q := s.WithDatabase(txDB), txDB.Gen(ctx)
	accounts, byCurrency := normalizeUsageAccounts(args.Accounts)
	balances := make(map[UsageAccount]AdmissionCapacity, len(accounts))
	alerted, billingAccounts := map[UsageAccount]bool{}, map[UsageAccount]bool{}
	for _, currency := range slices.Sorted(maps.Keys(byCurrency)) {
		customers := byCurrency[currency]
		scope, err := svc.resolveCurrencyCheckScope(ctx, q, merchantID, currency, customers, args.Usage)
		if err != nil {
			return err
		}
		// Only what can cross reads pending usage: armed alerts, and every
		// account of a currency billed for usage.
		if len(scope.read) == 0 {
			continue
		}
		capacities, err := svc.capacities(ctx, q, merchantID, scope.read, currency)
		if err != nil {
			return err
		}
		for _, c := range scope.read {
			a := UsageAccount{Customer: c, Currency: currency}
			balances[a] = capacities[c]
			if scope.terms != nil {
				billingAccounts[a] = true
			}
		}
		for _, c := range scope.armed {
			alerted[UsageAccount{Customer: c, Currency: currency}] = true
		}
	}
	return svc.applyUsageBalanceActions(ctx, txDB, merchantID, args.Expired, accounts, alerted, billingAccounts, balances)
}

// CheckUsageBalancesScreened checks usage-triggered balances in two stages so
// healthy accounts never hold a PostgreSQL write transaction or scan raw
// usage_events:
//
// Stage 1 runs outside MerchantTx using auto-commit queries and the
// pre-aggregated view tail (Store.UsagePeriodsForView) to screen out accounts
// that cannot cross an alert, re-arm an alert, schedule a balance deadline, or
// trigger usage billing.
//
// Stage 2 runs only for the surviving candidates: it re-reads exact pending
// usage via Store.UsagePeriods and then opens MerchantTx to apply alerts and
// usage billing in deterministic (customer, currency) order.
//
// Non-usage calls (args.Usage == false) fall through to the exact path inside
// MerchantTx unchanged.
func (s *Service) CheckUsageBalancesScreened(ctx context.Context, args UsageBalancesArgs) error {
	merchantID := args.MerchantID
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	if !args.Usage {
		return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return s.CheckUsageBalances(ctx, s.db.NewWithPgxTx(tx), args)
		})
	}
	accounts, byCurrency := normalizeUsageAccounts(args.Accounts)
	if len(accounts) == 0 {
		return nil
	}
	return s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := s.db.Gen(ctx)

		var notices models.BalanceNoticeConfiguration
		noticesLoaded := false
		alertCandidates := map[UsageAccount]bool{}
		billingCandidates := map[UsageAccount]bool{}

		for _, currency := range slices.Sorted(maps.Keys(byCurrency)) {
			customers := byCurrency[currency]
			scope, err := s.resolveCurrencyCheckScope(ctx, q, merchantID, currency, customers, true)
			if err != nil {
				return err
			}
			// Preserve zero-ClickHouse-read invariant when no account can alert
			// or trigger usage billing.
			if len(scope.read) == 0 {
				continue
			}
			caps, queued, err := s.standings(ctx, q, merchantID, scope.read, currency)
			if err != nil {
				return err
			}
			var forceVerify map[uuid.UUID]bool
			if len(queued) > 0 {
				var pending map[uuid.UUID]int64
				pending, forceVerify, err = s.pendingUsageForView(ctx, q, merchantID, currency, queued, len(queued) >= viewPendingMerchantWide)
				if err != nil {
					return err
				}
				for c, p := range pending {
					cap := caps[c]
					cap.Pending = p
					caps[c] = cap
				}
			}

			if len(scope.armed) > 0 {
				if !noticesLoaded {
					if notices, err = balanceNotices(ctx, s.db); err != nil {
						return err
					}
					noticesLoaded = true
				}
				alertRows, err := q.ListUsageBalanceAlertState(ctx, gen.ListUsageBalanceAlertStateParams{
					MerchantID: merchantID, Currency: currency, CustomerIds: scope.armed,
				})
				if err != nil {
					return err
				}
				alertByCustomer := make(map[uuid.UUID]gen.ListUsageBalanceAlertStateRow, len(alertRows))
				for _, r := range alertRows {
					alertByCustomer[r.CustomerID] = r
				}
				defaultLow := notices.LowAmounts[currency]
				for _, c := range scope.armed {
					if forceVerify[c] {
						alertCandidates[UsageAccount{Customer: c, Currency: currency}] = true
						continue
					}
					state, found := alertByCustomer[c]
					if needsAlertVerification(caps[c], state, found, defaultLow, args.Expired) {
						alertCandidates[UsageAccount{Customer: c, Currency: currency}] = true
					}
				}
			}

			if scope.terms != nil {
				var withPending []uuid.UUID
				for _, c := range customers {
					if forceVerify[c] {
						billingCandidates[UsageAccount{Customer: c, Currency: currency}] = true
						continue
					}
					if caps[c].Pending > 0 {
						withPending = append(withPending, c)
					}
				}
				if len(withPending) > 0 {
					recRows, err := q.ListCustomersReceivables(ctx, gen.ListCustomersReceivablesParams{
						MerchantID:  merchantID,
						CustomerIds: withPending,
						RowLimit:    int32(min(len(withPending)*len(catalog.Currencies()), math.MaxInt32)), // #nosec G115 -- clamped to int32
					})
					if err != nil {
						return err
					}
					recByCustomer := make(map[uuid.UUID]gen.BillingReceivable, len(withPending))
					for _, r := range recRows {
						if r.Currency == currency {
							recByCustomer[r.CustomerID] = r
						}
					}
					for _, c := range withPending {
						row, found := recByCustomer[c]
						if needsBillingVerification(caps[c], row, found, scope.terms) {
							billingCandidates[UsageAccount{Customer: c, Currency: currency}] = true
						}
					}
				}
			}
		}

		if len(alertCandidates) == 0 && len(billingCandidates) == 0 {
			return nil
		}

		// Stage 2: exact verification for candidates only. Re-read exact pending
		// usage from Store.UsagePeriods outside MerchantTx, then open MerchantTx
		// strictly for PostgreSQL writes in deterministic (customer, currency) order.
		var candidates []UsageAccount
		candByCurrency := map[string][]uuid.UUID{}
		for _, a := range accounts {
			if alertCandidates[a] || billingCandidates[a] {
				candidates = append(candidates, a)
				candByCurrency[a.Currency] = append(candByCurrency[a.Currency], a.Customer)
			}
		}
		exactBalances := make(map[UsageAccount]AdmissionCapacity, len(candidates))
		for _, currency := range slices.Sorted(maps.Keys(candByCurrency)) {
			candCustomers := candByCurrency[currency]
			caps, err := s.capacities(ctx, q, merchantID, candCustomers, currency)
			if err != nil {
				return err
			}
			for _, c := range candCustomers {
				exactBalances[UsageAccount{Customer: c, Currency: currency}] = caps[c]
			}
		}
		return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return s.applyUsageBalanceActions(ctx, s.db.NewWithPgxTx(tx), merchantID, args.Expired, candidates, alertCandidates, billingCandidates, exactBalances)
		})
	})
}

// needsAlertVerification reports whether an armed account screened in Stage 1
// must be checked exactly in Stage 2. It is conservative: every account that
// could fire an alert, re-arm an alert, schedule a balance deadline, or
// handle an expiry returns true (zero false negatives).
func needsAlertVerification(cap AdmissionCapacity, state gen.ListUsageBalanceAlertStateRow, found bool, defaultLow int64, expired bool) bool {
	if !found || expired || state.HasRunningCharge || state.HasExpiringGrant ||
		state.LowAlertedAt != nil || state.DepletedAlertedAt != nil {
		return true
	}
	lowLine := defaultLow
	if state.OwnLowAmount != "" {
		parsed, err := strconv.ParseInt(state.OwnLowAmount, 10, 64)
		if err != nil {
			return true
		}
		lowLine = parsed
	}
	available := models.MoneyBalance{
		Balance:   cap.Balance,
		Overdraft: cap.Overdraft,
		Pending:   cap.Pending,
		Accrued:   cap.Accrued,
	}.Available()
	// With no active running charge, running-charge overdraft is 0 and both
	// prepaid and arrears floors are bounded above by cap.OutstandingOwed, so
	// prepaid floors with zero overdraft never miss a crossing.
	floor, spendFloor := capacityFloors(false, 0, cap.OutstandingOwed, 0)
	if available <= floor {
		return true
	}
	return lowLine > 0 && available <= satAdd(spendFloor, lowLine)
}

// needsBillingVerification reports whether a usage-billed account with pending
// usage screened in Stage 1 must be checked exactly in Stage 2.
func needsBillingVerification(cap AdmissionCapacity, row gen.BillingReceivable, found bool, cur *models.UsageBillingCurrencyConfiguration) bool {
	if cur == nil || cap.Pending <= 0 {
		return false
	}
	if !found || row.UsageNextBillAt == nil {
		return true
	}
	terms := resolveUsageTerms(row, cur)
	uncovered := max(cap.Pending-max(cap.Balance, 0), 0)
	owed := addSat(max(row.AmountDue, cap.OutstandingOwed), uncovered)
	return owed > 0 && owed >= terms.threshold && owed >= terms.minimum
}

// compareAccounts orders accounts by customer, then currency.
func compareAccounts(x, y UsageAccount) int {
	return cmp.Or(compareUUID(x.Customer, y.Customer), strings.Compare(x.Currency, y.Currency))
}
