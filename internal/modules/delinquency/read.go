package delinquency

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// Key is a customer's debt in one currency.
type Key struct {
	CustomerID uuid.UUID
	Currency   string
}

// account is one customer's overdue usage invoices in a currency and the
// policy they are held to.
type account struct {
	Key
	policy Policy
	open   []Invoice
}

func (a account) at(t time.Time) Status { return Compute(a.policy, a.open, t) }

// merchantPolicy is the merchant's policy for debt in a currency: that
// currency's grace and floor in usage_billing, else the defaults.
func merchantPolicy(s merchantconfig.Settings, code string) Policy {
	p := Policy{GraceDays: DefaultGraceDays, AmountFloor: DefaultAmountFloor(code)}
	if s.Config.UsageBilling != nil {
		for _, c := range s.Config.UsageBilling.Currencies {
			if string(c.Currency) == code {
				if c.DelinquencyGraceDays != nil {
					p.GraceDays = *c.DelinquencyGraceDays
				}
				if c.DelinquencyFloor != nil {
					p.AmountFloor = *c.DelinquencyFloor
				}
			}
		}
	}
	return p
}

// errPolicyUnavailable is a merchant's policy that could not be read.
var errPolicyUnavailable = errors.New("delinquency policy unavailable")

// graces are every grace window the merchant's customers can be held to:
// the default, each currency's, and each customer's own.
func graces(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, s merchantconfig.Settings) ([]time.Duration, error) {
	out := []time.Duration{Policy{GraceDays: DefaultGraceDays}.Grace()}
	if s.Config.UsageBilling != nil {
		for _, c := range s.Config.UsageBilling.Currencies {
			if c.DelinquencyGraceDays != nil {
				out = append(out, Policy{GraceDays: *c.DelinquencyGraceDays}.Grace())
			}
		}
	}
	own, err := q.ListDelinquencyGraceDays(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	for _, days := range own {
		out = append(out, Policy{GraceDays: int(days)}.Grace())
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// settings are the settings of the merchant in context.
func settings(ctx context.Context, d *db.DB) (merchantconfig.Settings, error) {
	s, err := merchantconfig.NewStore(d).Settings(ctx)
	if err != nil {
		return merchantconfig.Settings{}, fmt.Errorf("%w: %w", errPolicyUnavailable, err)
	}
	return s, nil
}

// withPolicies binds each account's policy: the customer's own grace and
// floor, else the merchant's.
func withPolicies(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, s merchantconfig.Settings, accounts []*account) ([]*account, error) {
	if len(accounts) == 0 {
		return nil, nil
	}
	invalid, err := bindPolicies(ctx, q, merchantID, s, accounts)
	if err != nil {
		return nil, err
	}
	for _, a := range accounts {
		if err := invalid[a.Key]; err != nil {
			return nil, err
		}
	}
	return accounts, nil
}

// bindPolicies binds each account's policy in one read, but an invalid one's,
// which is in invalid.
func bindPolicies(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, s merchantconfig.Settings, accounts []*account) (invalid map[Key]error, err error) {
	customers := make([]uuid.UUID, len(accounts))
	for i, a := range accounts {
		customers[i] = a.CustomerID
	}
	customers = slices.Compact(slices.SortedFunc(slices.Values(customers), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) }))
	rows, err := q.ListCustomerDelinquencyTerms(ctx, gen.ListCustomerDelinquencyTermsParams{MerchantID: merchantID, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	overrides := make(map[Key]gen.ListCustomerDelinquencyTermsRow, len(rows))
	for _, r := range rows {
		overrides[Key{r.CustomerID, r.Currency}] = r
	}
	for _, a := range accounts {
		p := merchantPolicy(s, a.Currency)
		if ov, ok := overrides[a.Key]; ok {
			if ov.DelinquencyGraceDays != nil {
				p.GraceDays = int(*ov.DelinquencyGraceDays)
			}
			if ov.DelinquencyFloor != nil {
				p.AmountFloor = *ov.DelinquencyFloor
			}
		}
		if err := p.Validate(); err != nil {
			if invalid == nil {
				invalid = map[Key]error{}
			}
			invalid[a.Key] = fmt.Errorf("%w: %w", errPolicyUnavailable, err)
			continue
		}
		a.policy = p
	}
	return invalid, nil
}

// loadInvoices is one customer's account in a currency at at, its policy
// unbound.
func loadInvoices(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, key Key, at time.Time) (account, error) {
	rows, err := q.ListCustomerOverdueUsageInvoices(ctx, gen.ListCustomerOverdueUsageInvoicesParams{
		MerchantID: merchantID, CustomerID: key.CustomerID, Currency: key.Currency, At: at,
	})
	if err != nil {
		return account{}, err
	}
	a := account{Key: key}
	for _, r := range rows {
		a.open = append(a.open, Invoice{ID: r.ID, DueAt: r.DueAt, Due: r.Due, Open: r.Status == string(billing.InvoiceOpen), CreatedAt: r.CreatedAt})
	}
	return a, nil
}

// load is one customer's account in a currency at at.
func load(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, s merchantconfig.Settings, key Key, at time.Time) (account, error) {
	a, err := loadInvoices(ctx, q, merchantID, key, at)
	if err != nil {
		return account{}, err
	}
	if _, err := withPolicies(ctx, q, merchantID, s, []*account{&a}); err != nil {
		return account{}, err
	}
	return a, nil
}

// loadAll is the accounts at at of the customers owing an overdue usage
// invoice: of customers, or of every one when customers is nil.
func loadAll(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, s merchantconfig.Settings, customers []uuid.UUID, at time.Time) ([]*account, error) {
	if customers != nil && len(customers) == 0 {
		return nil, nil
	}
	rows, err := q.ListOverdueUsageInvoices(ctx, gen.ListOverdueUsageInvoicesParams{MerchantID: merchantID, CustomerIds: customers, At: at})
	if err != nil {
		return nil, err
	}
	var out []*account
	for _, r := range rows {
		key := Key{r.CustomerID, r.Currency}
		if len(out) == 0 || out[len(out)-1].Key != key {
			out = append(out, &account{Key: key})
		}
		a := out[len(out)-1]
		a.open = append(a.open, Invoice{ID: r.ID, DueAt: r.DueAt, Due: r.Due, Open: r.Status == string(billing.InvoiceOpen), CreatedAt: r.CreatedAt})
	}
	return withPolicies(ctx, q, merchantID, s, out)
}

// Read is the delinquency at at of the merchant's customers owing an overdue
// usage invoice: of customers, or of every one when customers is nil. A
// customer absent is current. It is the one answer every reader shows.
func Read(ctx context.Context, d *db.DB, customers []uuid.UUID, at time.Time) (map[Key]Status, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	s, err := settings(ctx, d)
	if err != nil {
		return nil, err
	}
	accounts, err := loadAll(ctx, d.ReadGen(ctx), mid.UUID(), s, customers, at)
	if err != nil {
		return nil, err
	}
	out := make(map[Key]Status, len(accounts))
	for _, a := range accounts {
		out[a.Key] = a.at(at)
	}
	return out, nil
}

// Statuses is the delinquency at at of accounts, read in d, as admission
// reads it for a sync's views: one read of their customers' overdue usage
// invoices, and the policies only when one is overdue. An account absent
// owes nothing overdue; one whose policy cannot be read is in failed alone.
func Statuses(ctx context.Context, d *db.DB, accounts []Key, at time.Time) (map[Key]Status, map[Key]error, error) {
	if len(accounts) == 0 {
		return nil, nil, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, nil, err
	}
	asked := make(map[Key]bool, len(accounts))
	named := map[uuid.UUID]bool{}
	var customers []uuid.UUID
	for _, k := range accounts {
		asked[k] = true
		if !named[k.CustomerID] {
			named[k.CustomerID] = true
			customers = append(customers, k.CustomerID)
		}
	}
	q := d.Gen(ctx)
	rows, err := q.ListOverdueUsageInvoices(ctx, gen.ListOverdueUsageInvoicesParams{MerchantID: mid.UUID(), CustomerIds: customers, At: at})
	if err != nil {
		return nil, nil, err
	}
	var owing []*account
	for _, r := range rows {
		key := Key{r.CustomerID, r.Currency}
		if !asked[key] {
			continue
		}
		if len(owing) == 0 || owing[len(owing)-1].Key != key {
			owing = append(owing, &account{Key: key})
		}
		a := owing[len(owing)-1]
		a.open = append(a.open, Invoice{ID: r.ID, DueAt: r.DueAt, Due: r.Due, Open: r.Status == string(billing.InvoiceOpen), CreatedAt: r.CreatedAt})
	}
	if len(owing) == 0 {
		return nil, nil, nil
	}
	failed := map[Key]error{}
	s, err := settings(ctx, d)
	if err != nil {
		for _, a := range owing {
			failed[a.Key] = err
		}
		return nil, failed, nil
	}
	invalid, err := bindPolicies(ctx, q, mid.UUID(), s, owing)
	if err != nil {
		return nil, nil, err
	}
	out := make(map[Key]Status, len(owing))
	for _, a := range owing {
		if err := invalid[a.Key]; err != nil {
			failed[a.Key] = err
			continue
		}
		out[a.Key] = a.at(at)
	}
	return out, failed, nil
}

// Delinquent lists statuses' delinquent customers, currencies and onsets
// as a query's parallel arrays, in order.
func Delinquent(statuses map[Key]Status) (customers []uuid.UUID, currencies []string, since []time.Time) {
	keys := make([]Key, 0, len(statuses))
	for k, st := range statuses {
		if st.State == StateDelinquent {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b Key) int {
		return cmp.Or(slices.Compare(a.CustomerID[:], b.CustomerID[:]), cmp.Compare(a.Currency, b.Currency))
	})
	customers, currencies, since = []uuid.UUID{}, []string{}, []time.Time{}
	for _, k := range keys {
		customers, currencies, since = append(customers, k.CustomerID), append(currencies, k.Currency), append(since, statuses[k].Since)
	}
	return customers, currencies, since
}
