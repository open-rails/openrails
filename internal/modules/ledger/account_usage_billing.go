package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// KindUsageInvoices bills the due usage accounts and queues the due collections.
const KindUsageInvoices = "openrails.usage_invoices"

// usageOutstanding are a pass's states before it finishes.
var usageOutstanding = []rivertype.JobState{
	rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
}

// UsageInvoiceArgs is one usage pass over every merchant: it bills the due
// accounts, then queues the due collections. Bill or Collect continues a pass
// past a full page.
type UsageInvoiceArgs struct {
	Bill    *UsageAccountKey `json:"bill,omitempty"`
	Collect *UsageInvoiceKey `json:"collect,omitempty"`
}

// UsageAccountKey is a due usage account's place in the pass.
type UsageAccountKey struct {
	DueAt      time.Time `json:"due_at"`
	MerchantID uuid.UUID `json:"merchant_id"`
	CustomerID uuid.UUID `json:"customer_id"`
	Currency   string    `json:"currency"`
}

// UsageInvoiceKey is a due collection's place in the pass.
type UsageInvoiceKey struct {
	DueAt      time.Time `json:"due_at"`
	MerchantID uuid.UUID `json:"merchant_id"`
	InvoiceID  uuid.UUID `json:"invoice_id"`
}

func (UsageInvoiceArgs) Kind() string { return KindUsageInvoices }

// InsertOpts coalesces passes, and a pass's continuations, while one is
// outstanding. A failed pass is not retried: what it left due, the next one
// takes.
func (UsageInvoiceArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: usageOutstanding}}
}

// usageBillingConfig is the merchant's usage_billing terms and its terms in
// currency: none without terms, or on a handle with no merchant
// configuration bound.
func (s *Service) usageBillingConfig(ctx context.Context, currency string) (*models.UsageBillingConfiguration, *models.UsageBillingCurrencyConfiguration, error) {
	cfg, _, err := merchantconfig.NewStore(s.db).Get(ctx)
	if errors.Is(err, merchantconfig.ErrNoSettings) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if cfg.UsageBilling == nil {
		return nil, nil, nil
	}
	for i := range cfg.UsageBilling.Currencies {
		if string(cfg.UsageBilling.Currencies[i].Currency) == currency {
			return cfg.UsageBilling, &cfg.UsageBilling.Currencies[i], nil
		}
	}
	return cfg.UsageBilling, nil, nil
}

func NextUsageBillingDate(now, anchor time.Time) time.Time {
	now, anchor = now.UTC(), anchor.UTC()
	next := anniversaryInMonth(now.Year(), now.Month(), anchor)
	if !next.After(now) {
		month := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		next = anniversaryInMonth(month.Year(), month.Month(), anchor)
	}
	return next
}

// UpdateUsageBillingAccountTx applies account settings under the customer
// lock, moving a draft that ends at the bill date with the schedule.
func (s *Service) UpdateUsageBillingAccountTx(ctx context.Context, q *gen.Queries, arg gen.UpdateUsageBillingAccountParams) error {
	if !arg.SetAnchor {
		return q.UpdateUsageBillingAccount(ctx, arg)
	}
	row, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: arg.MerchantID, CustomerID: arg.CustomerID, Currency: arg.Currency})
	if err != nil {
		return err
	}
	if sameInstantPtr(row.UsageBillingAnchor, arg.Anchor) {
		return q.UpdateUsageBillingAccount(ctx, arg)
	}
	cfg, cur, err := s.usageBillingConfig(ctx, arg.Currency)
	if err != nil {
		return err
	}
	if arg.Anchor != nil || cur != nil {
		anchor := arg.Anchor
		if anchor == nil {
			at := usageAnchor(gen.BillingReceivable{}, cfg)
			anchor = &at
		}
		next := NextUsageBillingDate(arg.Now, *anchor)
		if row.UsagePeriodStartsAt != nil {
			next = earlier(next, row.UsagePeriodStartsAt.Add(retention.MaxPricingPeriod))
		}
		arg.NextBillAt = &next
	}
	if err := q.UpdateUsageBillingAccount(ctx, arg); err != nil {
		return err
	}
	if cur == nil || row.UsageNextBillAt == nil || row.UsageNextBillAt.Equal(*arg.NextBillAt) {
		return nil
	}
	draft, err := q.LockUsageDraft(ctx, gen.LockUsageDraftParams{MerchantID: arg.MerchantID, CustomerID: arg.CustomerID, Currency: arg.Currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// A minimum carry already spans the old bill date. Its existing service
	// periods are complete.
	if !draft.PeriodEndsAt.Equal(*row.UsageNextBillAt) {
		return nil
	}
	if err := q.ExtendUsageDraft(ctx, gen.ExtendUsageDraftParams{
		MerchantID: arg.MerchantID, ID: draft.ID, PeriodEndsAt: *arg.NextBillAt, Now: arg.Now,
	}); err != nil {
		return err
	}
	return q.MoveUsageDraftServiceEnd(ctx, gen.MoveUsageDraftServiceEndParams{
		MerchantID: arg.MerchantID, InvoiceID: draft.ID, CustomerID: arg.CustomerID, Currency: arg.Currency,
		OldEnd: *row.UsageNextBillAt, NewEnd: *arg.NextBillAt,
	})
}

func sameInstantPtr(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

// usageAnchor is the monthly anchor an account's usage bills on: the
// customer's own, else the merchant's billing day as it is now.
func usageAnchor(row gen.BillingReceivable, cfg *models.UsageBillingConfiguration) time.Time {
	if row.UsageBillingAnchor != nil {
		return *row.UsageBillingAnchor
	}
	// January contains every valid day; its year is immaterial to recurrence.
	return time.Date(2000, time.January, cfg.BillingDay, 0, 0, 0, 0, time.UTC)
}

// usageSchedule cuts a usage-billed account's pricing periods: its current
// period, [startsAt, nextBillAt), while that bill is ahead; then its anchor's
// anniversaries, never before a period or bill already started. A changed
// billing day so moves periods from the next scheduled bill, as billing.
// Usage dated before the current period falls in the one its usage recorded.
type usageSchedule struct {
	anchor               time.Time
	startsAt, nextBillAt *time.Time
	// prior reads the period usage recorded before the current one, once,
	// when a date before it needs it.
	prior func() (start, end *time.Time, err error)
}

func scheduleOf(row gen.BillingReceivable, cfg *models.UsageBillingConfiguration) usageSchedule {
	return usageSchedule{anchor: usageAnchor(row, cfg), startsAt: row.UsagePeriodStartsAt, nextBillAt: row.UsageNextBillAt}
}

// usageScheduleOf is row's schedule, reading through q the period its usage
// recorded before the current one when a date needs it.
func usageScheduleOf(ctx context.Context, q *gen.Queries, row gen.BillingReceivable, cfg *models.UsageBillingConfiguration) usageSchedule {
	u := scheduleOf(row, cfg)
	if u.startsAt == nil {
		return u
	}
	var start, end *time.Time
	var err error
	read := false
	u.prior = func() (*time.Time, *time.Time, error) {
		if !read {
			read = true
			prior, e := q.GetUsagePriorPeriod(ctx, gen.GetUsagePriorPeriodParams{MerchantID: row.MerchantID, CustomerID: row.CustomerID, Currency: row.Currency, Before: *u.startsAt})
			switch {
			case e == nil:
				start, end = &prior.PeriodStartsAt, &prior.PeriodEndsAt
			case !errors.Is(e, pgx.ErrNoRows):
				err = e
			}
		}
		return start, end, err
	}
	return u
}

// period is the pricing period at falls in.
func (u usageSchedule) period(at time.Time) (time.Time, time.Time, error) {
	at = at.UTC()
	if u.startsAt != nil && u.nextBillAt != nil && !at.Before(*u.startsAt) && at.Before(*u.nextBillAt) {
		return u.startsAt.UTC(), u.nextBillAt.UTC(), nil
	}
	if u.startsAt != nil && at.Before(*u.startsAt) && u.prior != nil {
		start, end, err := u.prior()
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		if start != nil && !at.Before(*start) && at.Before(*end) {
			return start.UTC(), end.UTC(), nil
		}
	}
	start, end := currentAnniversaryStart(at, u.anchor), NextUsageBillingDate(at, u.anchor)
	for _, floor := range []*time.Time{u.startsAt, u.nextBillAt} {
		if floor != nil && !floor.After(at) && floor.After(start) {
			start = floor.UTC()
		}
	}
	if u.startsAt != nil && at.Before(*u.startsAt) && u.startsAt.Before(end) {
		end = u.startsAt.UTC()
	}
	return start, end, nil
}

func (s *Service) ensureUsageBillingAccount(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string, cfg *models.UsageBillingConfiguration) (gen.BillingReceivable, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingReceivable{}, err
	}
	existing, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency})
	if err == nil && existing.UsageNextBillAt != nil {
		return existing, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return existing, err
	}
	anchor := usageAnchor(existing, cfg)
	from := s.now()
	// An account with a draft bills from its period's start.
	if draft, err := q.LockUsageDraft(ctx, gen.LockUsageDraftParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency}); err == nil {
		from = *draft.PeriodStartsAt
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return existing, err
	}
	return q.EnsureUsageBillingAccount(ctx, gen.EnsureUsageBillingAccountParams{
		MerchantID: mid.UUID(), CustomerID: customer, Currency: currency,
		NextBillAt: NextUsageBillingDate(from, anchor), PeriodStartsAt: currentAnniversaryStart(from, anchor), Now: s.now(),
	})
}

// creditLimit is the arrears credit line a customer has in a currency: its
// own when it has one, else the merchant's (none without usage terms).
func creditLimit(own *int64, cfg *models.UsageBillingCurrencyConfiguration) int64 {
	switch {
	case own != nil:
		return *own
	case cfg != nil:
		return cfg.CreditLimit
	}
	return 0
}

// collectionThreshold is when a customer's arrears in a currency are
// invoiced: its own threshold when it has one, else the merchant's, never
// past its credit line; none (0) invoices at the credit line.
func collectionThreshold(own *int64, cfg *models.UsageBillingCurrencyConfiguration, line int64) int64 {
	t := own
	if t == nil && cfg != nil {
		t = cfg.CollectionThreshold
	}
	if t == nil || *t <= 0 {
		return line
	}
	return min(*t, line)
}

func usageMinimumInvoice(row gen.BillingReceivable, cfg *models.UsageBillingCurrencyConfiguration) int64 {
	if row.UsageMinimumInvoiceAmount != nil {
		return *row.UsageMinimumInvoiceAmount
	}
	if cfg == nil {
		return 0
	}
	return cfg.MinimumInvoiceAmount
}

// enrollUsageBilling gives the customer's account in currency its bill date
// when the merchant's usage_billing terms cover the currency.
func (s *Service) enrollUsageBilling(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string) error {
	cfg, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil || cur == nil {
		return err
	}
	_, err = s.ensureUsageBillingAccount(ctx, q, customer, currency, cfg)
	return err
}

// queueUsageBilling runs inside the accrual transaction. The due record is the
// source of work; the coalesced River job only wakes its processor.
func (s *Service) queueUsageBilling(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string) error {
	return s.requestUsageBilling(ctx, q, customer, currency, 0)
}

// requestUsageBilling checks the account at once when what it owes, with
// pending, reaches its collection threshold and minimum.
func (s *Service) requestUsageBilling(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string, pending int64) error {
	cfg, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil || cur == nil {
		return err
	}
	row, err := s.ensureUsageBillingAccount(ctx, q, customer, currency, cfg)
	if err != nil {
		return err
	}
	terms := resolveUsageTerms(row, cur)
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	owed, err := amountDue(ctx, q, mid.UUID(), customer, currency)
	if err != nil {
		return err
	}
	owed = addSat(owed, pending)
	if owed < terms.threshold || owed <= 0 || owed < terms.minimum {
		return nil
	}
	if err = q.PullUsageDue(ctx, gen.PullUsageDueParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency, Now: s.now()}); err != nil {
		return err
	}
	_, err = s.db.InsertRiverJob(ctx, UsageInvoiceArgs{}, nil)
	return err
}

// MarkUsageAccountsDue marks due, after a change to the merchant's usage
// terms, each of its accounts whose arrears reach the collection threshold
// with enough unbilled to bill, or that has unbilled charges and no bill
// date. settings are the ones the change produced.
func (s *Service) MarkUsageAccountsDue(ctx context.Context, settings merchantconfig.Settings) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if settings.Config.UsageBilling == nil {
		return nil
	}
	terms := map[string]*models.UsageBillingCurrencyConfiguration{}
	minimums := map[string]int64{}
	currencies := []string{}
	for i, cur := range settings.Config.UsageBilling.Currencies {
		terms[string(cur.Currency)] = &settings.Config.UsageBilling.Currencies[i]
		minimums[string(cur.Currency)] = cur.MinimumInvoiceAmount
		currencies = append(currencies, string(cur.Currency))
	}
	q := s.db.Gen(ctx)
	inputs, err := q.ListAccountPolicyInputs(ctx, gen.ListAccountPolicyInputsParams{MerchantID: mid.UUID(), Currencies: currencies})
	if err != nil {
		return err
	}
	type account struct {
		CustomerID uuid.UUID `json:"customer_id"`
		Currency   string    `json:"currency"`
		Threshold  *int64    `json:"effective_threshold"`
		Pending    int64     `json:"pending"`
	}
	accounts := make([]account, 0, len(inputs))
	for _, in := range inputs {
		limit := creditLimit(in.CreditLimit, terms[in.Currency])
		threshold := collectionThreshold(in.UsageCollectionThreshold, terms[in.Currency], limit)
		accounts = append(accounts, account{CustomerID: in.CustomerID, Currency: in.Currency, Threshold: &threshold})
	}
	// Pending usage is the event store's, read for the queued accounts.
	byCurrency := map[string][]uuid.UUID{}
	for _, a := range accounts {
		byCurrency[a.Currency] = append(byCurrency[a.Currency], a.CustomerID)
	}
	for currency, customers := range byCurrency {
		queued, err := q.ListQueuedUsageAccounts(ctx, gen.ListQueuedUsageAccountsParams{MerchantID: mid.UUID(), Currency: currency, CustomerIds: customers})
		if err != nil {
			return err
		}
		pending, err := s.pendingUsage(ctx, q, mid.UUID(), currency, queued)
		if err != nil {
			return err
		}
		for i := range accounts {
			if accounts[i].Currency == currency {
				accounts[i].Pending = pending[accounts[i].CustomerID]
			}
		}
	}
	encodedAccounts, err := json.Marshal(accounts)
	if err != nil {
		return err
	}
	encodedMinimums, err := json.Marshal(minimums)
	if err != nil {
		return err
	}
	return q.MarkUsageAccountsDue(ctx, gen.MarkUsageAccountsDueParams{MerchantID: mid.UUID(), Accounts: encodedAccounts, Minimums: encodedMinimums, Now: s.now()})
}

// BillDueUsageAccount checks one due usage account and bills what is due:
// the periods that ended at its bill date, and the period so far once what
// it owes reaches its threshold. The account is then due at its next bill
// date, or not at all with no draft. The check serializes with spending on
// the customer.
func (s *Service) BillDueUsageAccount(ctx context.Context, customer uuid.UUID, currency string, now time.Time) (bool, error) {
	cfg, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil {
		return false, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	billed := false
	err = s.closeTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		billed = false
		q := gen.New(tx)
		svc := s.WithDatabase(s.db.NewWithPgxTx(tx)).at(now)
		// The periods that ended are billed whichever job runs first.
		a, err := svc.lockIssued(ctx, q, mid.UUID(), customer, currency)
		if err != nil {
			return err
		}
		if a.queued {
			if billed, err = svc.closeEndedPeriods(ctx, q, a, a.now, billPeriodEnd); err != nil {
				return err
			}
		}
		if cur == nil {
			// A currency without usage billing is not checked again until its
			// terms are.
			if a.queued {
				if err := svc.reschedule(ctx, q, a); err != nil {
					return err
				}
			}
			return q.CompleteUsageBillingCheck(ctx, gen.CompleteUsageBillingCheckParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency, Now: now})
		}
		row, err := svc.ensureUsageBillingAccount(ctx, q, customer, currency, cfg)
		if err != nil {
			return err
		}
		billDate := *row.UsageNextBillAt
		if !now.Before(billDate) && now.Before(billDate.Add(UsageInvoiceGrace)) {
			retryAt := billDate.Add(UsageInvoiceGrace)
			return q.CompleteUsageBillingCheck(ctx, gen.CompleteUsageBillingCheckParams{
				MerchantID: mid.UUID(), CustomerID: customer, Currency: currency, NextBillAt: &billDate, DueAt: &retryAt, Now: now,
			})
		}
		due := !billDate.After(now)
		terms := resolveUsageTerms(row, cur)
		// The check posts the period so far first: a threshold is judged on
		// what is owed now, and past it the period so far is billed, unless
		// below the minimum invoice.
		if a.queued {
			if _, err := svc.take(ctx, q, a, time.Time{}, a.now); err != nil {
				return err
			}
		}
		owed, err := amountDue(ctx, q, mid.UUID(), customer, currency)
		if err != nil {
			return err
		}
		if owed > 0 && owed >= terms.threshold && a.draft != nil && a.now.Before(*a.draft.PeriodEndsAt) {
			end := later(a.now, a.draft.PeriodStartsAt.Add(time.Microsecond))
			issued, err := svc.issueDraft(ctx, q, a, earlier(end, a.draft.PeriodEndsAt.UTC()), billEarly)
			if err != nil {
				return err
			}
			billed = billed || issued
		}
		if a.queued {
			if err := svc.reschedule(ctx, q, a); err != nil {
				return err
			}
		}
		// Due next at the bill date while a draft is open. The check completes
		// with the invoice: a failed one leaves the account due.
		var next, started *time.Time
		if due {
			start, _, err := scheduleOf(row, cfg).period(now)
			if err != nil {
				return err
			}
			started = &start
		}
		if _, err := q.LockUsageDraft(ctx, gen.LockUsageDraftParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency}); err == nil {
			at := billDate
			if due {
				at = NextUsageBillingDate(now, usageAnchor(row, cfg))
			}
			next = &at
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return q.CompleteUsageBillingCheck(ctx, gen.CompleteUsageBillingCheckParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency, NextBillAt: next, DueAt: next, PeriodStartsAt: started, Now: now})
	})
	return billed, s.reportOverflow(ctx, err)
}

// CustomerCollection is a customer's collection agreement: its default card,
// and whether it revoked collection.
type CustomerCollection struct {
	Card    *uuid.UUID
	Revoked bool
}

// ReadCustomerCollection reads the customer's collection agreement; a
// customer with no row has none.
func ReadCustomerCollection(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID) (CustomerCollection, error) {
	row, err := q.GetCustomerCollection(ctx, gen.GetCustomerCollectionParams{MerchantID: merchantID, CustomerID: customer})
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerCollection{}, nil
	}
	if err != nil {
		return CustomerCollection{}, err
	}
	return CustomerCollection{Card: row.DefaultPaymentMethodID, Revoked: row.CollectionRevokedAt != nil}, nil
}

// canCollectUsage reports whether row's usage can be collected from its
// customer (c): collection is not revoked, the currency is fiat and the
// default card is chargeable, through one PSP, under a live unscheduled
// mandate.
func (s *Service) canCollectUsage(ctx context.Context, q *gen.Queries, row gen.BillingReceivable, c CustomerCollection) (bool, error) {
	if s.usageCollectible == nil {
		return false, errNoUsageCollectibility
	}
	if c.Revoked || c.Card == nil || moneyutil.RequireFiatCurrency(row.Currency) != nil {
		return false, nil
	}
	return s.usageCollectible(ctx, q, row.MerchantID, row.CustomerID, row.Currency, c.Card)
}

// usageAdmissionBillingMode is the billing mode usageAdmissionCapacity admits
// row's customer under: under usage terms arrears whenever usage can be
// collected, even on a credit line of 0; revoked collection is prepaid.
func (s *Service) usageAdmissionBillingMode(ctx context.Context, row gen.BillingReceivable) (string, error) {
	q := s.db.Gen(ctx)
	c, err := ReadCustomerCollection(ctx, q, row.MerchantID, row.CustomerID)
	if err != nil || c.Revoked {
		return BillingModePrepaid, err
	}
	cfg, cur, err := s.usageBillingConfig(ctx, row.Currency)
	if err != nil {
		return "", err
	}
	if cfg == nil {
		return billingMode(row), nil
	}
	if cur == nil {
		return BillingModePrepaid, nil
	}
	collectible, err := s.canCollectUsage(ctx, q, row, c)
	if err != nil {
		return "", err
	}
	if collectible {
		return BillingModeArrears, nil
	}
	return BillingModePrepaid, nil
}

// GetAdmissionBillingMode returns the billing mode the spend gate admits under.
func (s *Service) GetAdmissionBillingMode(ctx context.Context, customer billing.CustomerID, currency string) (string, error) {
	cur := normalizeCurrency(currency)
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	if IsMerchantUnit(cur) {
		return BillingModePrepaid, nil
	}
	if err := RequireBillingCurrency(cur); err != nil {
		return "", err
	}
	row, err := s.db.Gen(ctx).GetReceivable(ctx, gen.GetReceivableParams{
		MerchantID: mid.UUID(), CustomerID: customer.UUID(), Currency: cur,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		row = gen.BillingReceivable{MerchantID: mid.UUID(), CustomerID: customer.UUID(), Currency: cur}
	} else if err != nil {
		return "", err
	}
	return s.usageAdmissionBillingMode(ctx, row)
}

// usageAdmissionCapacity resolves capacity's credit line (creditLimit) and,
// under the merchant's usage_billing terms, its billing mode: arrears while
// the customer can be collected from, else prepaid. Without terms the
// customer's own mode stands, and a prepaid customer's line is unread. A
// customer that revoked collection is prepaid in every currency. Its balance
// counts what its credit allowances hold beside it (allowanceCredit). In a
// merchant's unit nothing is owed: it is prepaid.
func (s *Service) usageAdmissionCapacity(ctx context.Context, q *gen.Queries, customer billing.CustomerID, currency string, capacity AdmissionCapacity) (AdmissionCapacity, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return capacity, err
	}
	return s.admissionCapacity(ctx, q, s.newLineReads(mid.UUID(), []uuid.UUID{customer.UUID()}), customer, currency, capacity)
}

// admissionCapacity is usageAdmissionCapacity over reads, the sync's batched
// receivable and collection-agreement reads.
func (s *Service) admissionCapacity(ctx context.Context, q *gen.Queries, reads *lineReads, customer billing.CustomerID, currency string, capacity AdmissionCapacity) (AdmissionCapacity, error) {
	credit, err := reads.allowanceCredit(ctx, s, q, customer.UUID(), currency)
	if err != nil {
		return capacity, err
	}
	capacity.Balance = satAdd(capacity.Balance, credit)
	if IsMerchantUnit(currency) {
		capacity.BillingMode, capacity.CreditLimit, capacity.OutstandingOwed = BillingModePrepaid, 0, 0
		return capacity, nil
	}
	cfg, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil {
		return capacity, err
	}
	prepaid := func() (AdmissionCapacity, error) {
		capacity.BillingMode = BillingModePrepaid
		capacity.CreditLimit = 0
		return capacity, nil
	}
	if cfg != nil && cur == nil {
		return prepaid()
	}
	if cfg == nil && capacity.BillingMode != BillingModeArrears {
		return capacity, nil
	}
	c, err := reads.collection(ctx, q, customer.UUID())
	if err != nil {
		return capacity, err
	}
	if c.Revoked {
		return prepaid()
	}
	row, err := reads.receivable(ctx, q, customer.UUID(), currency)
	if err != nil {
		return capacity, err
	}
	terms := resolveUsageTerms(row, cur)
	capacity.CreditLimit = terms.creditLimit
	if cfg == nil {
		return capacity, nil
	}
	if terms.creditLimit > 0 && terms.minimum > terms.creditLimit {
		return capacity, fmt.Errorf("usage minimum invoice exceeds the credit limit for %s", currency)
	}
	capacity.BillingMode = BillingModeArrears
	collectible, err := s.canCollectUsage(ctx, q, row, c)
	if err != nil {
		return capacity, err
	}
	if !collectible {
		capacity.CreditLimit = 0
		capacity.BillingMode = BillingModePrepaid
		return capacity, nil
	}
	return capacity, nil
}

// ValidateUsageBillingAccountTx validates the resulting settings, after a patch
// while the caller still owns the customer's transaction and spend lock.
func (s *Service) ValidateUsageBillingAccountTx(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string) error {
	_, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil || cur == nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	row, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	terms := resolveUsageTerms(row, cur)
	if terms.creditLimit > 0 && terms.minimum > terms.creditLimit {
		return fmt.Errorf("minimum_invoice_amount cannot exceed the credit limit")
	}
	return nil
}

type usageTerms struct{ creditLimit, minimum, threshold int64 }

// resolveUsageTerms resolves the customer's credit line (creditLimit), its
// minimum invoice and its collection threshold once: each its own, else the
// merchant's. A collection threshold changes when to invoice, never how
// much is owed. cur is nil without usage terms.
func resolveUsageTerms(row gen.BillingReceivable, cur *models.UsageBillingCurrencyConfiguration) usageTerms {
	terms := usageTerms{minimum: usageMinimumInvoice(row, cur), creditLimit: creditLimit(row.CreditLimit, cur)}
	terms.threshold = collectionThreshold(row.UsageCollectionThreshold, cur, terms.creditLimit)
	return terms
}

// WakeUsageBillingTx rechecks a customer's changed settings in the same commit.
func (s *Service) WakeUsageBillingTx(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string) error {
	return s.queueUsageBilling(ctx, q, customer, currency)
}

// usagePolicySettings resolves row's settings under the configured policy,
// independently of whether a payment method currently makes that credit
// usable.
func (s *Service) usagePolicySettings(ctx context.Context, row gen.BillingReceivable) (*models.ReceivableTerms, error) {
	out := settingsFromGen(row)
	cfg, cur, err := s.usageBillingConfig(ctx, row.Currency)
	if err != nil {
		return nil, err
	}
	if cfg != nil && cur == nil {
		out.CreditLimit, out.BillingMode = 0, BillingModePrepaid
		return out, nil
	}
	if cfg == nil && out.BillingMode != BillingModeArrears {
		return out, nil
	}
	terms := resolveUsageTerms(row, cur)
	out.CreditLimit = terms.creditLimit
	if cfg == nil {
		return out, nil
	}
	out.BillingMode = BillingModeArrears
	if out.CreditLimit == 0 {
		out.BillingMode = BillingModePrepaid
	}
	return out, nil
}
