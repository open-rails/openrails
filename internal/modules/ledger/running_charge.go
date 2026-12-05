package ledger

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// A running charge is (customer, currency, rate per hour, started_at) until it
// is stopped. Nothing is written while it runs, and a stop only records its
// instant: a balance read deducts what it has accrued, and it reaches the
// balance in the usage postings (running_charge_posting.go). Its start queues
// its customer for the posting at its period's end. The customer row is the money lock:
// start, stop and every posting hold it.

const (
	// runningChargeClockSkew is how far ahead of the clock a host's instant
	// may be: the host and OpenRails keep two clocks.
	runningChargeClockSkew    = 60 * time.Second
	runningChargeMaxTextBytes = 255
)

// ErrRunningChargeNotFound: no charge was started under the reference.
var ErrRunningChargeNotFound = apperr.New(http.StatusNotFound, billing.CodeRunningChargeNotFound, "no running charge was started under this reference")

func runningChargeInvalid(param, format string, args ...any) error {
	return apperr.Invalidf(format, args...).WithParam(param)
}

// runningChargeTermsChanged refuses a start or stop that repeats a reference
// with another term.
func runningChargeTermsChanged(reference, field string, committed, retried any) error {
	return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused,
		fmt.Sprintf("running charge %q repeated with %s=%v, committed with %v", reference, field, retried, committed)).WithParam(field)
}

// instant is a host or clock instant as PostgreSQL stores it.
func instant(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// instantLayout writes an instant to the microsecond, in keys.
const instantLayout = "2006-01-02T15:04:05.000000Z"

type parsedRunningChargeStart struct {
	ratePerHour     int64
	minimumAmount   int64
	overdraftAmount int64
	startedAt       time.Time
}

// validateRunningChargeStart refuses malformed terms and answers the parsed
// native amounts and start instant. A reference is exact text that survives
// JSON, a URL path segment and PostgreSQL unchanged.
func validateRunningChargeStart(reg currency.Registry, in billing.StartRunningChargeParams, now time.Time) (parsedRunningChargeStart, error) {
	var parsed parsedRunningChargeStart
	if strings.TrimSpace(in.Reference) == "" || strings.TrimSpace(in.Reference) != in.Reference || in.Reference == "." || in.Reference == ".." {
		return parsed, runningChargeInvalid("reference", "reference required in canonical form")
	}
	if len(in.Reference) > runningChargeMaxTextBytes || !utf8.ValidString(in.Reference) || strings.ContainsRune(in.Reference, 0) {
		return parsed, runningChargeInvalid("reference", "reference must be at most %d bytes of UTF-8", runningChargeMaxTextBytes)
	}
	if in.CustomerID.IsZero() {
		return parsed, runningChargeInvalid("customer_id", "customer_id required")
	}
	code := string(in.Currency)
	rate, err := moneyutil.ParseWireIn(reg, code, in.RatePerHour)
	if err != nil {
		return parsed, runningChargeInvalid("rate_per_hour", "rate_per_hour: %v", err)
	}
	if rate <= 0 || rate > billing.MaxRunningChargeRatePerHour {
		return parsed, runningChargeInvalid("rate_per_hour", "rate_per_hour must be positive and at most %s", moneyutil.FormatWireIn(reg, billing.MaxRunningChargeRatePerHour, code))
	}
	parsed.ratePerHour = rate
	if in.MinimumAmount != "" {
		minAmt, err := moneyutil.ParseWireIn(reg, code, in.MinimumAmount)
		if err != nil {
			return parsed, runningChargeInvalid("minimum_amount", "minimum_amount: %v", err)
		}
		if minAmt < 0 {
			return parsed, runningChargeInvalid("minimum_amount", "minimum_amount must be nonnegative")
		}
		parsed.minimumAmount = minAmt
	}
	if in.OverdraftAmount != "" {
		overdraft, err := moneyutil.ParseWireIn(reg, code, in.OverdraftAmount)
		if err != nil {
			return parsed, runningChargeInvalid("overdraft_amount", "overdraft_amount: %v", err)
		}
		if overdraft < 0 {
			return parsed, runningChargeInvalid("overdraft_amount", "overdraft_amount must be nonnegative")
		}
		parsed.overdraftAmount = overdraft
	}
	if len(in.Resource) > runningChargeMaxTextBytes || !utf8.ValidString(in.Resource) || strings.ContainsRune(in.Resource, 0) {
		return parsed, runningChargeInvalid("resource", "resource must be at most %d bytes of UTF-8", runningChargeMaxTextBytes)
	}
	if in.StartedAt == nil {
		parsed.startedAt = now
		return parsed, nil
	}
	startedAt := instant(*in.StartedAt)
	if startedAt.After(now.Add(runningChargeClockSkew)) || startedAt.Before(now.Add(-retention.UsageIngestWindow)) {
		return parsed, runningChargeInvalid("started_at", "started_at must be within the last %d days and at most %d seconds ahead",
			int(retention.UsageIngestWindow/retention.Day), int(runningChargeClockSkew/time.Second))
	}
	parsed.startedAt = startedAt
	return parsed, nil
}

// StartRunningChargeInTx starts a charge, or answers the one its reference
// names, through the transaction-scoped DB db.BindMerchantTx returned. started
// is false for a charge that already existed. It never commits or rolls back
// the caller's transaction; a refusal writes nothing.
func (s *Service) StartRunningChargeInTx(ctx context.Context, txDB *db.DB, in billing.StartRunningChargeParams) (charge *billing.RunningCharge, started bool, err error) {
	if s == nil || txDB == nil {
		return nil, false, fmt.Errorf("running charge requires a bound transaction")
	}
	in.Currency = catalog.Currency(normalizeCurrency(string(in.Currency)))
	registry, err := merchantconfig.NewStore(txDB).Registry(ctx)
	if err != nil {
		return nil, false, err
	}
	if err := chargeCurrency(registry, "currency", string(in.Currency)); err != nil {
		return nil, false, err
	}
	txSvc := s.WithDatabase(txDB)
	now := txSvc.now()
	parsed, err := validateRunningChargeStart(registry, in, now)
	if err != nil {
		return nil, false, err
	}
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	q := txDB.Gen(ctx)
	customer := billing.CustomerID(in.CustomerID)
	bal, err := txSvc.lockBalance(ctx, q, customer, customer.UUID().String(), string(in.Currency))
	if err != nil {
		return nil, false, err
	}
	// Read before the balance moves (postUsageTx).
	_, periodEnd, err := txSvc.PricingPeriod(ctx, q, merchantID.UUID(), customer.UUID(), string(in.Currency), parsed.startedAt)
	if err != nil {
		return nil, false, err
	}
	byReference := gen.GetRunningChargeByReferenceParams{MerchantID: merchantID.UUID(), Reference: in.Reference}
	existing, err := q.GetRunningChargeByReference(ctx, byReference)
	if err == nil {
		return replayRunningChargeStart(registry, existing, in, parsed, now)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}
	running, err := q.ListRunningChargesByCustomer(ctx, gen.ListRunningChargesByCustomerParams{
		MerchantID: merchantID.UUID(), CustomerID: customer.UUID(), Currency: string(in.Currency),
	})
	if err != nil {
		return nil, false, err
	}
	if parsed.minimumAmount > 0 {
		lines := runningLines(running)
		lines.overdraft = min(lines.overdraft, parsed.overdraftAmount)
		if len(running) == 0 {
			lines.overdraft = parsed.overdraftAmount
		}
		floor, _, err := txSvc.capacityFloor(ctx, q, merchantID.UUID(), customer.UUID(), string(in.Currency), lines.overdraft)
		if err != nil {
			return nil, false, err
		}
		if satSub(bal.Available(), floor) < parsed.minimumAmount {
			return nil, false, ErrInsufficientCredits
		}
	}
	// A customer never funded has no balance yet; postings draw it.
	if err := s.balances(q, merchantID.UUID()).Ensure(ctx, customer.UUID(), string(in.Currency)); err != nil {
		return nil, false, err
	}
	var resource *string
	if in.Resource != "" {
		resource = &in.Resource
	}
	row, err := q.InsertRunningCharge(ctx, gen.InsertRunningChargeParams{
		MerchantID: merchantID.UUID(), Reference: in.Reference, CustomerID: customer.UUID(), Currency: string(in.Currency),
		RatePerHour: parsed.ratePerHour, OverdraftAmount: parsed.overdraftAmount,
		Resource: resource, StartedAt: parsed.startedAt, Now: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// Another customer's start took the reference under its own lock.
		if existing, err = q.GetRunningChargeByReference(ctx, byReference); err != nil {
			return nil, false, err
		}
		return replayRunningChargeStart(registry, existing, in, parsed, now)
	}
	if err != nil {
		return nil, false, err
	}
	if err := queueRunningCharge(ctx, q, merchantID.UUID(), customer.UUID(), string(in.Currency), periodEnd.Add(UsageInvoiceGrace), now); err != nil {
		return nil, false, err
	}
	if err := txSvc.enrollUsageBilling(ctx, q, customer.UUID(), string(in.Currency)); err != nil {
		return nil, false, err
	}
	if err := db.MarkBalanceChanged(ctx, q, merchantID.UUID(), customer.UUID(), string(in.Currency)); err != nil {
		return nil, false, err
	}
	charge, err = runningChargeFromRow(registry, row, now)
	return charge, true, err
}

// queueRunningCharge queues the customer for the posting at due, the grace
// after the end of the pricing period the charge started in. An account
// queued no later is left unwritten, so syncs holding it never wait on
// the start.
func queueRunningCharge(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string, due, now time.Time) error {
	queued, err := q.GetUsagePosting(ctx, gen.GetUsagePostingParams{MerchantID: merchantID, CustomerID: customer, Currency: currency})
	switch {
	case err == nil && !due.Before(queued):
		return nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	return q.QueueUsagePosting(ctx, gen.QueueUsagePostingParams{MerchantID: merchantID, Now: now,
		CustomerIds: []uuid.UUID{customer}, Currencies: []string{currency}, DueAts: []time.Time{due}})
}

// replayRunningChargeStart answers a repeated start with the charge as it
// stands, or refuses a changed term. The minimum is a gate, not a term.
func replayRunningChargeStart(reg currency.Registry, row gen.BillingRunningCharge, in billing.StartRunningChargeParams, parsed parsedRunningChargeStart, now time.Time) (*billing.RunningCharge, bool, error) {
	resource := ""
	if row.Resource != nil {
		resource = *row.Resource
	}
	checks := []struct {
		field              string
		same               bool
		committed, retried any
	}{
		{"customer_id", row.CustomerID == in.CustomerID.UUID(), row.CustomerID, in.CustomerID},
		{"currency", row.Currency == string(in.Currency), row.Currency, in.Currency},
		{"rate_per_hour", row.RatePerHour == parsed.ratePerHour, moneyutil.FormatWireIn(reg, row.RatePerHour, row.Currency), in.RatePerHour},
		{"overdraft_amount", row.OverdraftAmount == parsed.overdraftAmount, moneyutil.FormatWireIn(reg, row.OverdraftAmount, row.Currency), moneyutil.FormatWireIn(reg, parsed.overdraftAmount, string(in.Currency))},
		{"resource", resource == in.Resource, resource, in.Resource},
		{"started_at", in.StartedAt == nil || row.StartedAt.Equal(instant(*in.StartedAt)), row.StartedAt, in.StartedAt},
	}
	for _, c := range checks {
		if !c.same {
			return nil, false, runningChargeTermsChanged(in.Reference, c.field, c.committed, c.retried)
		}
	}
	charge, err := runningChargeFromRow(reg, row, now)
	return charge, false, err
}

// StopRunningChargeInTx stops a charge at the host's instant (or now), in a
// caller-owned transaction, and posts nothing: what it accrued since its last
// posting stays in the balance until the next posting takes it. Stopping a
// stopped charge at the same instant answers it.
func (s *Service) StopRunningChargeInTx(ctx context.Context, txDB *db.DB, reference string, in billing.StopRunningChargeParams) (*billing.RunningCharge, error) {
	if s == nil || txDB == nil {
		return nil, fmt.Errorf("running charge requires a bound transaction")
	}
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	txSvc := s.WithDatabase(txDB)
	q := txDB.Gen(ctx)
	byReference := gen.GetRunningChargeByReferenceParams{MerchantID: merchantID.UUID(), Reference: reference}
	row, err := q.GetRunningChargeByReference(ctx, byReference)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRunningChargeNotFound
	}
	if err != nil {
		return nil, err
	}
	customer := billing.CustomerID(row.CustomerID)
	if _, err := txSvc.lockAccount(ctx, q, customer, row.Currency); err != nil {
		return nil, err
	}
	// State is read again under the customer lock.
	if row, err = q.GetRunningChargeByReference(ctx, byReference); err != nil {
		return nil, err
	}
	now := txSvc.now()
	reg, err := merchantconfig.NewStore(txDB).Registry(ctx)
	if err != nil {
		return nil, err
	}
	if row.StoppedAt != nil {
		if in.StoppedAt != nil && !row.StoppedAt.Equal(instant(*in.StoppedAt)) {
			return nil, runningChargeTermsChanged(reference, "stopped_at", *row.StoppedAt, *in.StoppedAt)
		}
		return runningChargeFromRow(reg, row, now)
	}
	// A stop naming no instant stops now, or where another replica, its
	// clock ahead, already posted it through.
	stoppedAt := later(now, row.PostedThroughAt)
	if in.StoppedAt != nil {
		stoppedAt = instant(*in.StoppedAt)
	}
	if in.StoppedAt != nil && stoppedAt.After(now.Add(runningChargeClockSkew)) {
		return nil, runningChargeInvalid("stopped_at", "stopped_at is more than %d seconds ahead", int(runningChargeClockSkew/time.Second))
	}
	if stoppedAt.Before(row.StartedAt) {
		return nil, runningChargeInvalid("stopped_at", "stopped_at is before the charge started")
	}
	if stoppedAt.Before(row.PostedThroughAt) {
		return nil, runningChargeInvalid("stopped_at", "stopped_at is before the charge was last posted")
	}
	row, err = q.StopRunningCharge(ctx, gen.StopRunningChargeParams{MerchantID: merchantID.UUID(), ID: row.ID, StoppedAt: stoppedAt, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("running charge %s changed under the customer lock", reference)
	}
	if err != nil {
		return nil, err
	}
	if err := db.MarkBalanceChanged(ctx, q, merchantID.UUID(), customer.UUID(), row.Currency); err != nil {
		return nil, err
	}
	return runningChargeFromRow(reg, row, now)
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// GetRunningCharge reads one charge by the host's reference.
func (s *Service) GetRunningCharge(ctx context.Context, reference string) (*billing.RunningCharge, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	reg, err := merchantconfig.NewStore(s.db).Registry(ctx)
	if err != nil {
		return nil, err
	}
	var out *billing.RunningCharge
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		row, err := s.db.Gen(ctx).GetRunningChargeByReference(ctx, gen.GetRunningChargeByReferenceParams{MerchantID: merchantID.UUID(), Reference: reference})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRunningChargeNotFound
		}
		if err != nil {
			return err
		}
		out, err = runningChargeFromRow(reg, row, s.now())
		return err
	})
	return out, err
}

// runningChargeCursor is a list position: ids are uuidv7, newest first.
type runningChargeCursor struct {
	ID uuid.UUID `json:"i"`
}

// ListRunningCharges pages the merchant's charges, newest first.
func (s *Service) ListRunningCharges(ctx context.Context, params billing.RunningChargeListParams) (billing.ListPage[billing.RunningCharge], error) {
	var page billing.ListPage[billing.RunningCharge]
	if s == nil || s.db == nil {
		return page, fmt.Errorf("money service not initialized")
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return page, err
	}
	var after runningChargeCursor
	present, err := pagination.Decode(params.Cursor, &after)
	if err != nil {
		return page, err
	}
	if present && after.ID == uuid.Nil {
		return page, pagination.ErrInvalidCursor
	}
	args := gen.ListRunningChargesParams{RowLimit: pagination.Fetch(limit)}
	if present {
		args.AfterID = &after.ID
	}
	switch params.State {
	case "":
	case billing.RunningChargeRunning, billing.RunningChargeStopped:
		running := params.State == billing.RunningChargeRunning
		args.Running = &running
	default:
		return page, apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, `state must be "running" or "stopped"`).WithParam("state")
	}
	if !params.CustomerID.IsZero() {
		customer := params.CustomerID.UUID()
		args.CustomerID = &customer
	}
	merchantID, err := merchant.Require(ctx)
	if err != nil {
		return page, err
	}
	args.MerchantID = merchantID.UUID()
	now := s.now()
	var rows []gen.BillingRunningCharge
	if err := s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		if !params.Depleted {
			rows, err = s.db.Gen(ctx).ListRunningCharges(ctx, args)
			return err
		}
		// Only a running charge can be of a depleted customer.
		if args.Running != nil && !*args.Running {
			return nil
		}
		return s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
			scan := s.WithDatabase(s.db.NewWithPgxTx(tx)).at(now)
			rows, err = scan.listDepletedCharges(ctx, args)
			return err
		})
	}); err != nil {
		return page, err
	}
	reg, err := merchantconfig.NewStore(s.db).Registry(ctx)
	if err != nil {
		return page, err
	}
	items := make([]billing.RunningCharge, 0, len(rows))
	for _, row := range rows {
		charge, err := runningChargeFromRow(reg, row, now)
		if err != nil {
			return page, err
		}
		items = append(items, *charge)
	}
	return pagination.Cut(items, limit, func(c billing.RunningCharge) any { return runningChargeCursor{ID: c.ID.UUID()} }), nil
}

// listDepletedCharges walks active candidates until a full page of matches or
// the end. A skipped candidate advances only the internal scan cursor.
func (s *Service) listDepletedCharges(ctx context.Context, page gen.ListRunningChargesParams) ([]gen.BillingRunningCharge, error) {
	const batchSize = 200
	type account struct {
		customer uuid.UUID
		currency string
	}
	q := s.db.Gen(ctx)
	args := gen.ListActiveRunningChargesParams{
		MerchantID: page.MerchantID, CustomerID: page.CustomerID, AfterID: page.AfterID, RowLimit: batchSize,
	}
	rows := make([]gen.BillingRunningCharge, 0, page.RowLimit)
	for len(rows) < int(page.RowLimit) {
		batch, err := q.ListActiveRunningCharges(ctx, args)
		if err != nil {
			return nil, err
		}
		depleted := make(map[account]bool, len(batch))
		for _, row := range batch {
			key := account{row.CustomerID, row.Currency}
			match, seen := depleted[key]
			if !seen {
				bal, err := s.deriveBalance(ctx, q, row.MerchantID, row.CustomerID, row.Currency)
				if err != nil {
					return nil, err
				}
				charges, err := runningCharges(ctx, q, bal)
				if err != nil {
					return nil, err
				}
				view, err := s.viewBalance(ctx, q, bal, charges)
				if err != nil {
					return nil, err
				}
				match = view.project(lowBalanceLine{}).depleted
				depleted[key] = match
			}
			if match {
				rows = append(rows, row)
				if len(rows) == int(page.RowLimit) {
					return rows, nil
				}
			}
		}
		if len(batch) < batchSize {
			break
		}
		lastID := batch[len(batch)-1].ID
		args.AfterID = &lastID
	}
	return rows, nil
}

// runningChargeFromRow is the charge as of now: a running one has charged its
// total through now, a stopped one its total through the stop, posted or not.
func runningChargeFromRow(reg currency.Registry, row gen.BillingRunningCharge, now time.Time) (*billing.RunningCharge, error) {
	out := &billing.RunningCharge{
		ID: billing.RunningChargeID(row.ID), Reference: row.Reference, CustomerID: billing.CustomerID(row.CustomerID),
		Currency: catalog.Currency(row.Currency), RatePerHour: moneyutil.FormatWireIn(reg, row.RatePerHour, row.Currency), State: billing.RunningChargeRunning,
		StartedAt: row.StartedAt, ChargedAmount: moneyutil.FormatWireIn(reg, row.PostedAmount, row.Currency), PostedAmount: moneyutil.FormatWireIn(reg, row.PostedAmount, row.Currency), AsOf: now,
		OverdraftAmount: moneyutil.FormatWireIn(reg, row.OverdraftAmount, row.Currency), Resource: row.Resource,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	if row.StoppedAt != nil {
		stoppedAt := *row.StoppedAt
		out.State, out.StoppedAt, out.AsOf = billing.RunningChargeStopped, &stoppedAt, stoppedAt
		total, err := RunningChargeTotal(row.RatePerHour, row.StartedAt, stoppedAt)
		out.ChargedAmount = moneyutil.FormatWireIn(reg, total, row.Currency)
		return out, err
	}
	total, err := RunningChargeTotal(row.RatePerHour, row.StartedAt, now)
	if err != nil {
		return nil, err
	}
	// A posting may run ahead of now by the clock skew a host's instant is allowed.
	out.ChargedAmount = moneyutil.FormatWireIn(reg, max(total, row.PostedAmount), row.Currency)
	return out, nil
}

// runningChargeLines are the lines a customer's running charges draw on its
// balance: their rates summed and the smallest overdraft.
type runningChargeLines struct {
	ratePerHour, overdraft int64
}

func runningLines(charges []gen.BillingRunningCharge) runningChargeLines {
	var lines runningChargeLines
	for i, c := range charges {
		lines.ratePerHour = satAdd(lines.ratePerHour, c.RatePerHour)
		if i == 0 || c.OverdraftAmount < lines.overdraft {
			lines.overdraft = c.OverdraftAmount
		}
	}
	return lines
}

// capacityFloor is the available balance at which a customer's capacity is
// zero, and what it owes (capacityFloors), on the terms admission reads
// (usageAdmissionCapacity): a credit line its policy or the merchant's usage
// terms give it, none where usage cannot be collected.
func (s *Service) capacityFloor(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string, overdraft int64) (floor, owed int64, err error) {
	if owed, err = amountDue(ctx, q, merchantID, customer, currency); err != nil {
		return 0, 0, err
	}
	settings, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: merchantID, CustomerID: customer, Currency: currency})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, err
	}
	capacity, err := s.usageAdmissionCapacity(ctx, q, billing.CustomerID(customer), currency,
		AdmissionCapacity{BillingMode: billingMode(settings), CreditLimit: ownCreditLimit(settings), OutstandingOwed: owed})
	if err != nil {
		return 0, 0, err
	}
	floor, _ = capacityFloors(capacity.BillingMode == BillingModeArrears, capacity.CreditLimit, owed, overdraft)
	return floor, owed, nil
}

// PublicWallet is bal as a customer's closed-loop billing credit balance in
// one currency: its prepaid balance, virtual-unit overdraft, pending usage and
// running-charge accrual, non-negative available amount, and strictly separate
// postpaid receivable (nil in a merchant's unit). It reads through s's own
// connection.
func (s *Service) PublicWallet(ctx context.Context, bal *models.MoneyBalance, receivable *billing.Receivable) (*billing.Wallet, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	reg, err := merchantconfig.NewStore(s.db).Registry(ctx)
	if err != nil {
		return nil, err
	}
	var rec *billing.Receivable
	if receivable != nil {
		copyRec := *receivable
		copyRec.EstimatedUnbilledDue = moneyutil.FormatWireIn(reg, max(satSub(bal.Unposted(), bal.Balance), 0), bal.Currency)
		rec = &copyRec
	}
	out := &billing.Wallet{
		CustomerID: billing.CustomerID(bal.CustomerID), Currency: catalog.Currency(bal.Currency),
		Balance: moneyutil.FormatWireIn(reg, bal.Balance, bal.Currency), OverdraftAmount: moneyutil.FormatWireIn(reg, bal.Overdraft, bal.Currency), PendingAmount: moneyutil.FormatWireIn(reg, bal.Pending, bal.Currency), AccruedAmount: moneyutil.FormatWireIn(reg, bal.Accrued, bal.Currency),
		AvailableAmount: moneyutil.FormatWireIn(reg, max(bal.Available(), 0), bal.Currency), AccrualRatePerHour: "0", AsOf: bal.AsOf, Receivable: rec,
	}
	q := s.db.Gen(ctx)
	charges, err := runningCharges(ctx, q, bal)
	if err != nil || len(charges) == 0 {
		return out, err
	}
	view, err := s.viewBalance(ctx, q, bal, charges)
	if err != nil {
		return out, err
	}
	out.AccrualRatePerHour, out.DepletesAt = moneyutil.FormatWireIn(reg, view.accrualRate, bal.Currency), view.exactAt(view.floor)
	return out, nil
}
