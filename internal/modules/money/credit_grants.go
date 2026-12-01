package money

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-rails/openrails/catalog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/money/credits"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

var ErrCreditGrantNotFound = errors.New("credit_grant_not_found")

// creditGrantFromRow reads a lot's state from its columns, in
// billing.CreditGrantState's order.
func creditGrantFromRow(row gen.GetCreditGrantRow, now time.Time) billing.CreditGrant {
	refunded := row.Refunded - row.Refunding
	state := billing.CreditGrantActive
	switch {
	case row.Credited == 0:
		state = billing.CreditGrantPending
	case row.Refunding > 0:
		state = billing.CreditGrantRefundPending
	case row.Remaining <= 0 && refunded > 0 && row.Spent == 0 && row.Expired == 0:
		state = billing.CreditGrantRefunded
	case row.ExpiresAt != nil && !row.ExpiresAt.After(now):
		state = billing.CreditGrantExpired
	case row.Remaining <= 0:
		state = billing.CreditGrantSpent
	case row.StartsAt.After(now):
		state = billing.CreditGrantScheduled
	}
	var paidCurrency *catalog.Currency
	if row.PaidCurrency != nil {
		c := catalog.Currency(*row.PaidCurrency)
		paidCurrency = &c
	}
	return billing.CreditGrant{ID: billing.CreditGrantID(row.ID), CustomerID: billing.CustomerID(row.CustomerID), Currency: catalog.Currency(row.Unit),
		Amount: row.Units, SpentAmount: row.Spent, RemainingAmount: row.Remaining,
		ExpiredAmount: row.Expired, RefundedAmount: refunded, RefundingAmount: row.Refunding, State: state,
		FundingSource: billing.CreditFundingSource(row.FundingSource), PaidAmount: row.PaidAmount, PaidCurrency: paidCurrency,
		SourceID: sourceRef(credits.FundingSource(row.FundingSource), row.SourceID), Description: row.Description,
		StartsAt: row.StartsAt, ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt}
}

// ListCreditGrants lists a customer's credit grants, newest first.
func (s *MoneyService) ListCreditGrants(ctx context.Context, params billing.CreditGrantListParams) (billing.ListPage[billing.CreditGrant], error) {
	if s == nil || s.db == nil {
		return billing.ListPage[billing.CreditGrant]{}, fmt.Errorf("money service not initialized")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.CreditGrant]{}, err
	}
	if params.IDs != nil {
		rows, err := s.db.Gen(ctx).ListCreditGrantsByIDs(ctx, gen.ListCreditGrantsByIDsParams{MerchantID: mid.UUID(), Ids: uuidutil.Of(params.IDs)})
		if err != nil {
			return billing.ListPage[billing.CreditGrant]{}, err
		}
		var page billing.ListPage[billing.CreditGrant]
		for _, row := range rows {
			page.Items = append(page.Items, creditGrantFromRow(gen.GetCreditGrantRow(row), s.now()))
		}
		return page, nil
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return billing.ListPage[billing.CreditGrant]{}, err
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return billing.ListPage[billing.CreditGrant]{}, err
	}
	var currency, sourceID *string
	if params.Currency != "" {
		code := normalizeCurrency(string(params.Currency))
		currency = &code
	}
	if params.SourceID != "" {
		sourceID = &params.SourceID
	}
	rows, err := s.db.Gen(ctx).ListCustomerCreditGrants(ctx, gen.ListCustomerCreditGrantsParams{
		MerchantID: mid.UUID(), CustomerID: params.CustomerID.UUID(), Currency: currency, SourceID: sourceID,
		AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit),
	})
	if err != nil {
		return billing.ListPage[billing.CreditGrant]{}, err
	}
	now := s.now()
	grants := make([]billing.CreditGrant, 0, len(rows))
	for _, row := range rows {
		grants = append(grants, creditGrantFromRow(gen.GetCreditGrantRow(row), now))
	}
	return pagination.Cut(grants, limit, func(g billing.CreditGrant) any {
		return pagination.TimeID{At: g.CreatedAt, ID: g.ID.UUID()}
	}), nil
}

// GetCreditGrant reads one of a customer's credit grants.
func (s *MoneyService) GetCreditGrant(ctx context.Context, grantID uuid.UUID) (*billing.CreditGrant, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.db.Gen(ctx).GetCreditGrant(ctx, gen.GetCreditGrantParams{MerchantID: mid.UUID(), ID: grantID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCreditGrantNotFound
	}
	if err != nil {
		return nil, err
	}
	grant := creditGrantFromRow(row, s.now())
	return &grant, nil
}

// sourceRef is a lot's source id, a bought lot's prefixed as its payment's,
// or nil when it has none.
func sourceRef(funding credits.FundingSource, id *string) *string {
	if id == nil {
		return nil
	}
	ref := *id
	if funding.Paid() {
		if u, err := uuid.Parse(*id); err == nil {
			ref = billing.PaymentID(u).String()
		}
	}
	return &ref
}

// fundChange defers the price of change a charge paid beyond its invoice, a
// lot recorded before its payment, from that payment. nil change is none.
func (s *MoneyService) fundChange(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, change *models.MoneyTransaction, paymentID uuid.UUID) error {
	if change == nil {
		return nil
	}
	payment, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: merchantID, ID: paymentID})
	if err != nil {
		return fmt.Errorf("load the change's payment: %w", err)
	}
	if err := s.creditLots(q, merchantID).Fund(ctx, change.ID, payment); err != nil {
		return fmt.Errorf("defer the change's price: %w", err)
	}
	return nil
}
