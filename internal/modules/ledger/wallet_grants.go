package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-rails/openrails/catalog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

var ErrWalletGrantNotFound = errors.New("wallet grant not found")

// walletGrantFromRow reads a grant's status from its columns, in
// billing.CreditGrantStatus's order.
func walletGrantFromRow(reg currency.Registry, row gen.GetWalletGrantRow, now time.Time) (billing.CreditGrant, error) {
	state := billing.CreditGrantActive
	switch {
	case row.VoidedAt != nil && !row.VoidedAt.After(now):
		state = billing.CreditGrantVoided
	case row.Remaining <= 0 && row.Refunded > 0 && row.Spent == 0 && row.Expired == 0:
		state = billing.CreditGrantRefunded
	case row.ExpiresAt != nil && !row.ExpiresAt.After(now):
		state = billing.CreditGrantExpired
	case row.Remaining <= 0:
		state = billing.CreditGrantSpent
	case row.EffectiveAt.After(now):
		state = billing.CreditGrantScheduled
	}
	w := moneyutil.Wire{Reg: reg}
	var paidCurrency *catalog.Currency
	paidAmount := catalog.Decimal("0")
	if row.PaidCurrency != nil {
		c := catalog.Currency(*row.PaidCurrency)
		paidCurrency = &c
		paidAmount = w.Amount(row.PaidAmount, *row.PaidCurrency)
	} else if row.PaidAmount != 0 {
		paidAmount = w.Amount(row.PaidAmount, row.Currency)
	}
	var applicableProducts []billing.ProductID
	if len(row.ApplicableProductIds) > 0 {
		applicableProducts = make([]billing.ProductID, len(row.ApplicableProductIds))
		for i, id := range row.ApplicableProductIds {
			applicableProducts[i] = billing.ProductID(id)
		}
	}
	var applicableMeters []string
	if len(row.ApplicableMeterKeys) > 0 {
		applicableMeters = append([]string(nil), row.ApplicableMeterKeys...)
	}
	var applicableOrigins []billing.InvoiceOrigin
	if len(row.ApplicableOrigins) > 0 {
		applicableOrigins = make([]billing.InvoiceOrigin, len(row.ApplicableOrigins))
		for i, o := range row.ApplicableOrigins {
			applicableOrigins[i] = billing.InvoiceOrigin(o)
		}
	}
	out := billing.CreditGrant{ID: billing.CreditGrantID(row.ID), CustomerID: billing.CustomerID(row.CustomerID), Currency: catalog.Currency(row.Currency),
		Amount: w.Amount(row.Amount, row.Currency), SpentAmount: w.Amount(row.Spent, row.Currency), RemainingAmount: w.Amount(row.Remaining, row.Currency),
		ExpiredAmount: w.Amount(row.Expired, row.Currency), RefundedAmount: w.Amount(row.Refunded, row.Currency), Priority: int(row.Priority), Status: state,
		FundingSource: billing.CreditFundingSource(row.FundingSource), PaidAmount: paidAmount, PaidCurrency: paidCurrency,
		SourceID: sourceRef(FundingSource(row.FundingSource), row.SourceID), Description: row.Description,
		ApplicableProductIDs: applicableProducts, ApplicableMeterKeys: applicableMeters, ApplicableOrigins: applicableOrigins,
		EffectiveAt: row.EffectiveAt, ExpiresAt: row.ExpiresAt, VoidedAt: row.VoidedAt, CreatedAt: row.CreatedAt}
	return out, w.Err
}

// ListWalletGrants lists a customer's wallet grants, newest first.
func (s *Service) ListWalletGrants(ctx context.Context, params billing.CreditGrantListParams) (billing.ListPage[billing.CreditGrant], error) {
	if s == nil || s.db == nil {
		return billing.ListPage[billing.CreditGrant]{}, fmt.Errorf("money service not initialized")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.CreditGrant]{}, err
	}
	if params.IDs != nil {
		listed, err := s.db.Gen(ctx).ListWalletGrantsByIDs(ctx, gen.ListWalletGrantsByIDsParams{MerchantID: mid.UUID(), Ids: uuidutil.Of(params.IDs)})
		if err != nil {
			return billing.ListPage[billing.CreditGrant]{}, err
		}
		rows := make([]gen.GetWalletGrantRow, len(listed))
		for i, row := range listed {
			rows[i] = gen.GetWalletGrantRow(row)
		}
		reg, err := s.grantRegistry(ctx, mid.UUID(), rows)
		if err != nil {
			return billing.ListPage[billing.CreditGrant]{}, err
		}
		var page billing.ListPage[billing.CreditGrant]
		for _, row := range rows {
			grant, err := walletGrantFromRow(reg, row, s.now())
			if err != nil {
				return billing.ListPage[billing.CreditGrant]{}, err
			}
			page.Items = append(page.Items, grant)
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
		stored := storedSourceID(params.SourceID)
		sourceID = &stored
	}
	listed, err := s.db.Gen(ctx).ListCustomerWalletGrants(ctx, gen.ListCustomerWalletGrantsParams{
		MerchantID: mid.UUID(), CustomerID: params.CustomerID.UUID(), Currency: currency, SourceID: sourceID,
		AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit),
	})
	if err != nil {
		return billing.ListPage[billing.CreditGrant]{}, err
	}
	rows := make([]gen.GetWalletGrantRow, len(listed))
	for i, row := range listed {
		rows[i] = gen.GetWalletGrantRow(row)
	}
	reg, err := s.grantRegistry(ctx, mid.UUID(), rows)
	if err != nil {
		return billing.ListPage[billing.CreditGrant]{}, err
	}
	now := s.now()
	grants := make([]billing.CreditGrant, 0, len(rows))
	for _, row := range rows {
		grant, err := walletGrantFromRow(reg, row, now)
		if err != nil {
			return billing.ListPage[billing.CreditGrant]{}, err
		}
		grants = append(grants, grant)
	}
	return pagination.Cut(grants, limit, func(g billing.CreditGrant) any {
		return pagination.TimeID{At: g.CreatedAt, ID: g.ID.UUID()}
	}), nil
}

// grantRegistry is the registry rows' amounts read in: the merchant's, and
// when a row is in a unit its configuration does not declare (yet, as a
// restored merchant's), that unit at the scale its grants were written at.
func (s *Service) grantRegistry(ctx context.Context, merchantID uuid.UUID, rows []gen.GetWalletGrantRow) (currency.Registry, error) {
	reg, err := merchantconfig.NewStore(s.db).Registry(ctx)
	if err != nil {
		return reg, err
	}
	for _, row := range rows {
		if _, ok := reg.Lookup(row.Currency); !ok {
			return merchantconfig.WithCountedUnits(ctx, s.db.Gen(ctx), merchantID, reg)
		}
	}
	return reg, nil
}

// GetWalletGrant reads one of a customer's wallet grants.
func (s *Service) GetWalletGrant(ctx context.Context, grantID uuid.UUID) (*billing.CreditGrant, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.db.Gen(ctx).GetWalletGrant(ctx, gen.GetWalletGrantParams{MerchantID: mid.UUID(), ID: grantID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrWalletGrantNotFound
	}
	if err != nil {
		return nil, err
	}
	reg, err := s.grantRegistry(ctx, mid.UUID(), []gen.GetWalletGrantRow{row})
	if err != nil {
		return nil, err
	}
	grant, err := walletGrantFromRow(reg, row, s.now())
	if err != nil {
		return nil, err
	}
	return &grant, nil
}

// storedSourceID is a source id as a WalletGrant shows it, as it is stored:
// a payment's reference is its bare id (sourceRef).
func storedSourceID(ref string) string {
	if id, err := billing.ParsePaymentID(ref); err == nil {
		return id.UUID().String()
	}
	return ref
}

// sourceRef is a grant's source id, a bought grant's prefixed as its payment's,
// or nil when it has none.
func sourceRef(funding FundingSource, id *string) *string {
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
