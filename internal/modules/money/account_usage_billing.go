package money

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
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
func (s *MoneyService) usageBillingConfig(ctx context.Context, currency string) (*billing.UsageBillingSettings, *billing.UsageBillingCurrency, error) {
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

// usageAnchor is the monthly anchor an account's usage bills on: the
// customer's own, else the merchant's billing day as it is now.
func usageAnchor(row gen.BillingMoneyAccount, cfg *billing.UsageBillingSettings) time.Time {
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

func scheduleOf(row gen.BillingMoneyAccount, cfg *billing.UsageBillingSettings) usageSchedule {
	return usageSchedule{anchor: usageAnchor(row, cfg), startsAt: row.UsagePeriodStartsAt, nextBillAt: row.UsageNextBillAt}
}

// usageScheduleOf is row's schedule, reading through q the period its usage
// recorded before the current one when a date needs it.
func usageScheduleOf(ctx context.Context, q *gen.Queries, row gen.BillingMoneyAccount, cfg *billing.UsageBillingSettings) usageSchedule {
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

func (s *MoneyService) ensureUsageBillingAccount(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string, cfg *billing.UsageBillingSettings) (gen.BillingMoneyAccount, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingMoneyAccount{}, err
	}
	existing, err := q.GetMoneyAccount(ctx, gen.GetMoneyAccountParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency})
	if err == nil && existing.UsageNextBillAt != nil {
		return existing, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return existing, err
	}
	anchor := usageAnchor(existing, cfg)
	from := s.now()
	if first, err := q.EarliestPendingOwed(ctx, gen.EarliestPendingOwedParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency}); err == nil {
		from = first
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return existing, err
	}
	return q.EnsureUsageBillingAccount(ctx, gen.EnsureUsageBillingAccountParams{
		MerchantID: mid.UUID(), CustomerID: customer, Currency: currency,
		NextBillAt: NextUsageBillingDate(from, anchor), PeriodStartsAt: currentAnniversaryStart(from, anchor), Now: s.now(),
	})
}

// creditLimit is the arrears credit line a customer has in row's currency:
// its own credit limit when it has one, else its policy's cap in that
// currency, else the merchant's usage terms' (none without them).
func creditLimit(row gen.BillingMoneyAccount, policy models.BillingPolicy, cfg *billing.UsageBillingCurrency) int64 {
	if row.CreditLimitAmount != nil {
		return *row.CreditLimitAmount
	}
	if policy.OutstandingCapAmount > 0 && inPolicyCurrency(policy, row.Currency) {
		return policy.OutstandingCapAmount
	}
	if cfg == nil {
		return 0
	}
	return cfg.CreditLimit
}

// inPolicyCurrency reports whether a policy's amounts bind money in currency:
// they are in its policy_currency, and one naming none is any money's, never
// a merchant's unit.
func inPolicyCurrency(policy models.BillingPolicy, currency string) bool {
	if policy.PolicyCurrency == "" {
		return !IsMerchantUnit(currency)
	}
	return strings.EqualFold(policy.PolicyCurrency, currency)
}

func usageMinimumInvoice(row gen.BillingMoneyAccount, cfg *billing.UsageBillingCurrency) int64 {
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
func (s *MoneyService) enrollUsageBilling(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string) error {
	cfg, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil || cur == nil {
		return err
	}
	_, err = s.ensureUsageBillingAccount(ctx, q, customer, currency, cfg)
	return err
}

// queueUsageBilling runs inside the accrual transaction. The due record is the
// source of work; the coalesced River job only wakes its processor.
func (s *MoneyService) queueUsageBilling(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string) error {
	return s.requestUsageBilling(ctx, q, customer, currency, 0)
}

// requestUsageBilling checks the account at once when what it owes, with
// pending, reaches its collection threshold and minimum.
func (s *MoneyService) requestUsageBilling(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string, pending int64) error {
	cfg, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil || cur == nil {
		return err
	}
	row, err := s.ensureUsageBillingAccount(ctx, q, customer, currency, cfg)
	if err != nil {
		return err
	}
	terms, err := s.resolveUsageTerms(ctx, q, row, cur)
	if err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	owed, err := s.balances(q, mid.UUID()).Owed(ctx, customer, currency)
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
func (s *MoneyService) MarkUsageAccountsDue(ctx context.Context, settings merchantconfig.Settings) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if settings.Config.UsageBilling == nil {
		return nil
	}
	limits := map[string]int64{}
	minimums := map[string]int64{}
	thresholds := map[string]*int64{}
	currencies := []string{}
	for _, cur := range settings.Config.UsageBilling.Currencies {
		limits[string(cur.Currency)] = cur.CreditLimit
		minimums[string(cur.Currency)] = cur.MinimumInvoiceAmount
		thresholds[string(cur.Currency)] = cur.CollectionThreshold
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
	}
	now := s.now()
	accounts := make([]account, 0, len(inputs))
	for _, in := range inputs {
		tier, _, err := settings.EffectiveTier(in.AssignedTier, in.EarnedTier, in.TierWaiting)
		if errors.Is(err, merchantconfig.ErrTierPending) {
			continue // Its terms are read once its tier is.
		}
		if err != nil {
			return err
		}
		policy, bound := settings.BoundAccountPolicy(in.BillingPolicy, tier)
		limit := merchantconfig.UsageCreditLimit(in.Currency, policy, bound, in.CreditLimitAmount, limits[in.Currency])
		threshold := &limit
		if t := merchantconfig.UsageCollectionThreshold(in.Currency, policy, bound, thresholds[in.Currency]); t != nil && *t < limit {
			threshold = t
		}
		accounts = append(accounts, account{CustomerID: in.CustomerID, Currency: in.Currency, Threshold: threshold})
	}
	encodedAccounts, err := json.Marshal(accounts)
	if err != nil {
		return err
	}
	encodedMinimums, err := json.Marshal(minimums)
	if err != nil {
		return err
	}
	return q.MarkUsageAccountsDue(ctx, gen.MarkUsageAccountsDueParams{MerchantID: mid.UUID(), Accounts: encodedAccounts, Minimums: encodedMinimums, Now: now})
}

// BillDueUsageAccount checks one due usage account and bills what is due:
// everything pending at its bill date, the period so far once what it owes
// reaches its threshold or a chargeback reopened debt. The account is then
// due at its next bill date, or not at all with nothing pending. The check
// serializes with spending on the customer.
func (s *MoneyService) BillDueUsageAccount(ctx context.Context, customer uuid.UUID, currency string, now time.Time) (bool, error) {
	cfg, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil {
		return false, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	billed := false
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customer}); err != nil {
			return err
		}
		// What the usage and running charges accrued is owed before it is
		// billed, so the day before a bill date is in that bill whichever job
		// runs first.
		if _, err := s.WithDatabase(s.db.NewWithPgxTx(tx)).at(now).postEverything(ctx, q, mid.UUID(), customer, currency, now, usagePostingBilling); err != nil {
			return err
		}
		if cur == nil {
			// A currency without usage billing is not checked again until its
			// terms are; previously accepted payment operations still recover.
			// Owed a chargeback reopened needs no terms: it is billed.
			if reopened, err := q.HasPendingReopenedOwed(ctx, gen.HasPendingReopenedOwedParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency}); err != nil {
				return err
			} else if reopened {
				owed, err := s.balances(q, mid.UUID()).Owed(ctx, customer, currency)
				if err != nil {
					return err
				}
				if billed, err = s.billPendingUsage(ctx, s.db.NewWithPgxTx(tx), customer, currency, owed, usageTerms{}, now); err != nil {
					return err
				}
			}
			return q.CompleteUsageBillingCheck(ctx, gen.CompleteUsageBillingCheckParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency, Now: now})
		}
		row, err := s.ensureUsageBillingAccount(ctx, q, customer, currency, cfg)
		if err != nil {
			return err
		}
		due := row.UsageNextBillAt != nil && !row.UsageNextBillAt.After(now)
		terms, err := s.resolveUsageTerms(ctx, q, row, cur)
		if err != nil {
			return err
		}
		owed, err := s.balances(q, mid.UUID()).Owed(ctx, customer, currency)
		if err != nil {
			return err
		}
		// The check posted first: a threshold is judged on what is owed now.
		bill := due || owed >= terms.threshold
		if !bill {
			if bill, err = q.HasPendingReopenedOwed(ctx, gen.HasPendingReopenedOwedParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency}); err != nil {
				return err
			}
		}
		if bill {
			if billed, err = s.billPendingUsage(ctx, s.db.NewWithPgxTx(tx), customer, currency, owed, terms, now); err != nil {
				return err
			}
		}
		// Due next at the bill date while something is pending. The check
		// completes with the invoice: a failed one leaves the account due.
		var next, started *time.Time
		if due {
			start, _, err := scheduleOf(row, cfg).period(now)
			if err != nil {
				return err
			}
			started = &start
		}
		if _, err := q.EarliestPendingOwed(ctx, gen.EarliestPendingOwedParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency}); err == nil {
			at := *row.UsageNextBillAt
			if due {
				at = NextUsageBillingDate(now, usageAnchor(row, cfg))
			}
			next = &at
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return q.CompleteUsageBillingCheck(ctx, gen.CompleteUsageBillingCheckParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency, NextBillAt: next, PeriodStartsAt: started, Now: now})
	})
	return billed, err
}

// billPendingUsage bills the account's pending charges through now as one
// usage invoice, at most what no other invoice claims and not below the minimum.
func (s *MoneyService) billPendingUsage(ctx context.Context, d *db.DB, customer uuid.UUID, currency string, owed int64, terms usageTerms, now time.Time) (bool, error) {
	q := d.Gen(ctx)
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	lines, err := q.ListPendingOwed(ctx, gen.ListPendingOwedParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency})
	if err != nil || len(lines) == 0 {
		return false, err
	}
	var pending int64
	reopened := false
	from := lines[0].FirstAt
	for _, line := range lines {
		pending += line.Amount
		from = earlier(from, line.FirstAt)
		// Owed a chargeback reopened is billed at once, whatever the minimum.
		reopened = reopened || line.Reopened
	}
	// Each usage invoice ends after the last: a close never ends where one did.
	cutoff := now.Add(time.Microsecond)
	last, err := q.LatestUsageInvoiceEndInCurrency(ctx, gen.LatestUsageInvoiceEndInCurrencyParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency})
	if err != nil {
		return false, err
	}
	if !last.Before(cutoff) {
		cutoff = last.Add(time.Microsecond)
	}
	claimed, err := q.SumOwedInvoiceClaims(ctx, gen.SumOwedInvoiceClaimsParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency})
	if err != nil {
		return false, err
	}
	amount := min(pending, max(owed-claimed, 0))
	if amount <= 0 || amount < terms.minimum && !reopened {
		return false, nil
	}
	invoice, err := s.finalizeUsageTx(ctx, d, identity.CustomerID(customer), currency, from, cutoff, now)
	if err != nil {
		return false, fmt.Errorf("invoice usage: %w", err)
	}
	return invoice != nil, nil
}

// canCollectUsage reports whether row's usage can be collected from its
// customer (c): collection is not revoked, the currency is fiat and the
// default card is chargeable, through one PSP, under a live unscheduled
// mandate.
func (s *MoneyService) canCollectUsage(ctx context.Context, q *gen.Queries, row gen.BillingMoneyAccount, c customerCollection) (bool, error) {
	if c.revoked || c.card == nil || !cardCurrency(row.Currency) {
		return false, nil
	}
	method, err := s.collectionMethodFor(ctx, q, row.MerchantID, row.CustomerID, row.Currency, usageCollectionEnqueue{
		paymentMethodID: c.card, initiator: charge.InitiatorMerchant, read: true,
	})
	if errors.Is(err, ErrDefaultPaymentMethodInvalid) || errors.Is(err, ErrDefaultPaymentMethodRequired) || errors.Is(err, charge.ErrAgreementRequired) || errors.Is(err, charge.ErrNoRoute) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return method != nil, nil
}

// usageAdmissionBillingMode is the billing mode usageAdmissionCapacity admits
// row's customer under: under usage terms arrears whenever usage can be
// collected, even on a credit line of 0; revoked collection is prepaid.
func (s *MoneyService) usageAdmissionBillingMode(ctx context.Context, row gen.BillingMoneyAccount) (string, error) {
	q := s.db.Gen(ctx)
	c, err := readCollection(ctx, q, row.MerchantID, row.CustomerID)
	if err != nil || c.revoked {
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
func (s *MoneyService) GetAdmissionBillingMode(ctx context.Context, customer identity.CustomerID, currency string) (string, error) {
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
	row, err := s.db.Gen(ctx).GetMoneyAccount(ctx, gen.GetMoneyAccountParams{
		MerchantID: mid.UUID(), CustomerID: customer.UUID(), Currency: cur,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		row = gen.BillingMoneyAccount{MerchantID: mid.UUID(), CustomerID: customer.UUID(), Currency: cur}
	} else if err != nil {
		return "", err
	}
	return s.usageAdmissionBillingMode(ctx, row)
}

// usageAdmissionCapacity resolves capacity's credit line (creditLimit) and,
// under the merchant's usage_billing terms, its billing mode: arrears while
// the customer can be collected from, else prepaid. Without terms the
// customer's own mode stands, and a prepaid customer's line is unread. A
// customer that revoked collection is prepaid in every currency.
func (s *MoneyService) usageAdmissionCapacity(ctx context.Context, q *gen.Queries, customer identity.CustomerID, currency string, capacity AdmissionCapacity) (AdmissionCapacity, error) {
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
	mid, err := merchant.Require(ctx)
	if err != nil {
		return capacity, err
	}
	c, err := readCollection(ctx, q, mid.UUID(), customer.UUID())
	if err != nil {
		return capacity, err
	}
	if c.revoked {
		return prepaid()
	}
	row, err := q.GetMoneyAccount(ctx, gen.GetMoneyAccountParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		row = gen.BillingMoneyAccount{MerchantID: mid.UUID(), CustomerID: customer.UUID(), Currency: currency}
	} else if err != nil {
		return capacity, err
	}
	terms, err := s.resolveUsageTerms(ctx, q, row, cur)
	if err != nil {
		return capacity, err
	}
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
	}
	return capacity, nil
}

// ValidateUsageBillingAccountTx validates the resulting settings, after a patch
// while the caller still owns the customer's transaction and spend lock.
func (s *MoneyService) ValidateUsageBillingAccountTx(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string) error {
	_, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil || cur == nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	row, err := q.GetMoneyAccount(ctx, gen.GetMoneyAccountParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	terms, err := s.resolveUsageTerms(ctx, q, row, cur)
	if err != nil {
		return err
	}
	if terms.creditLimit > 0 && terms.minimum > terms.creditLimit {
		return fmt.Errorf("minimum_invoice_amount cannot exceed the credit limit")
	}
	return nil
}

type usageTerms struct{ creditLimit, minimum, threshold int64 }

// resolveUsageTerms resolves the customer's credit line (creditLimit) under
// its bound policy (its own, else its trust tier's, else the merchant's
// default), its minimum invoice and its collection threshold once. A
// collection threshold changes when to invoice, never how much is owed. cur
// is nil without usage terms.
func (s *MoneyService) resolveUsageTerms(ctx context.Context, q *gen.Queries, row gen.BillingMoneyAccount, cur *billing.UsageBillingCurrency) (usageTerms, error) {
	terms := usageTerms{minimum: usageMinimumInvoice(row, cur)}
	settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
	if err != nil {
		return terms, err
	}
	tier, err := trustTier(ctx, q, settings, row.MerchantID, row.CustomerID, row.Currency)
	if err != nil {
		return terms, err
	}
	name := settings.Default
	if n, ok := settings.Tiers[tier]; ok {
		name = n
	}
	customer, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: row.MerchantID, ID: row.CustomerID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return terms, err
	}
	if err == nil && customer.BillingPolicy != nil {
		if _, ok := settings.Policies[*customer.BillingPolicy]; ok {
			name = *customer.BillingPolicy
		}
	}
	policy := settings.Policies[name]
	terms.creditLimit = creditLimit(row, policy, cur)
	terms.threshold = terms.creditLimit
	if cur != nil && cur.CollectionThreshold != nil && *cur.CollectionThreshold > 0 && *cur.CollectionThreshold < terms.threshold {
		terms.threshold = *cur.CollectionThreshold
	}
	if v := policy.CollectionThresholdAmount; inPolicyCurrency(policy, row.Currency) && v != nil && *v > 0 {
		terms.threshold = min(*v, terms.creditLimit)
	}
	return terms, nil
}

// WakeUsageBillingTx rechecks a customer's changed settings in the same commit.
func (s *MoneyService) WakeUsageBillingTx(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string) error {
	return s.queueUsageBilling(ctx, q, customer, currency)
}

// usagePolicySettings resolves row's settings under the configured policy,
// independently of whether a payment method currently makes that credit
// usable.
func (s *MoneyService) usagePolicySettings(ctx context.Context, row gen.BillingMoneyAccount) (*models.MoneyAccount, error) {
	out := settingsFromGen(row)
	cfg, cur, err := s.usageBillingConfig(ctx, row.Currency)
	if err != nil {
		return nil, err
	}
	if cfg != nil && cur == nil {
		out.CreditLimitAmount, out.BillingMode = 0, BillingModePrepaid
		return out, nil
	}
	if cfg == nil && out.BillingMode != BillingModeArrears {
		return out, nil
	}
	terms, err := s.resolveUsageTerms(ctx, s.db.Gen(ctx), row, cur)
	if err != nil {
		return nil, err
	}
	out.CreditLimitAmount = terms.creditLimit
	if cfg == nil {
		return out, nil
	}
	out.BillingMode = BillingModeArrears
	if out.CreditLimitAmount == 0 {
		out.BillingMode = BillingModePrepaid
	}
	return out, nil
}
