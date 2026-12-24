package ledger

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// UsageCollectibility reports whether a customer's default card can collect
// usage off-session in currency. The payment layer answers it.
type UsageCollectibility func(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, defaultCard *uuid.UUID) (bool, error)

// errNoUsageCollectibility refuses a judgment of collectibility on a service
// built without one: guessing "not collectible" would bill an arrears
// customer as prepaid.
var errNoUsageCollectibility = errors.New("ledger: this service was built without usage collectibility and cannot judge it")

// walletGrants binds the merchant's balances to the query handle on the
// service clock, its spends drawing the grants a posting's instant allows.
func (s *Service) walletGrants(q *gen.Queries, tenantID uuid.UUID) *Book {
	grants := NewBook(q, tenantID, s.now)
	grants.DrawLiveAt(s.grantsLiveAt())
	return grants
}

// balances binds the merchant's balances to the query handle on the service
// clock.
func (s *Service) balances(q *gen.Queries, tenantID uuid.UUID) *Book {
	return NewBook(q, tenantID, s.now)
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefInt(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

type Service struct {
	db               *db.DB
	clock            clockwork.Clock
	usageCollectible UsageCollectibility
	// consolidateDraft attaches aligned consolidated subscription renewal lines
	// and due postpaid commit shortfall true-up lines onto a usage draft right
	// before issuance.
	consolidateDraft DraftConsolidator
	// precomputeConsolidatedTax calculates a consolidated renewal's external
	// tax outside the close's transaction.
	precomputeConsolidatedTax ConsolidatedTaxPrecomputer
	// posting is set on the service a usage posting's ledger write runs on.
	posting *ledgerPosting
	// known is pending usage a batch already read, by account.
	known map[UsageAccount]int64
	// admission keeps usage holds and rate limits' counts (SetAdmission).
	admission *admissionstate.Store
	// checks runs usage syncs' balance checks on the replica (BalanceChecks).
	checks *balanceChecks
	// views is the replica's pending usage for views.
	views *viewPending
	// opened are the accounts this replica opened and queued for usage.
	opened *openedAccounts
}

// NewService is the ledger over database. collectible judges whether a
// customer's usage can be collected; nil only for a service that never
// judges it, which then fails any judgment.
func NewService(database *db.DB, collectible UsageCollectibility, clocks ...clockwork.Clock) *Service {
	s := &Service{db: database, clock: timeutil.FirstClock(clocks...), usageCollectible: collectible, opened: newOpenedAccounts()}
	s.views = newViewPending(s)
	return s
}

// WithDatabase derives a transaction-scoped service without losing host configuration.
func (s *Service) WithDatabase(database *db.DB) *Service {
	copy := *s
	copy.db = database
	return &copy
}

// SetAdmission is where usage holds and rate limits' counts are kept.
func (s *Service) SetAdmission(store *admissionstate.Store) { s.admission = store }

// Admission is where usage holds and rate limits' counts are kept.
func (s *Service) Admission() *admissionstate.Store { return s.admission }

func (s *Service) Clock() clockwork.Clock {
	return s.clock
}

func (s *Service) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

// ErrCustomerRequired is returned when a ledger operation cannot resolve a
// customer: customer_id comes from the caller and is never synthesized.
var ErrCustomerRequired = errors.New("customer_id required")

// resolveCustomer returns the explicit customer, else the invoker parsed as a
// customer UUID (the self-hosted personal case), else ErrCustomerRequired. The
// invoker is kept for attribution and is not the financial customer.
func resolveCustomer(customer *billing.CustomerID, invokerID string) (billing.CustomerID, error) {
	if customer != nil && !customer.IsZero() {
		return *customer, nil
	}
	resolved, _ := billing.ParseCustomerID(invokerID)
	if resolved.IsZero() {
		return billing.CustomerID{}, ErrCustomerRequired
	}
	return resolved, nil
}

// GetBalanceForCustomer reads a balance scoped explicitly by customer, e.g. a team
// customer rather than the invoker's own. No invoker is needed.
func (s *Service) GetBalanceForCustomer(ctx context.Context, customer billing.CustomerID, currency string) (*models.MoneyBalance, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("ledger service not initialized")
	}
	cur := normalizeCurrency(currency)
	if err := moneyutil.ValidateBalanceCurrency(cur); err != nil {
		return nil, err
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	tenantID := tid.UUID()
	customerID := customer.UUID()
	// A read without the lock, in one snapshot (a posting between the balance
	// and the pending usage would count its usage in neither); writers read
	// again under the lock.
	var out *models.MoneyBalance
	err = s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		out, err = s.WithDatabase(s.db.NewWithPgxTx(tx)).deriveBalance(ctx, gen.New(tx), tenantID, customerID, cur)
		return err
	})
	return out, err
}

// GetWalletBalance is GetBalanceForCustomer with what the customer's credit
// allowances in currency hold beside the balance (allowanceCredit), read in
// the same snapshot: a staff or host read counts the credit owed as held and
// an ended window's credit beyond its usage as gone, and a grant issued while
// it reads is counted once, as owed or in the balance.
func (s *Service) GetWalletBalance(ctx context.Context, customer billing.CustomerID, currency string, now time.Time) (*models.MoneyBalance, int64, error) {
	if s == nil || s.db == nil {
		return nil, 0, fmt.Errorf("ledger service not initialized")
	}
	cur := normalizeCurrency(currency)
	if err := moneyutil.ValidateBalanceCurrency(cur); err != nil {
		return nil, 0, err
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, 0, err
	}
	var out *models.MoneyBalance
	var credit map[uuid.UUID]windowCredit
	err = s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		svc, q := s.WithDatabase(s.db.NewWithPgxTx(tx)), gen.New(tx)
		if out, err = svc.deriveBalance(ctx, q, tid.UUID(), customer.UUID(), cur); err != nil {
			return err
		}
		credit, err = svc.allowanceCredit(ctx, q, tid.UUID(), []uuid.UUID{customer.UUID()}, cur, now.UTC().Truncate(time.Microsecond))
		return err
	})
	return out, credit[customer.UUID()].held(), err
}

// AdmissionCapacity is the affordability snapshot consumed by the SQL
// service-admit gate.
type AdmissionCapacity struct {
	// Balance is the account's balance; Overdraft what a unit's usage took
	// beyond its grants; Pending is usage not yet posted, priced from the
	// event store's totals; Accrued is running charges' accrual since their
	// last posting.
	Balance, Overdraft, Pending, Accrued int64
	BillingMode                          string
	// CreditLimit is the arrears credit line once usageAdmissionCapacity
	// resolved it: the customer's own, else the merchant's per-currency
	// usage_billing default.
	CreditLimit int64
	// OutstandingOwed is what the customer owes (its receivable's
	// amount_due), read in the same lookup. The credit line caps debt, so the
	// line still available is CreditLimit - this.
	OutstandingOwed int64
}

// Unposted is what the balance has not taken: pending usage and accrual.
func (c AdmissionCapacity) Unposted() int64 { return satAdd(c.Pending, c.Accrued) }

// CreditLine is what is left of an arrears account's credit line; none
// prepaid.
func (c AdmissionCapacity) CreditLine() int64 {
	if c.BillingMode != BillingModeArrears {
		return 0
	}
	return max(c.CreditLimit-c.OutstandingOwed, 0)
}

// Standing is what the customer may spend before its pending usage: the
// balance less its overdraft and the credit line less what it owes
// (prepaid; the credit line has it already) and its running charges' accrual.
// It is PostgreSQL's alone and moves only with a posting, payment or grant;
// admission takes pending usage off it.
func (c AdmissionCapacity) Standing() int64 {
	s := satAdd(satSub(satSub(c.Balance, c.Overdraft), c.Accrued), c.CreditLine())
	if c.BillingMode != BillingModeArrears {
		s = satSub(s, c.OutstandingOwed)
	}
	return s
}

func admissionCapacityFromRow(row gen.GetAdmissionCapacityRow, pending, accrued int64) AdmissionCapacity {
	return AdmissionCapacity{
		Balance:         row.Balance,
		Overdraft:       row.Overdraft,
		Pending:         pending,
		Accrued:         accrued,
		BillingMode:     row.BillingMode,
		CreditLimit:     row.CreditLimit,
		OutstandingOwed: row.AmountDue,
	}
}

// ListWalletTransactions lists a customer's wallet transactions in one currency,
// newest first.
func (s *Service) ListWalletTransactions(ctx context.Context, customer billing.CustomerID, params billing.CreditTransactionListParams) (billing.ListPage[billing.CreditTransaction], error) {
	var page billing.ListPage[billing.CreditTransaction]
	if s == nil || s.db == nil {
		return page, fmt.Errorf("ledger service not initialized")
	}
	reg, err := merchantconfig.NewStore(s.db).Registry(ctx)
	if err != nil {
		return page, err
	}
	if params.IDs != nil {
		tid, err := merchant.Require(ctx)
		if err != nil {
			return page, err
		}
		rows, err := s.db.Gen(ctx).ListWalletTransactionsByIDs(ctx, gen.ListWalletTransactionsByIDsParams{MerchantID: tid.UUID(), CustomerID: customer.UUID(), Ids: uuidutil.Of(params.IDs)})
		if err != nil {
			return page, err
		}
		for _, r := range rows {
			t, err := walletTransactionFrom(reg, r)
			if err != nil {
				return page, err
			}
			page.Items = append(page.Items, t)
		}
		return page, nil
	}
	cur := normalizeCurrency(string(params.Currency))
	if err := moneyutil.ValidateBalanceCurrency(cur); err != nil {
		return page, err
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return page, err
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return page, err
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return page, err
	}
	rows, err := s.db.Gen(ctx).ListWalletTransactionsByCustomer(ctx, gen.ListWalletTransactionsByCustomerParams{
		MerchantID: tid.UUID(), CustomerID: customer.UUID(), Currency: cur,
		AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit),
	})
	if err != nil {
		return page, err
	}
	items := make([]billing.CreditTransaction, 0, len(rows))
	for _, r := range rows {
		t, err := walletTransactionFrom(reg, r)
		if err != nil {
			return page, err
		}
		items = append(items, t)
	}
	return pagination.Cut(items, limit, func(t billing.CreditTransaction) any {
		return pagination.TimeID{At: t.CreatedAt, ID: t.ID.UUID()}
	}), nil
}

type DepositParams struct {
	// CustomerID owns the deposited balance; nil means the invoker's own UUID.
	// A non-UUID Invoker without CustomerID is refused.
	CustomerID  *billing.CustomerID
	Invoker     string
	Currency    string
	Amount      int64
	Source      string
	SourceID    *string    // natural-key string (uuidv7 pk + UNIQUE natural key), not a derived uuid
	ExpiresAt   *time.Time // nil is permanent; expiry is an immutable operation term
	Description *string
	// Funding is where the amount came from; zero is a grant, and a replay
	// that leaves it zero matches whatever the grant recorded.
	Funding FundingSource
	// Priority orders spending, lowest first; nil takes the default for the
	// funding (a free grant's before a paid one's), and a replay that leaves
	// it nil matches whatever the grant recorded.
	Priority *int
	// Optional applicability scopes (nil/empty means unrestricted on that axis).
	ApplicableProductIDs []uuid.UUID
	ApplicableMeterKeys  []string
	ApplicableOrigins    []billing.InvoiceOrigin
	// Internal fulfillment terms: duration is anchored to the first grant, including on replay.
	expiryHours int
}

func (p DepositParams) funding() FundingSource {
	if p.Funding == "" {
		return Grant
	}
	return p.Funding
}

func (s *Service) Deposit(ctx context.Context, params DepositParams) (*models.MoneyTransaction, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("ledger service not initialized")
	}
	if params.Amount <= 0 {
		return nil, fmt.Errorf("amount must be positive")
	}

	var trx *models.MoneyTransaction
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := countDepositUnits(ctx, gen.New(tx), params); err != nil {
			return err
		}
		var terr error
		trx, terr = s.DepositTx(ctx, s.db.NewWithPgxTx(tx), params)
		return terr
	})
	if err != nil {
		return nil, err
	}
	return trx, nil
}

// DepositItemError is a batch deposit refused at Index; the batch wrote
// nothing.
type DepositItemError struct {
	Index int
	Err   error
}

func (e *DepositItemError) Error() string { return fmt.Sprintf("item %d: %v", e.Index, e.Err) }
func (e *DepositItemError) Unwrap() error { return e.Err }

// DepositBatch records deposits all or none in one transaction, answering
// them in order. Balances lock in (customer, currency) order, so concurrent
// batches never deadlock.
func (s *Service) DepositBatch(ctx context.Context, items []DepositParams) ([]*models.MoneyTransaction, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("ledger service not initialized")
	}
	order := make([]int, len(items))
	for i, item := range items {
		if item.Amount <= 0 {
			return nil, &DepositItemError{Index: i, Err: fmt.Errorf("amount must be positive")}
		}
		order[i] = i
	}
	lockKey := func(i int) string {
		customer := ""
		if items[i].CustomerID != nil {
			customer = items[i].CustomerID.String()
		}
		return customer + "\x00" + normalizeCurrency(items[i].Currency)
	}
	sort.SliceStable(order, func(a, b int) bool { return lockKey(order[a]) < lockKey(order[b]) })
	out := make([]*models.MoneyTransaction, len(items))
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := countDepositUnits(ctx, gen.New(tx), items...); err != nil {
			return err
		}
		d := s.db.NewWithPgxTx(tx)
		for _, i := range order {
			trx, err := s.DepositTx(ctx, d, items[i])
			if err != nil {
				return &DepositItemError{Index: i, Err: err}
			}
			out[i] = trx
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// countDepositUnits counts the merchant's units the deposits are in before
// any customer is locked: a first use takes the units lock first, so two
// batches never wait on each other's locks in opposite orders.
func countDepositUnits(ctx context.Context, q *gen.Queries, items ...DepositParams) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	codes := make([]string, 0, len(items))
	for _, item := range items {
		codes = append(codes, normalizeCurrency(item.Currency))
	}
	book := NewBook(q, mid.UUID(), nil)
	for _, code := range codes {
		if _, err := book.UnitScale(ctx, code); err != nil {
			return err
		}
	}
	return nil
}

// ensureCustomer upserts the billing.customers row for a payable customer id
// so the money-write FKs hold on a customer's first money operation
// (deposit/hold/usage). ON CONFLICT DO NOTHING.
func ensureCustomer(ctx context.Context, q *gen.Queries, tenantID, tsid uuid.UUID) error {
	if tsid == uuid.Nil {
		return nil
	}
	if tenantID == uuid.Nil {
		tid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		tenantID = tid.UUID()
	}
	return db.EnsureCustomerRowQ(ctx, q, tenantID, tsid)
}

// DepositTx records a money-in as a wallet grant with its deposit inside the
// caller's transaction. Idempotent on (merchant, customer, source_id) via the
// grant lookup. Runs under the customers-row lock so deposits serialize per
// customer.
func (s *Service) DepositTx(ctx context.Context, d *db.DB, params DepositParams) (*models.MoneyTransaction, error) {
	q := d.Gen(ctx)
	now := s.now()
	expiresAt, err := params.expiryAt(now)
	if err != nil {
		return nil, err
	}
	cur := normalizeCurrency(params.Currency)
	if err := moneyutil.ValidateBalanceCurrency(cur); err != nil {
		return nil, err
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	tenantID := tid.UUID()
	customer, err := resolveCustomer(params.CustomerID, params.Invoker)
	if err != nil {
		return nil, err
	}
	customerID := customer.UUID()
	scope := CanonicalizeGrantScope(GrantScope{
		ProductIDs: params.ApplicableProductIDs,
		MeterKeys:  params.ApplicableMeterKeys,
		Origins:    params.ApplicableOrigins,
	})
	if err := ValidateGrantScope(scope); err != nil {
		return nil, err
	}
	bal, err := s.lockAccount(ctx, q, customer, cur)
	if err != nil {
		return nil, err
	}
	// Idempotency: (merchant, customer, source_id) is the deposit key. A wallet grant
	// already carrying this source_id means the deposit happened — return it.
	if params.SourceID != nil && strings.TrimSpace(*params.SourceID) != "" {
		existing, gerr := q.GetWalletGrantBySourceID(ctx, gen.GetWalletGrantBySourceIDParams{
			MerchantID: tenantID, CustomerID: customerID, SourceID: *params.SourceID,
		})
		if gerr == nil {
			if existing.Amount != params.Amount {
				return nil, &IdempotencyConflict{
					Operation: string(OpDeposit), Source: params.Source, SourceID: *params.SourceID,
					Field: "amount", Committed: existing.Amount, Retried: params.Amount,
				}
			}
			if existing.Currency != cur {
				return nil, &IdempotencyConflict{Operation: string(OpDeposit), Source: params.Source, SourceID: *params.SourceID,
					Field: "currency", Committed: existing.Currency, Retried: cur}
			}
			retryExpiry, err := params.expiryAt(existing.EffectiveAt)
			if err != nil {
				return nil, err
			}
			if !sameDepositExpiry(existing.ExpiresAt, retryExpiry) {
				return nil, &IdempotencyConflict{Operation: string(OpDeposit), Source: params.Source, SourceID: *params.SourceID,
					Field: "expires_at", Committed: existing.ExpiresAt, Retried: retryExpiry}
			}
			if params.Funding != "" && existing.FundingSource != string(params.Funding) {
				return nil, &IdempotencyConflict{Operation: string(OpDeposit), Source: params.Source, SourceID: *params.SourceID,
					Field: "funding_source", Committed: existing.FundingSource, Retried: string(params.Funding)}
			}
			if params.Priority != nil && int(existing.Priority) != *params.Priority {
				return nil, &IdempotencyConflict{Operation: string(OpDeposit), Source: params.Source, SourceID: *params.SourceID,
					Field: "priority", Committed: existing.Priority, Retried: *params.Priority}
			}
			existingScope := grantScopeFromColumns(existing.ApplicableProductIds, existing.ApplicableMeterKeys, existing.ApplicableOrigins)
			if !slices.Equal(existingScope.ProductIDs, scope.ProductIDs) {
				return nil, &IdempotencyConflict{Operation: string(OpDeposit), Source: params.Source, SourceID: *params.SourceID,
					Field: "applicable_product_ids", Committed: existingScope.ProductIDs, Retried: scope.ProductIDs}
			}
			if !slices.Equal(existingScope.MeterKeys, scope.MeterKeys) {
				return nil, &IdempotencyConflict{Operation: string(OpDeposit), Source: params.Source, SourceID: *params.SourceID,
					Field: "applicable_meter_keys", Committed: existingScope.MeterKeys, Retried: scope.MeterKeys}
			}
			if !slices.Equal(existingScope.Origins, scope.Origins) {
				return nil, &IdempotencyConflict{Operation: string(OpDeposit), Source: params.Source, SourceID: *params.SourceID,
					Field: "applicable_origins", Committed: existingScope.Origins, Retried: scope.Origins}
			}
			replayed := walletGrantTxn(existing)
			replayed.Replayed = true
			return replayed, nil
		}
		if !errors.Is(gerr, pgx.ErrNoRows) {
			return nil, gerr
		}
	}
	if expiresAt != nil && !expiresAt.After(now) {
		return nil, apperr.Invalidf("expires_at must be after now").WithParam("expires_at")
	}
	// A replay does not add balance, so only a new deposit needs the overflow guard.
	if bal.Balance > math.MaxInt64-params.Amount {
		return nil, apperr.Invalidf("amount would overflow the balance").WithParam("amount")
	}

	funding := params.funding()
	if !funding.Valid() || funding == Recurring {
		return nil, fmt.Errorf("a deposit is a grant, a promotion, an import or a purchase at face")
	}
	invoker := params.Invoker
	if invoker == "" {
		invoker = customerID.String() // the customer funded its own balance
	}
	issue := Issue{
		Customer: customerID, Currency: cur, Amount: params.Amount, Funding: funding, Priority: params.Priority,
		Source: params.Source, SourceID: derefStr(params.SourceID), Invoker: invoker,
		Description: params.Description, EffectiveAt: now, ExpiresAt: expiresAt,
		ApplicableProductIDs: scope.ProductIDs, ApplicableMeterKeys: scope.MeterKeys, ApplicableOrigins: scope.Origins,
	}
	if funding.Paid() {
		issue.PaidAmount, issue.PaidCurrency = params.Amount, &cur
	}
	grant, err := s.walletGrants(q, tenantID).Issue(ctx, issue)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "22003" {
			return nil, apperr.Invalidf("amount exceeds what a balance can hold").WithParam("amount")
		}
		return nil, err
	}
	return walletGrantTxn(grant), nil
}

func (p DepositParams) expiryAt(start time.Time) (*time.Time, error) {
	expiry := p.ExpiresAt
	if p.expiryHours > 0 {
		if expiry != nil || int64(p.expiryHours) > math.MaxInt64/int64(time.Hour) {
			return nil, fmt.Errorf("invalid relative deposit expiry")
		}
		t := start.Add(time.Duration(p.expiryHours) * time.Hour)
		expiry = &t
	}
	if expiry == nil {
		return nil, nil
	}
	t := expiry.UTC().Truncate(time.Microsecond)
	return &t, nil
}

func sameDepositExpiry(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// walletGrantTxn is the public MoneyTransaction of a deposit: its grant.
func walletGrantTxn(grant gen.BillingCreditGrant) *models.MoneyTransaction {
	return &models.MoneyTransaction{
		ID:              grant.ID,
		MerchantID:      grant.MerchantID,
		CustomerID:      grant.CustomerID,
		Currency:        grant.Currency,
		Invoker:         grant.Invoker,
		Amount:          grant.Amount,
		TransactionType: "deposit",
		Status:          "posted",
		Source:          grant.Source,
		SourceID:        grant.SourceID,
		ExpiresAt:       grant.ExpiresAt,
		Description:     grant.Description,
		CreatedAt:       grant.CreatedAt,
		UpdatedAt:       grant.CreatedAt,
	}
}

// lockBalance is the per-customer spend mutex: it ensures the customers row
// exists, FOR UPDATE-locks it, and returns the balance read under the lock.
// Every spend, deposit and expiry path calls it first, so mutations on one
// customer never interleave (no overdraft).
func (s *Service) lockBalance(ctx context.Context, q *gen.Queries, customer billing.CustomerID, invokerID, currency string) (*models.MoneyBalance, error) {
	tenantID, err := lockCustomer(ctx, q, customer)
	if err != nil {
		return nil, err
	}
	return s.deriveBalance(ctx, q, tenantID, customer.UUID(), normalizeCurrency(currency))
}

// lockAccount is lockBalance for a write that moves the balance by what it
// holds, never by what is pending (a deposit, a withdrawal, a stop): the lock
// and the account balance, without pending usage, so it needs no event store.
func (s *Service) lockAccount(ctx context.Context, q *gen.Queries, customer billing.CustomerID, currency string) (*models.MoneyBalance, error) {
	tenantID, err := lockCustomer(ctx, q, customer)
	if err != nil {
		return nil, err
	}
	cur := normalizeCurrency(currency)
	out := &models.MoneyBalance{MerchantID: tenantID, CustomerID: customer.UUID(), Currency: cur, AsOf: s.now()}
	row, found, err := s.balances(q, tenantID).Get(ctx, customer.UUID(), cur)
	if err != nil || !found {
		return out, err
	}
	out.Balance = row.Balance
	return out, nil
}

// lockCustomer ensures the customer's row and FOR UPDATE-locks it.
func lockCustomer(ctx context.Context, q *gen.Queries, customer billing.CustomerID) (uuid.UUID, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	if err := ensureCustomer(ctx, q, tid.UUID(), customer.UUID()); err != nil {
		return uuid.Nil, err
	}
	_, err = q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: customer.UUID(), MerchantID: tid.UUID()})
	return tid.UUID(), err
}

// deriveBalance reads a balance: the customer's account balance, its pending
// usage and what its running charges accrued, all in PostgreSQL. A posting
// reads the accrual as of the instant it posts through.
//
// Pending usage is read before the balance: outside a lock or a snapshot, a
// posting that commits between the two then counts its usage twice, never
// in neither.
func (s *Service) deriveBalance(ctx context.Context, q *gen.Queries, tenantID, customerID uuid.UUID, cur string) (*models.MoneyBalance, error) {
	now := s.now()
	unposted, err := ReadUnposted(ctx, q, s, tenantID, customerID, cur, now, s.accruedAsOf())
	if err != nil {
		return nil, err
	}
	// A balance read never opens a wallet: none is a zero balance, its
	// unposted usage pending all the same.
	row, found, err := s.balances(q, tenantID).Get(ctx, customerID, cur)
	if err != nil {
		return nil, err
	}
	out := &models.MoneyBalance{MerchantID: tenantID, CustomerID: customerID, Currency: cur, AsOf: now,
		Pending: unposted.Pending, Accrued: unposted.Accrued}
	if found {
		out.Balance = row.Balance
		out.Overdraft = row.Overdraft
	}
	return out, nil
}

// spendable is what a spend may take of bal before any credit line. A
// posting takes in time order: the usage it posts is pending, and usage
// after it is not ahead of it.
func (s *Service) spendable(bal *models.MoneyBalance) int64 {
	if s.posting != nil {
		return satSub(bal.Balance, bal.Accrued)
	}
	return bal.Available()
}
