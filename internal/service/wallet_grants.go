package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

var ErrWalletGrantNotFound = ledger.ErrWalletGrantNotFound

// maxSourceIDBytes bounds a caller's source_id, as the tables holding it do;
// maxInvokerBytes its invoker, as wallet_grants does.
const (
	maxSourceIDBytes = 255
	maxInvokerBytes  = 512
)

// CreateWalletGrants grants 1 to billing.MaxBatchItems customers prepaid
// credit, all or none, in one transaction; the answer is in request order.
// Each grant is idempotent on its customer and SourceID: an identical retry
// answers it Replayed, a changed one refuses the batch. Credit repays
// outstanding owed first.
func (s *Service) CreateWalletGrants(ctx context.Context, items []billing.CreateWalletGrantParams) ([]billing.WalletGrant, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if len(items) == 0 || len(items) > billing.MaxBatchItems {
		return nil, apperr.Invalidf("items must hold 1 to %d grants", billing.MaxBatchItems).WithParam("items")
	}
	deposits := make([]ledger.DepositParams, len(items))
	seen := make(map[[2]string]bool, len(items))
	for i, item := range items {
		param := func(field string) string { return apperr.ItemParam(i, field) }
		if item.CustomerID.IsZero() {
			return nil, apperr.Invalidf("customer_id is required").WithParam(param("customer_id"))
		}
		if !item.Amount.Valid() || item.Amount.Sign() <= 0 {
			return nil, apperr.Invalidf("amount must be positive").WithParam(param("amount"))
		}
		if strings.TrimSpace(item.Source) == "" {
			return nil, apperr.Invalidf("source is required").WithParam(param("source"))
		}
		if strings.TrimSpace(item.SourceID) == "" || len(item.SourceID) > maxSourceIDBytes {
			return nil, apperr.Invalidf("source_id must contain 1 to %d bytes", maxSourceIDBytes).WithParam(param("source_id"))
		}
		// Left out, a new grant is a grant and a replay matches what the grant
		// recorded (a deposit migrated as a purchase among them).
		var funding ledger.FundingSource
		switch item.FundingSource {
		case "":
		case billing.WalletGrantFundingGrant, billing.WalletGrantFundingPromotion, billing.WalletGrantFundingImport:
			funding = ledger.FundingSource(item.FundingSource)
		default:
			return nil, apperr.Invalidf("funding_source must be grant, promotion or import").WithParam(param("funding_source"))
		}
		if item.Priority != nil && (*item.Priority < 0 || *item.Priority > ledger.MaxPriority) {
			return nil, apperr.Invalidf("priority must be 0 to %d", ledger.MaxPriority).WithParam(param("priority"))
		}
		currency, err := s.balanceCurrency(ctx, param("currency"), string(item.Currency))
		if err != nil {
			return nil, err
		}
		key, err := ledger.NewIdempotencyKey(ledger.OpDeposit, item.Source, item.SourceID)
		if err != nil {
			return nil, apperr.Invalidf("%s", err.Error()).WithParam(param("source"))
		}
		sourceID := key.SourceID()
		if seen[[2]string{item.CustomerID.String(), sourceID}] {
			return nil, apperr.Invalidf("customer %s names source_id %q twice", item.CustomerID, item.SourceID).WithParam(param("source_id"))
		}
		seen[[2]string{item.CustomerID.String(), sourceID}] = true
		customer := billing.CustomerID(item.CustomerID)
		invoker := strings.TrimSpace(item.Invoker)
		if invoker == "" {
			invoker = customer.String()
		}
		if len(invoker) > maxInvokerBytes {
			return nil, apperr.Invalidf("invoker must contain at most %d bytes", maxInvokerBytes).WithParam(param("invoker"))
		}
		var expiresAt *time.Time
		if item.ExpiresAt != nil {
			v := item.ExpiresAt.UTC()
			expiresAt = &v
		}
		reg, err := s.priceRegistryFor(ctx, currency)
		if err != nil {
			return nil, err
		}
		amount, err := moneyutil.ParseWireIn(reg, currency, item.Amount)
		if err != nil {
			return nil, apperr.Invalidf("amount: %v", err).WithParam(param("amount"))
		}
		if amount <= 0 {
			return nil, apperr.Invalidf("amount must be positive").WithParam(param("amount"))
		}
		deposits[i] = ledger.DepositParams{
			CustomerID: &customer, Invoker: invoker, Currency: currency, Amount: amount,
			Source: key.Source(), SourceID: &sourceID, ExpiresAt: expiresAt, Description: item.Description,
			Funding: funding, Priority: item.Priority,
		}
	}
	trxs, err := s.ledgerService().DepositBatch(ctx, deposits)
	var refused *ledger.DepositItemError
	if errors.As(err, &refused) && errors.Is(refused.Err, ledger.ErrIdempotencyKeyReused) {
		return nil, apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, refused.Err.Error()).WithParam(apperr.ItemParam(refused.Index, "source_id"))
	}
	var invalid *apperr.Error
	if errors.As(err, &refused) && errors.As(refused.Err, &invalid) && invalid.Param != "" {
		return nil, invalid.WithParam(apperr.ItemParam(refused.Index, invalid.Param))
	}
	if err != nil {
		return nil, err
	}
	out := make([]billing.WalletGrant, len(trxs))
	for i, trx := range trxs {
		grant, err := s.ledgerService().GetWalletGrant(ctx, trx.ID)
		if err != nil {
			return nil, err
		}
		grant.Replayed = trx.Replayed
		out[i] = *grant
	}
	return out, nil
}

// ListWalletGrants lists wallet grants, newest first.
func (s *Service) ListWalletGrants(ctx context.Context, params billing.WalletGrantListParams) (billing.ListPage[billing.WalletGrant], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.WalletGrant]{}, err
	}
	defer release()
	return s.ledgerService().ListWalletGrants(ctx, params)
}

// GetWalletGrant reads one wallet grant.
func (s *Service) GetWalletGrant(ctx context.Context, id billing.WalletGrantID) (*billing.WalletGrant, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.ledgerService().GetWalletGrant(ctx, id.UUID())
}

// ListWalletTransactions lists a customer's ledger in one currency, newest
// first.
func (s *Service) ListWalletTransactions(ctx context.Context, customer billing.CustomerID, params billing.WalletTransactionListParams) (billing.ListPage[billing.WalletTransaction], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.WalletTransaction]{}, err
	}
	defer release()
	if params.IDs == nil {
		currency, err := s.balanceCurrency(ctx, "currency", string(params.Currency))
		if err != nil {
			return billing.ListPage[billing.WalletTransaction]{}, err
		}
		params.Currency = catalog.Currency(currency)
	}
	return s.ledgerService().ListWalletTransactions(ctx, customer, params)
}
