package service

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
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

// CreateWalletGrant grants prepaid credit to one customer, reporting any
// validation param without a batch prefix.
func (s *Service) CreateWalletGrant(ctx context.Context, item billing.CreateCreditGrantParams) (*billing.CreditGrant, error) {
	grants, err := s.CreateWalletGrants(ctx, []billing.CreateCreditGrantParams{item})
	if err != nil {
		return nil, apperr.StripSingleItemParam(err)
	}
	return &grants[0], nil
}

// CreateWalletGrants grants 1 to billing.MaxBatchItems customers prepaid
// credit, all or none, in one transaction; the answer is in request order.
// Each grant is idempotent on its customer and SourceID: an identical retry
// answers it Replayed, a changed one refuses the batch. Credit repays
// outstanding owed first.
func (s *Service) CreateWalletGrants(ctx context.Context, items []billing.CreateCreditGrantParams) ([]billing.CreditGrant, error) {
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
	var allProductIDs []uuid.UUID
	productIDSeen := map[uuid.UUID]bool{}
	needMeters := false
	for i, item := range items {
		dep, err := s.buildWalletGrantDeposit(ctx, i, item, seen)
		if err != nil {
			return nil, err
		}
		for _, pid := range dep.ApplicableProductIDs {
			if !productIDSeen[pid] {
				productIDSeen[pid] = true
				allProductIDs = append(allProductIDs, pid)
			}
		}
		if len(dep.ApplicableMeterKeys) > 0 {
			needMeters = true
		}
		deposits[i] = dep
	}
	if err := s.validateWalletGrantScopeRefs(ctx, deposits, allProductIDs, needMeters); err != nil {
		return nil, err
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
	out := make([]billing.CreditGrant, len(trxs))
	if len(trxs) == 0 {
		return out, nil
	}
	ids := make([]billing.CreditGrantID, len(trxs))
	for i, trx := range trxs {
		ids[i] = billing.CreditGrantID(trx.ID)
	}
	page, err := s.ledgerService().ListWalletGrants(ctx, billing.CreditGrantListParams{IDs: ids})
	if err != nil {
		return nil, err
	}
	byID := make(map[billing.CreditGrantID]billing.CreditGrant, len(page.Items))
	for _, grant := range page.Items {
		byID[grant.ID] = grant
	}
	for i, trx := range trxs {
		grant, ok := byID[billing.CreditGrantID(trx.ID)]
		if !ok {
			return nil, ledger.ErrWalletGrantNotFound
		}
		grant.Replayed = trx.Replayed
		out[i] = grant
	}
	return out, nil
}

func validateWalletGrantSource(source, sourceID string, param func(string) string) error {
	trimmedSource := strings.TrimSpace(source)
	if trimmedSource == "" {
		return apperr.Invalidf("source is required").WithParam(param("source"))
	}
	trimmedID := strings.TrimSpace(sourceID)
	if trimmedID == "" || len(sourceID) > maxSourceIDBytes {
		return apperr.Invalidf("source_id must contain 1 to %d bytes", maxSourceIDBytes).WithParam(param("source_id"))
	}
	// A credit allowance's grants and usage given back are the system's:
	// a caller's never takes their source or an allowance's key.
	switch {
	case strings.EqualFold(trimmedSource, allowances.CreditSource):
		return apperr.Invalidf("source %q is reserved for the grants credit allowances issue", allowances.CreditSource).WithParam(param("source"))
	case strings.EqualFold(trimmedSource, ledger.UsageReversal):
		return apperr.Invalidf("source %q is reserved for the usage given back to a customer", ledger.UsageReversal).WithParam(param("source"))
	case strings.EqualFold(trimmedSource, "credit_note"):
		return apperr.Invalidf("source %q is reserved for credit notes", "credit_note").WithParam(param("source"))
	case strings.HasPrefix(trimmedID, allowances.CreditSource+":"):
		return apperr.Invalidf("source_id prefix %q is reserved for the grants credit allowances issue", allowances.CreditSource+":").WithParam(param("source_id"))
	case strings.HasPrefix(trimmedID, "cn:"):
		return apperr.Invalidf("source_id prefix %q is reserved for credit notes", "cn:").WithParam(param("source_id"))
	case strings.EqualFold(trimmedSource, ledger.DuplicateRefundReturnSource):
		return apperr.Invalidf("source %q is reserved for duplicate refund returns", ledger.DuplicateRefundReturnSource).WithParam(param("source"))
	case strings.HasPrefix(trimmedID, ledger.DuplicateRefundReturnKeyPrefix):
		return apperr.Invalidf("source_id prefix %q is reserved for duplicate refund returns", ledger.DuplicateRefundReturnKeyPrefix).WithParam(param("source_id"))
	}
	return nil
}

func parseWalletGrantScope(item billing.CreateCreditGrantParams, param func(string) string) (ledger.GrantScope, error) {
	if len(item.ApplicableProductIDs) > ledger.MaxScopeItems {
		return ledger.GrantScope{}, apperr.Invalidf("applicable_product_ids accepts at most %d products", ledger.MaxScopeItems).WithParam(param("applicable_product_ids"))
	}
	var productUUIDs []uuid.UUID
	for _, pid := range item.ApplicableProductIDs {
		if pid.IsZero() {
			return ledger.GrantScope{}, apperr.Invalidf("applicable_product_ids must not contain a zero product_id").WithParam(param("applicable_product_ids"))
		}
		productUUIDs = append(productUUIDs, pid.UUID())
	}
	if len(item.ApplicableMeterKeys) > ledger.MaxScopeItems {
		return ledger.GrantScope{}, apperr.Invalidf("applicable_meter_keys accepts at most %d meters", ledger.MaxScopeItems).WithParam(param("applicable_meter_keys"))
	}
	for _, k := range item.ApplicableMeterKeys {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(k) != k {
			return ledger.GrantScope{}, apperr.Invalidf("applicable_meter_keys must not contain blank meter keys").WithParam(param("applicable_meter_keys"))
		}
		if k == "rated-spend" {
			return ledger.GrantScope{}, apperr.Invalidf("applicable_meter_keys must not name %q", "rated-spend").WithParam(param("applicable_meter_keys"))
		}
	}
	for _, o := range item.ApplicableOrigins {
		if !ledger.ValidInvoiceOrigin(o) {
			return ledger.GrantScope{}, apperr.Invalidf("applicable_origins contains invalid origin %q", o).WithParam(param("applicable_origins"))
		}
	}
	scope := ledger.CanonicalizeGrantScope(ledger.GrantScope{
		ProductIDs: productUUIDs,
		MeterKeys:  item.ApplicableMeterKeys,
		Origins:    item.ApplicableOrigins,
	})
	if len(scope.MeterKeys) > 0 && len(scope.Origins) > 0 && !slices.Contains(scope.Origins, billing.InvoiceOriginUsage) {
		return ledger.GrantScope{}, apperr.Invalidf("applicable_meter_keys requires applicable_origins to include %q", billing.InvoiceOriginUsage).WithParam(param("applicable_origins"))
	}
	return scope, nil
}

func (s *Service) buildWalletGrantDeposit(ctx context.Context, i int, item billing.CreateCreditGrantParams, seen map[[2]string]bool) (ledger.DepositParams, error) {
	param := func(field string) string { return apperr.ItemParam(i, field) }
	if item.CustomerID.IsZero() {
		return ledger.DepositParams{}, apperr.Invalidf("customer_id is required").WithParam(param("customer_id"))
	}
	if !item.Amount.Valid() || item.Amount.Sign() <= 0 {
		return ledger.DepositParams{}, apperr.Invalidf("amount must be positive").WithParam(param("amount"))
	}
	if err := validateWalletGrantSource(item.Source, item.SourceID, param); err != nil {
		return ledger.DepositParams{}, err
	}
	// Left out, a new grant is a grant and a replay matches what the grant
	// recorded (a deposit migrated as a purchase among them).
	var funding ledger.FundingSource
	switch item.FundingSource {
	case "":
	case billing.CreditGrantFundingGrant, billing.CreditGrantFundingPromotion, billing.CreditGrantFundingImport:
		funding = ledger.FundingSource(item.FundingSource)
	default:
		return ledger.DepositParams{}, apperr.Invalidf("funding_source must be grant, promotion or import").WithParam(param("funding_source"))
	}
	if item.Priority != nil && (*item.Priority < 0 || *item.Priority > ledger.MaxPriority) {
		return ledger.DepositParams{}, apperr.Invalidf("priority must be 0 to %d", ledger.MaxPriority).WithParam(param("priority"))
	}
	currency, err := s.balanceCurrency(ctx, param("currency"), string(item.Currency))
	if err != nil {
		return ledger.DepositParams{}, err
	}
	key, err := ledger.NewIdempotencyKey(ledger.OpDeposit, item.Source, item.SourceID)
	if err != nil {
		return ledger.DepositParams{}, apperr.Invalidf("%s", err.Error()).WithParam(param("source"))
	}
	sourceID := key.SourceID()
	if seen[[2]string{item.CustomerID.String(), sourceID}] {
		return ledger.DepositParams{}, apperr.Invalidf("customer %s names source_id %q twice", item.CustomerID, item.SourceID).WithParam(param("source_id"))
	}
	seen[[2]string{item.CustomerID.String(), sourceID}] = true
	customer := billing.CustomerID(item.CustomerID)
	invoker := strings.TrimSpace(item.Invoker)
	if invoker == "" {
		invoker = customer.String()
	}
	if len(invoker) > maxInvokerBytes {
		return ledger.DepositParams{}, apperr.Invalidf("invoker must contain at most %d bytes", maxInvokerBytes).WithParam(param("invoker"))
	}
	var expiresAt *time.Time
	if item.ExpiresAt != nil {
		v := item.ExpiresAt.UTC()
		expiresAt = &v
	}
	reg, err := s.registryFor(ctx, currency)
	if err != nil {
		return ledger.DepositParams{}, err
	}
	amount, err := moneyutil.ParseWire(reg, currency, item.Amount)
	if err != nil {
		return ledger.DepositParams{}, apperr.Invalidf("amount: %v", err).WithParam(param("amount"))
	}
	if amount <= 0 {
		return ledger.DepositParams{}, apperr.Invalidf("amount must be positive").WithParam(param("amount"))
	}
	scope, err := parseWalletGrantScope(item, param)
	if err != nil {
		return ledger.DepositParams{}, err
	}
	return ledger.DepositParams{
		CustomerID: &customer, Invoker: invoker, Currency: currency, Amount: amount,
		Source: key.Source(), SourceID: &sourceID, ExpiresAt: expiresAt, Description: item.Description,
		Funding: funding, Priority: item.Priority,
		ApplicableProductIDs: scope.ProductIDs, ApplicableMeterKeys: scope.MeterKeys, ApplicableOrigins: scope.Origins,
	}, nil
}

func (s *Service) validateWalletGrantScopeRefs(ctx context.Context, deposits []ledger.DepositParams, allProductIDs []uuid.UUID, needMeters bool) error {
	if len(allProductIDs) == 0 && !needMeters {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := s.rt.DB.Gen(ctx)
	if len(allProductIDs) > 0 {
		rows, err := q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: mid.UUID(), Ids: allProductIDs})
		if err != nil {
			return err
		}
		known := make(map[uuid.UUID]bool, len(rows))
		for _, row := range rows {
			known[row.ID] = true
		}
		for i, dep := range deposits {
			for _, pid := range dep.ApplicableProductIDs {
				if !known[pid] {
					return apperr.Invalidf("unknown product_id %s in applicable_product_ids", billing.ProductID(pid)).WithParam(apperr.ItemParam(i, "applicable_product_ids"))
				}
			}
		}
	}
	if needMeters {
		meters, err := q.ListCatalogMeters(ctx, mid.UUID())
		if err != nil {
			return err
		}
		known := make(map[string]bool, len(meters))
		for _, m := range meters {
			known[m.Key] = true
		}
		for i, dep := range deposits {
			for _, k := range dep.ApplicableMeterKeys {
				if !known[k] {
					return apperr.Invalidf("unknown meter key %q in applicable_meter_keys", k).WithParam(apperr.ItemParam(i, "applicable_meter_keys"))
				}
			}
		}
	}
	return nil
}

// ListWalletGrants lists wallet grants, newest first: those written. A staff
// or host read issues nothing a credit allowance owes.
func (s *Service) ListWalletGrants(ctx context.Context, params billing.CreditGrantListParams) (billing.ListPage[billing.CreditGrant], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.CreditGrant]{}, err
	}
	defer release()
	return s.ledgerService().ListWalletGrants(ctx, params)
}

// issueWalletCredit issues, in a transaction of its own, what the customer's
// credit allowances in unit ("": every unit one names) owe it now: the
// customer's own read of its wallet uses the window now falls in
// (ledger.Book.IssueCredit). An ended window's credit past its lapse lapses
// first, as the expiry pass would, so the read never counts it beside the
// next window's. What is due is read first without writing or locking, so a
// read that owes and lapses nothing, as most do, takes no spend lock and
// queues behind no posting. The units lock comes before the customer's.
func (s *Service) issueWalletCredit(ctx context.Context, customer billing.CustomerID, unit string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	defs, err := allowances.Definitions(ctx, s.rt.DB.Gen(ctx), mid.UUID())
	if err != nil {
		return err
	}
	var units []string
	for _, d := range defs {
		if d.Credit() && (unit == "" || d.Currency == unit) && !slices.Contains(units, d.Currency) {
			units = append(units, d.Currency)
		}
	}
	slices.Sort(units)
	now := s.now()
	var due []string
	lapse := map[string]bool{}
	for _, u := range units {
		owed, lapsed, err := s.ledgerService().CreditDue(ctx, customer, u, now)
		if err != nil {
			return err
		}
		if owed > 0 || lapsed {
			due, lapse[u] = append(due, u), lapsed
		}
	}
	if len(due) == 0 {
		return nil
	}
	return s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		book := ledger.NewBook(gen.New(tx), mid.UUID(), s.now)
		for _, u := range due {
			if _, err := book.UnitScale(ctx, u); err != nil {
				return err
			}
		}
		for _, u := range due {
			if lapse[u] {
				if _, err := book.ExpireLapsed(ctx, customer.UUID(), u); err != nil {
					return err
				}
			}
			if err := book.IssueCredit(ctx, customer.UUID(), u, true); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetWalletGrant reads one wallet grant.
func (s *Service) GetWalletGrant(ctx context.Context, id billing.CreditGrantID) (*billing.CreditGrant, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.ledgerService().GetWalletGrant(ctx, id.UUID())
}

// ListWalletTransactions lists a customer's ledger in one currency, newest
// first.
func (s *Service) ListWalletTransactions(ctx context.Context, customer billing.CustomerID, params billing.CreditTransactionListParams) (billing.ListPage[billing.CreditTransaction], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.CreditTransaction]{}, err
	}
	defer release()
	if params.IDs == nil {
		currency, err := s.balanceCurrency(ctx, "currency", string(params.Currency))
		if err != nil {
			return billing.ListPage[billing.CreditTransaction]{}, err
		}
		params.Currency = catalog.Currency(currency)
	}
	return s.ledgerService().ListWalletTransactions(ctx, customer, params)
}
