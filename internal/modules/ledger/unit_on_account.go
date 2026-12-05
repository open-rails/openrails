package ledger

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// onAccount is what a customer may buy of a merchant's unit on account: its
// billing policy's currency, one unit's list price there (native units of
// that currency per whole unit), the unit's scale, and the units (native)
// what is left of its credit line there buys.
type onAccount struct {
	currency string
	price    int64
	scale    int
	units    int64
}

// unitOnAccount is what the customer may buy of unit on account: in its
// billing policy's currency, at the unit's list price there, up to what its
// credit line there has left once its unposted usage there and its other
// units' shortfalls take their part. Without a policy currency, a list price
// in it or a line left, it buys nothing: what the wallet cannot pay is
// forgiven.
func (s *Service) unitOnAccount(ctx context.Context, q *gen.Queries, reads *lineReads, customer uuid.UUID, unit string) (onAccount, error) {
	settings, err := reads.settingsOf(ctx, s)
	if err != nil {
		return onAccount{}, err
	}
	tier, err := reads.tier(ctx, q, settings, customer, unit)
	if err != nil {
		return onAccount{}, err
	}
	held, err := reads.heldBy(ctx, s, q, settings, customer)
	if err != nil {
		return onAccount{}, err
	}
	currency := strings.ToUpper(settings.Policy.For(tier, merchantconfig.Holds(held, customer)).PolicyCurrency)
	if currency == "" || IsMerchantUnit(currency) {
		return onAccount{}, nil
	}
	price, ok := reads.prices.in(unit, currency)
	if !ok {
		return onAccount{}, nil
	}
	receivable, err := reads.receivable(ctx, q, customer, currency)
	if err != nil {
		return onAccount{}, err
	}
	// One line per policy currency: the other units' shortfalls priced in it
	// hold their part (admissionCapacity, spending unit), and what its own
	// usage has not posted takes another.
	capacity, err := s.admissionCapacity(ctx, q, reads, billing.CustomerID(customer), currency,
		AdmissionCapacity{BillingMode: billingMode(receivable), CreditLimit: ownCreditLimit(receivable), OutstandingOwed: receivable.AmountDue}, unit)
	if err != nil {
		return onAccount{}, err
	}
	unposted, err := reads.unpostedIn(ctx, s, q, customer, currency)
	if err != nil {
		return onAccount{}, err
	}
	scale, err := reads.scale(ctx, q, unit)
	if err != nil {
		return onAccount{}, err
	}
	out := onAccount{currency: currency, price: price, scale: scale}
	line := capacity.CreditLine() - unposted
	if line <= 0 {
		return out, nil
	}
	units := new(big.Int).Mul(big.NewInt(line), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil))
	units.Quo(units, big.NewInt(price))
	if !units.IsInt64() {
		return out, fmt.Errorf("ledger: %s on account overflows", unit)
	}
	out.units = units.Int64()
	return out, nil
}

// cost is what n native units cost at the list price, rounded up to the
// currency's native unit: never more than the line that bought them.
func (o onAccount) cost(n int64) int64 {
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(o.scale)), nil)
	c := new(big.Int).Mul(big.NewInt(n), big.NewInt(o.price))
	c.Add(c, new(big.Int).Sub(scale, big.NewInt(1)))
	return c.Quo(c, scale).Int64()
}

// unitPrices are the merchant's units' list prices: each unit's
// pay-any-amount product's unit_price, by unit and currency (upper case), in
// that currency's native units per whole unit.
type unitPrices map[string]map[string]int64

// readUnitPrices reads the merchant's list prices.
func readUnitPrices(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (unitPrices, error) {
	rows, err := q.ListUnitListPrices(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	out := unitPrices{}
	for _, r := range rows {
		if r.Price <= 0 || r.PriceCurrency == "" {
			continue
		}
		if out[r.Unit] == nil {
			out[r.Unit] = map[string]int64{}
		}
		out[r.Unit][strings.ToUpper(r.PriceCurrency)] = r.Price
	}
	return out, nil
}

// in is one whole unit's list price in currency.
func (p unitPrices) in(unit, currency string) (int64, bool) {
	price, ok := p[unit][strings.ToUpper(currency)]
	return price, ok
}

// unitsOnAccountSource is the usage invoice line of units bought on account.
func unitsOnAccountSource(unit string) string { return "units:" + unit }

// buyOnAccount sells n units of a's unit to its customer on account, for a
// posting that needs them: their cost, at the list price, is a line on the
// customer's usage invoice in the policy currency (opened when none is),
// owed there, and the units a grant paid by that line, which the posting
// spends.
func (s *Service) buyOnAccount(ctx context.Context, q *gen.Queries, a *usageAccount, o onAccount, n int64, coord Coord) error {
	cost := o.cost(n)
	b, err := s.lockUsageDraft(ctx, q, a.merchant, a.customer, o.currency)
	if err != nil {
		return err
	}
	if b.draft == nil {
		start, end, _, err := s.draftPeriod(ctx, q, b, pendingUsage{}, b.now)
		if err != nil {
			return err
		}
		if err := s.openDraftFor(ctx, q, b, start, end); err != nil {
			return err
		}
	}
	line := uuidutil.NewV7()
	description := fmt.Sprintf("%s %s on account", decimal(n, o.scale), a.currency)
	if err := q.AddUsageUnitsLine(ctx, gen.AddUsageUnitsLineParams{MerchantID: a.merchant, ID: line, InvoiceID: b.draft.ID, CustomerID: a.customer,
		Description: description, Source: unitsOnAccountSource(a.currency), Amount: cost, Now: a.now}); err != nil {
		return err
	}
	if _, err := usage.AddDraftAmounts(ctx, s.db.InTx(q), a.merchant, b.draft.ID, cost, cost, a.now); err != nil {
		return err
	}
	// Live for the posting that needs it, which draws grants live before its
	// usage's instant.
	effective := a.now
	if live := s.grantsLiveAt(); live != nil && live.Before(effective) {
		effective = *live
	}
	if _, err := NewBook(q, a.merchant, func() time.Time { return a.now }).Issue(ctx, Issue{
		Customer: a.customer, Currency: a.currency, Amount: n, Funding: Purchase, PaidAmount: cost, PaidCurrency: &o.currency,
		Source: "on_account", SourceID: coord.SourceID, Invoker: a.customer.String(), InvoiceLine: &line, Description: &description, EffectiveAt: effective,
	}); err != nil {
		return err
	}
	return s.queueUsageBilling(ctx, q, a.customer, o.currency)
}

// decimal is n native units at scale, written in whole units.
func decimal(n int64, scale int) string {
	return new(big.Rat).SetFrac(big.NewInt(n), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)).FloatString(scale)
}

// unpostedOf is what the customers' usage and running charges in currency
// have not posted yet: the event store's pending usage of those queued for
// posting, in one read, and the charges' accrual.
func (s *Service) unpostedOf(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, currency string, customers []uuid.UUID) (map[uuid.UUID]int64, error) {
	out := make(map[uuid.UUID]int64, len(customers))
	var read []uuid.UUID
	for _, c := range customers {
		if pending, ok := s.known[UsageAccount{Customer: c, Currency: currency}]; ok {
			out[c] = pending
		} else {
			read = append(read, c)
		}
	}
	if len(read) > 0 {
		queued, err := q.ListQueuedUsageAccounts(ctx, gen.ListQueuedUsageAccountsParams{MerchantID: merchantID, CustomerIds: read, Currency: currency})
		if err != nil {
			return nil, err
		}
		if len(queued) > 0 {
			pending, err := s.pendingUsage(ctx, q, merchantID, currency, queued)
			if err != nil {
				return nil, err
			}
			for c, p := range pending {
				out[c] = p
			}
		}
	}
	accrued, err := Accrued(ctx, q, merchantID, currency, customers, s.now())
	if err != nil {
		return nil, err
	}
	for c, a := range accrued {
		out[c] = satAdd(out[c], a)
	}
	return out, nil
}

// unitHolds are, by customer and unit, what the customer's unposted usage in
// the unit would buy on account in one currency beyond its wallet, at the
// unit's list price there: the part of that currency's credit line the unit
// holds.
type unitHolds map[uuid.UUID]map[string]int64

// lineLeft is what is left of a credit line for spending in spend, the
// line's currency itself ("") or a unit buying on account in it, once every
// other unit's shortfall takes its part: a unit's own shortfall is what it
// is buying, never held against it.
func lineLeft(line int64, holds map[string]int64, spend string) int64 {
	for unit, held := range holds {
		if unit != spend {
			line = satAdd(line, -held)
		}
	}
	return max(line, 0)
}

// lineReads are a sync's reads of its customers' credit lines: the list
// prices once, and each of what a line is read from (the merchant's
// settings, trust tiers, held entitlements, receivables, collection
// agreements, unposted usage, units' scales and holds) for every customer
// in one batch, read when first asked, so a sync's statements do not grow
// with its customers.
type lineReads struct {
	merchant  uuid.UUID
	customers []uuid.UUID
	prices    unitPrices
	accounts  map[uuid.UUID][]string
	holds     map[string]unitHolds

	settings    *merchantconfig.Settings
	tiers       map[string]map[uuid.UUID]string
	held        map[uuid.UUID]map[string]bool
	heldRead    bool
	receivables map[account]gen.BillingReceivable
	collections map[uuid.UUID]CustomerCollection
	unposted    map[string]map[uuid.UUID]int64
	scales      map[string]int
	credit      map[string]map[uuid.UUID]int64
}

// settingsOf are the merchant's settings, read once.
func (r *lineReads) settingsOf(ctx context.Context, s *Service) (merchantconfig.Settings, error) {
	if r.settings == nil {
		settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
		if err != nil {
			return settings, err
		}
		r.settings = &settings
	}
	return *r.settings, nil
}

// named reports a customer the reads batch; another is read alone.
func (r *lineReads) named(customer uuid.UUID) bool { return slices.Contains(r.customers, customer) }

// tier is the customer's trust tier in currency: every customer's in one
// read.
func (r *lineReads) tier(ctx context.Context, q *gen.Queries, settings merchantconfig.Settings, customer uuid.UUID, currency string) (string, error) {
	if !r.named(customer) {
		return trustTier(ctx, q, settings, r.merchant, customer, currency)
	}
	tiers, ok := r.tiers[currency]
	if !ok {
		rows, err := q.ListCustomersTrustIn(ctx, gen.ListCustomersTrustInParams{MerchantID: r.merchant, CustomerIds: r.customers, Currency: currency})
		if err != nil {
			return "", err
		}
		tiers = make(map[uuid.UUID]string, len(rows))
		for _, row := range rows {
			tier, _, err := settings.EffectiveTier(row.AssignedTier, row.EarnedTier, row.TierWaiting)
			if errors.Is(err, merchantconfig.ErrTierPending) {
				tier, err = merchantconfig.DefaultTrustLevel, nil
			}
			if err != nil {
				return "", err
			}
			tiers[row.CustomerID] = tier
		}
		if r.tiers == nil {
			r.tiers = map[string]map[uuid.UUID]string{}
		}
		r.tiers[currency] = tiers
	}
	if tier, ok := tiers[customer]; ok {
		return tier, nil
	}
	return merchantconfig.DefaultTrustLevel, nil
}

// heldBy is what the customer holds of the entitlements the billing policy's
// levels match: every customer's in one read.
func (r *lineReads) heldBy(ctx context.Context, s *Service, q *gen.Queries, settings merchantconfig.Settings, customer uuid.UUID) (map[uuid.UUID]map[string]bool, error) {
	if !r.named(customer) {
		return settings.HeldEntitlements(ctx, q, r.merchant, []uuid.UUID{customer}, s.now())
	}
	if !r.heldRead {
		held, err := settings.HeldEntitlements(ctx, q, r.merchant, r.customers, s.now())
		if err != nil {
			return nil, err
		}
		r.held, r.heldRead = held, true
	}
	return r.held, nil
}

// receivable is the customer's receivable in currency, a zero one where it
// has none: every customer's in every currency in one read.
func (r *lineReads) receivable(ctx context.Context, q *gen.Queries, customer uuid.UUID, currency string) (gen.BillingReceivable, error) {
	none := gen.BillingReceivable{MerchantID: r.merchant, CustomerID: customer, Currency: currency}
	if !r.named(customer) {
		row, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: r.merchant, CustomerID: customer, Currency: currency})
		if errors.Is(err, pgx.ErrNoRows) {
			return none, nil
		}
		return row, err
	}
	if r.receivables == nil {
		rows, err := q.ListCustomersReceivables(ctx, gen.ListCustomersReceivablesParams{MerchantID: r.merchant, CustomerIds: r.customers,
			RowLimit: int32(min(len(r.customers)*len(catalog.Currencies()), math.MaxInt32))}) // #nosec G115 -- clamped to int32
		if err != nil {
			return none, err
		}
		r.receivables = make(map[account]gen.BillingReceivable, len(rows))
		for _, row := range rows {
			r.receivables[account{row.CustomerID, row.Currency}] = row
		}
	}
	if row, ok := r.receivables[account{customer, currency}]; ok {
		return row, nil
	}
	return none, nil
}

// collection is the customer's collection agreement: every customer's in one
// read.
func (r *lineReads) collection(ctx context.Context, q *gen.Queries, customer uuid.UUID) (CustomerCollection, error) {
	if !r.named(customer) {
		return ReadCustomerCollection(ctx, q, r.merchant, customer)
	}
	if r.collections == nil {
		rows, err := q.ListCustomersCollection(ctx, gen.ListCustomersCollectionParams{MerchantID: r.merchant, CustomerIds: r.customers})
		if err != nil {
			return CustomerCollection{}, err
		}
		r.collections = make(map[uuid.UUID]CustomerCollection, len(rows))
		for _, row := range rows {
			r.collections[row.CustomerID] = CustomerCollection{Card: row.DefaultPaymentMethodID, Revoked: row.CollectionRevokedAt != nil}
		}
	}
	return r.collections[customer], nil
}

// unpostedIn is what the customer's usage and running charges in currency
// have not posted (unpostedOf): every customer's in one read.
func (r *lineReads) unpostedIn(ctx context.Context, s *Service, q *gen.Queries, customer uuid.UUID, currency string) (int64, error) {
	if !r.named(customer) {
		unposted, err := s.unpostedOf(ctx, q, r.merchant, currency, []uuid.UUID{customer})
		return unposted[customer], err
	}
	unposted, ok := r.unposted[currency]
	if !ok {
		var err error
		if unposted, err = s.unpostedOf(ctx, q, r.merchant, currency, r.customers); err != nil {
			return 0, err
		}
		if r.unposted == nil {
			r.unposted = map[string]map[uuid.UUID]int64{}
		}
		r.unposted[currency] = unposted
	}
	return unposted[customer], nil
}

// unissued is what the customer's credit allowances in unit owe it for the
// window now falls in and have not issued (Service.unissuedCredit): every
// customer's in one read.
func (r *lineReads) unissued(ctx context.Context, s *Service, q *gen.Queries, customer uuid.UUID, unit string) (int64, error) {
	if !r.named(customer) {
		out, err := s.unissuedCredit(ctx, q, r.merchant, []uuid.UUID{customer}, unit, s.now())
		return out[customer], err
	}
	credit, ok := r.credit[unit]
	if !ok {
		var err error
		if credit, err = s.unissuedCredit(ctx, q, r.merchant, r.customers, unit, s.now()); err != nil {
			return 0, err
		}
		if r.credit == nil {
			r.credit = map[string]map[uuid.UUID]int64{}
		}
		r.credit[unit] = credit
	}
	return credit[customer], nil
}

// scale is a unit's scale, read once.
func (r *lineReads) scale(ctx context.Context, q *gen.Queries, unit string) (int, error) {
	if scale, ok := r.scales[unit]; ok {
		return scale, nil
	}
	scale, err := UnitScaleOf(ctx, q, r.merchant, unit)
	if err != nil {
		return 0, err
	}
	if r.scales == nil {
		r.scales = map[string]int{}
	}
	r.scales[unit] = scale
	return scale, nil
}

// usageAccounts are the currencies each customer has a usage account in,
// read once.
func (r *lineReads) usageAccounts(ctx context.Context, q *gen.Queries) (map[uuid.UUID][]string, error) {
	if r.accounts != nil {
		return r.accounts, nil
	}
	rows, err := q.ListCustomersUsageAccounts(ctx, gen.ListCustomersUsageAccountsParams{MerchantID: r.merchant, CustomerIds: r.customers})
	if err != nil {
		return nil, err
	}
	r.accounts = map[uuid.UUID][]string{}
	for _, row := range rows {
		r.accounts[row.CustomerID] = append(r.accounts[row.CustomerID], row.Currency)
	}
	return r.accounts, nil
}

// newLineReads reads the merchant's list prices for a sync of customers.
func (s *Service) newLineReads(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID) (*lineReads, error) {
	prices, err := readUnitPrices(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	return &lineReads{merchant: merchantID, customers: customers, prices: prices, holds: map[string]unitHolds{}}, nil
}

// in is what the customers' units hold of currency's line: for each unit
// listed in currency, the customers with a usage account in it, their
// unposted usage and their spendable grants with the credit their allowances
// still owe them now, each in one read.
func (r *lineReads) in(ctx context.Context, s *Service, q *gen.Queries, currency string) (unitHolds, error) {
	currency = strings.ToUpper(currency)
	if holds, ok := r.holds[currency]; ok {
		return holds, nil
	}
	var units []string
	for unit, byCurrency := range r.prices {
		if _, ok := byCurrency[currency]; ok && IsMerchantUnit(unit) {
			units = append(units, unit)
		}
	}
	out := unitHolds{}
	if len(units) == 0 {
		r.holds[currency] = out
		return out, nil
	}
	slices.Sort(units)
	accounts, err := r.usageAccounts(ctx, q)
	if err != nil {
		return nil, err
	}
	using := map[string][]uuid.UUID{}
	for _, c := range r.customers {
		for _, unit := range accounts[c] {
			if slices.Contains(units, unit) {
				using[unit] = append(using[unit], c)
			}
		}
	}
	for _, unit := range units {
		customers := using[unit]
		if len(customers) == 0 {
			continue
		}
		unposted, err := s.unpostedOf(ctx, q, r.merchant, unit, customers)
		if err != nil {
			return nil, err
		}
		spendable, err := s.spendableOf(ctx, q, r.merchant, unit, customers)
		if err != nil {
			return nil, err
		}
		for _, c := range customers {
			credit, err := r.unissued(ctx, s, q, c, unit)
			if err != nil {
				return nil, err
			}
			spendable[c] = satAdd(spendable[c], credit)
		}
		scale, err := r.scale(ctx, q, unit)
		if err != nil {
			return nil, err
		}
		price := onAccount{currency: currency, price: r.prices[unit][currency], scale: scale}
		for _, c := range customers {
			if short := unposted[c] - spendable[c]; short > 0 {
				if out[c] == nil {
					out[c] = map[string]int64{}
				}
				out[c][unit] = price.cost(short)
			}
		}
	}
	r.holds[currency] = out
	return out, nil
}

// spendableOf is what the customers' live grants in unit can take now
// (spendableUnits for many, in one read).
func (s *Service) spendableOf(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, unit string, customers []uuid.UUID) (map[uuid.UUID]int64, error) {
	rows, err := q.SumCustomersSpendableGrants(ctx, gen.SumCustomersSpendableGrantsParams{
		MerchantID: merchantID, CustomerIds: customers, Currency: unit, AsOf: s.now(), LiveAt: s.grantsLiveAt(),
	})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]int64, len(rows))
	for _, r := range rows {
		out[r.CustomerID] = r.Available
	}
	return out, nil
}
