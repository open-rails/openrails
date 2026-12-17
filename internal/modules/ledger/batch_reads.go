package ledger

import (
	"context"
	"errors"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// lineReads batches per-customer receivable, collection-agreement, and
// usage-account lookups across a sync so statements do not grow with the
// number of customers.
type lineReads struct {
	merchant    uuid.UUID
	customers   []uuid.UUID
	set         map[uuid.UUID]bool
	accounts    map[uuid.UUID][]string
	receivables map[account]gen.BillingReceivable
	collections map[uuid.UUID]CustomerCollection
	defs        []allowances.Definition
	defsLoaded  bool
	credit      map[string]map[uuid.UUID]windowCredit
}

func (s *Service) newLineReads(merchantID uuid.UUID, customers []uuid.UUID) *lineReads {
	set := make(map[uuid.UUID]bool, len(customers))
	for _, c := range customers {
		set[c] = true
	}
	return &lineReads{merchant: merchantID, customers: customers, set: set}
}

func (r *lineReads) named(customer uuid.UUID) bool { return r.set[customer] }

// receivable returns the customer's receivable in currency, or a zero row when
// it has none.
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
		rows, err := q.ListCustomersReceivables(ctx, gen.ListCustomersReceivablesParams{
			MerchantID:  r.merchant,
			CustomerIds: r.customers,
			RowLimit:    int32(min(len(r.customers)*len(catalog.Currencies()), math.MaxInt32)), // #nosec G115 -- clamped to int32
		})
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

// collection returns the customer's collection agreement.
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

// usageAccounts lists every currency each batched customer has a usage_accounts
// row in.
func (r *lineReads) usageAccounts(ctx context.Context, q *gen.Queries) (map[uuid.UUID][]string, error) {
	if r.accounts == nil {
		rows, err := q.ListCustomersUsageAccounts(ctx, gen.ListCustomersUsageAccountsParams{MerchantID: r.merchant, CustomerIds: r.customers})
		if err != nil {
			return nil, err
		}
		r.accounts = make(map[uuid.UUID][]string, len(r.customers))
		for _, row := range rows {
			r.accounts[row.CustomerID] = append(r.accounts[row.CustomerID], row.Currency)
		}
	}
	return r.accounts, nil
}

// allowanceDefs loads the merchant's catalog allowance definitions once per
// lineReads batch so callers checking multiple currencies never re-query them.
func (r *lineReads) allowanceDefs(ctx context.Context, q *gen.Queries) ([]allowances.Definition, error) {
	if !r.defsLoaded {
		defs, err := allowances.Definitions(ctx, q, r.merchant)
		if err != nil {
			return nil, err
		}
		r.defs = defs
		r.defsLoaded = true
	}
	return r.defs, nil
}

// allowanceCredit is what the customer's credit allowances in currency hold
// beside its balance (Service.allowanceCredit): every customer's in one read.
func (r *lineReads) allowanceCredit(ctx context.Context, s *Service, q *gen.Queries, customer uuid.UUID, currency string) (int64, error) {
	defs, err := r.allowanceDefs(ctx, q)
	if err != nil {
		return 0, err
	}
	unitDefs := creditDefs(defs, currency)
	if len(unitDefs) == 0 {
		return 0, nil
	}
	if !r.named(customer) {
		out, err := s.allowanceCreditDefs(ctx, q, r.merchant, unitDefs, []uuid.UUID{customer}, currency, s.now())
		return out[customer].held(), err
	}
	credit, ok := r.credit[currency]
	if !ok {
		if credit, err = s.allowanceCreditDefs(ctx, q, r.merchant, unitDefs, r.customers, currency, s.now()); err != nil {
			return 0, err
		}
		if r.credit == nil {
			r.credit = map[string]map[uuid.UUID]windowCredit{}
		}
		r.credit[currency] = credit
	}
	return credit[customer].held(), nil
}

// MerchantLimits are the limits of the merchant in context; none without
// settings.
func (s *Service) MerchantLimits(ctx context.Context) ([]allowances.Definition, error) {
	settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
	if errors.Is(err, merchantconfig.ErrNoSettings) {
		return nil, nil
	}
	return settings.LimitDefinitions(), err
}
