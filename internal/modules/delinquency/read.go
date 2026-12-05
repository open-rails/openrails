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

// merchantPolicy is the merchant's default policy for debt in a currency: its
// per-currency grace window and overdue floor.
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
// the default, every per-currency setting, and every per-customer override.
func graces(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, s merchantconfig.Settings) ([]time.Duration, error) {
	out := []time.Duration{Policy{GraceDays: DefaultGraceDays}.Grace()}
	if s.Config.UsageBilling != nil {
		for _, c := range s.Config.UsageBilling.Currencies {
			if c.DelinquencyGraceDays != nil {
				out = append(out, Policy{GraceDays: *c.DelinquencyGraceDays}.Grace())
			}
		}
	}
	overrides, err := q.ListCustomerDelinquencyOverrides(ctx, gen.ListCustomerDelinquencyOverridesParams{MerchantID: merchantID})
	if err != nil {
		return nil, err
	}
	for _, ov := range overrides {
		if ov.DelinquencyGraceDays != nil {
			out = append(out, Policy{GraceDays: int(*ov.DelinquencyGraceDays)}.Grace())
		}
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

// withPolicies binds each account's policy from per-currency merchant defaults
// plus any per-customer receivable override.
func withPolicies(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, s merchantconfig.Settings, accounts []*account) ([]*account, error) {
	if len(accounts) == 0 {
		return nil, nil
	}
	customers := make([]uuid.UUID, len(accounts))
	for i, a := range accounts {
		customers[i] = a.CustomerID
	}
	customers = slices.Compact(slices.SortedFunc(slices.Values(customers), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) }))
	rows, err := q.ListCustomerDelinquencyOverrides(ctx, gen.ListCustomerDelinquencyOverridesParams{MerchantID: merchantID, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	overrides := make(map[Key]gen.ListCustomerDelinquencyOverridesRow, len(rows))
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
			return nil, fmt.Errorf("%w: %w", errPolicyUnavailable, err)
		}
		a.policy = p
	}
	return accounts, nil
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
	accounts, err := loadAll(ctx, d.Gen(ctx), mid.UUID(), s, customers, at)
	if err != nil {
		return nil, err
	}
	out := make(map[Key]Status, len(accounts))
	for _, a := range accounts {
		out[a.Key] = a.at(at)
	}
	return out, nil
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
