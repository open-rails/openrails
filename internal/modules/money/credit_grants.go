package money

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"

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

var (
	ErrCreditGrantNotFound    = errors.New("credit_grant_not_found")
	ErrCreditGrantUnavailable = errors.New("credit_grant_unavailable")
	ErrCreditGrantHeld        = errors.New("credit_grant_held")
)

// creditGrantFromRow reads a lot's state from its columns, in
// billing.CreditGrantState's order.
func creditGrantFromRow(row gen.GetCreditGrantRow, now time.Time) billing.CreditGrant {
	refunded := row.Refunded - row.Refunding
	state := billing.CreditGrantActive
	switch {
	case row.RevokedAt != nil:
		state = billing.CreditGrantRevoked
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
		Amount: row.Units, SpentAmount: row.Spent, RemainingAmount: row.Remaining, RevokedAmount: row.Revoked,
		ExpiredAmount: row.Expired, RefundedAmount: refunded, RefundingAmount: row.Refunding, State: state,
		FundingSource: billing.CreditFundingSource(row.FundingSource), PaidAmount: row.PaidAmount, PaidCurrency: paidCurrency,
		SourceID: sourceRef(credits.FundingSource(row.FundingSource), row.SourceID), Description: row.Description,
		StartsAt: row.StartsAt, ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt,
		RevokedAt: row.RevokedAt, RevokeReason: row.RevokeReason}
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

// RevokeCreditGrant removes the unspent remainder under the customer money lock,
// respecting the same durable reservation total as admission and spending.
// idempotencyKey, when set, is the caller's key for this revocation: a retry
// under it replays, even after the grant was reinstated. actor is the staff
// subject the revoke event names, "" for none.
func (s *MoneyService) RevokeCreditGrant(ctx context.Context, grantID uuid.UUID, reason, idempotencyKey, actor string) (*billing.CreditGrant, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	if grantID == uuid.Nil {
		return nil, ErrCreditGrantNotFound
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || utf8.RuneCountInString(reason) > 500 {
		return nil, fmt.Errorf("reason is required (maximum 500 characters)")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	args := gen.GetCreditGrantParams{MerchantID: mid.UUID(), ID: grantID}
	// The grant names its customer, whose money lock the revocation takes.
	addressed, err := s.db.Gen(ctx).GetCreditGrant(ctx, args)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCreditGrantNotFound
	}
	if err != nil {
		return nil, err
	}
	// Without a key, a revoked grant replays and one with nothing left is
	// refused here; under a key, the command first finds its own replay.
	if current := creditGrantFromRow(addressed, s.now()); idempotencyKey == "" {
		if current.State == billing.CreditGrantRevoked {
			current.Replayed = true
			return &current, nil
		}
		if current.State == billing.CreditGrantExpired || current.RemainingAmount <= 0 {
			lot, err := s.db.Gen(ctx).GetCreditLot(ctx, gen.GetCreditLotParams{MerchantID: mid.UUID(), ID: grantID})
			if err != nil {
				return nil, err
			}
			if lot.UnitsRefunding > 0 {
				return nil, ErrCreditGrantHeld
			}
			return nil, ErrCreditGrantUnavailable
		}
	}
	// The caller's key names one revocation; without one, a grant reinstated
	// since its last revocation is revoked anew.
	key := "credit-revoke:" + grantID.String()
	terms := struct{ Reason string }{reason}
	var command destructive.Command
	if idempotencyKey != "" {
		command, err = destructive.CommandFromContextExplicit(ctx, destructive.RevokeCredit, grantID.String(), key+":key:"+idempotencyKey, terms)
	} else {
		if last, lerr := s.db.Gen(ctx).GetLatestCreditGrantEvent(ctx, gen.GetLatestCreditGrantEventParams{MerchantID: mid.UUID(), CreditGrantID: grantID}); lerr == nil {
			key += ":after:" + last.ID.String()
		} else if !errors.Is(lerr, pgx.ErrNoRows) {
			return nil, lerr
		}
		command, err = destructive.CommandFromContext(ctx, destructive.RevokeCredit, grantID.String(), key, terms)
	}
	if err != nil {
		return nil, err
	}
	customer := addressed.CustomerID
	var result *billing.CreditGrant
	err = destructive.RunLocal(ctx, s.db, s.destructiveAdmissions, command, func(ctx context.Context, _ pgx.Tx, txDB *db.DB) (bool, error) {
		changed := false
		err := func() error {

			q := txDB.Gen(ctx)
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customer}); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrCreditGrantNotFound
				}
				return err
			}
			row, err := q.GetCreditGrant(ctx, args)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCreditGrantNotFound
			}
			if err != nil {
				return err
			}
			current := creditGrantFromRow(row, s.now())
			// A revoked grant, or a revocation its key already made, replays.
			if action, ok := destructive.ActionFromContext(ctx); current.State == billing.CreditGrantRevoked || ok && action.State == destructive.StateSucceeded {
				current.Replayed = true
				result = &current
				return nil
			}
			lot, err := q.GetCreditLot(ctx, gen.GetCreditLotParams{MerchantID: mid.UUID(), ID: grantID})
			if err != nil {
				return err
			}
			// A refund of the lot's payment in flight settles first.
			if lot.UnitsRefunding > 0 {
				return ErrCreditGrantHeld
			}
			if current.State == billing.CreditGrantExpired || current.RemainingAmount <= 0 {
				return ErrCreditGrantUnavailable
			}
			// The customer's usage and running charges are spend the lots
			// funded: they post before the remainder is read.
			if err := s.settleRunningCharges(ctx, q, mid.UUID(), customer, row.Unit); err != nil {
				return err
			}
			if row, err = q.GetCreditGrant(ctx, args); err != nil {
				return err
			}
			if current = creditGrantFromRow(row, s.now()); current.RemainingAmount <= 0 {
				return ErrCreditGrantUnavailable
			}
			bal, err := s.deriveBalance(ctx, q, mid.UUID(), customer, row.Unit)
			if err != nil {
				return err
			}
			if current.RemainingAmount > bal.Balance {
				return ErrCreditGrantUnavailable
			}
			changed = true
			if _, err := s.creditLots(q, mid.UUID()).Revoke(ctx, grantID, reason, actor, time.Time{}); err != nil {
				return err
			}
			updated, err := q.GetCreditGrant(ctx, args)
			if err != nil {
				return err
			}
			revoked := creditGrantFromRow(updated, s.now())
			result = &revoked
			return nil
		}()
		return changed, err
	})
	return result, err
}

// ReinstateCreditGrant reverses a grant's revocation under the customer's money
// lock: the units the revocation froze return to its balance and their money
// to deferral. Reinstating a live grant returns it with Replayed set, as does
// a retry under idempotencyKey, even after a later revocation. actor is the
// staff subject the event names, "" for none.
func (s *MoneyService) ReinstateCreditGrant(ctx context.Context, grantID uuid.UUID, reason, idempotencyKey, actor string) (*billing.CreditGrant, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	if grantID == uuid.Nil {
		return nil, ErrCreditGrantNotFound
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || utf8.RuneCountInString(reason) > 500 {
		return nil, fmt.Errorf("reason is required (maximum 500 characters)")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	args := gen.GetCreditGrantParams{MerchantID: mid.UUID(), ID: grantID}
	addressed, err := s.db.Gen(ctx).GetCreditGrant(ctx, args)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCreditGrantNotFound
	}
	if err != nil {
		return nil, err
	}
	var result *billing.CreditGrant
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: addressed.CustomerID}); err != nil {
			return err
		}
		row, err := q.GetCreditGrant(ctx, args)
		if err != nil {
			return err
		}
		made := false
		if idempotencyKey != "" {
			_, kerr := q.GetCreditGrantEventByKey(ctx, gen.GetCreditGrantEventByKeyParams{MerchantID: mid.UUID(), CreditGrantID: grantID, RequestKey: idempotencyKey})
			if kerr != nil && !errors.Is(kerr, pgx.ErrNoRows) {
				return kerr
			}
			made = kerr == nil
		}
		if made || row.RevokedAt == nil {
			current := creditGrantFromRow(row, s.now())
			current.Replayed = true
			result = &current
			return nil
		}
		// Reinstating a lapsed lot would only expire it again.
		if row.ExpiresAt != nil && !row.ExpiresAt.After(s.now()) {
			return ErrCreditGrantUnavailable
		}
		lot, err := q.GetCreditLot(ctx, gen.GetCreditLotParams{MerchantID: mid.UUID(), ID: grantID})
		if err != nil {
			return err
		}
		// A pending refund of a revoked lot takes its revoked units when it
		// settles: they stay revoked until then.
		if lot.PaymentID != nil {
			pending, err := q.GetPurchasedCreditPendingRefunds(ctx, gen.GetPurchasedCreditPendingRefundsParams{MerchantID: mid.UUID(), PaymentID: *lot.PaymentID})
			if err != nil {
				return err
			}
			if pending > 0 {
				return ErrCreditGrantHeld
			}
		}
		if _, err := s.creditLots(q, mid.UUID()).Reinstate(ctx, grantID, reason, actor, idempotencyKey); err != nil {
			return err
		}
		if row, err = q.GetCreditGrant(ctx, args); err != nil {
			return err
		}
		reinstated := creditGrantFromRow(row, s.now())
		result = &reinstated
		return nil
	})
	return result, err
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
