package checkout

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
)

// SettleSolanaTransfer is the only path that settles a transfer on a Solana
// Pay purchase's reference. Under the customer's and the collection's locks
// it classifies the transfer and credits the purchase when the transfer pays
// it: its payment is the record. Money it does not credit (late, short,
// another asset, a second transfer, one that settled another collection, one
// that could not settle) is a record of the merchant's
// consistency.ledger.unbooked finding, keyed by the transfer; an ignored
// transfer is not recorded. A transfer already credited here or already
// recorded is settled already: it is never credited or raised again. The only
// errors returned are ones worth retrying; anything that would fail the same
// way again is recorded instead, so one bad transfer never blocks the
// reference.
func (s *Collector) SettleSolanaTransfer(ctx context.Context, collectionID uuid.UUID, t solanamodule.ObservedTransfer) (*solanamodule.Receipt, error) {
	if s == nil || s.deps == nil || s.deps.db == nil {
		return nil, errors.New("purchase settlement database unavailable")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var out *solanamodule.Receipt
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		unlocked, err := q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: collectionID})
		if err != nil {
			return err
		}
		// The customer first, as every spend of theirs locks it.
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: unlocked.CustomerID}); err != nil {
			return err
		}
		w, row, err := solanamodule.LockWatch(ctx, d, collectionID)
		if err != nil {
			return err
		}
		if w.Kind != solanamodule.ReferencePurchase {
			return fmt.Errorf("solana collection %s is not a purchase", collectionID)
		}
		session := &row
		state, err := collectionRailState(session)
		if err != nil {
			return err
		}
		now := s.now()
		receipt := solanamodule.Receipt{
			Reference: w.Reference, Signature: t.Signature, SessionID: session.ID,
			Recipient: getStringField(state, "recipient"), TokenMint: getStringField(state, "token_mint"),
			ExpectedAmount: getUint64Field(state, "token_amount"),
			ReceivedAmount: t.Amount, Payer: t.Payer, LandedAt: t.LandedAt,
		}
		if w.Signature == t.Signature {
			receipt.Disposition, receipt.PaymentID, out = solanamodule.Credited, session.PaymentID, &receipt
			return nil
		}
		if recorded, err := solanamodule.TransferRecorded(ctx, d, t.Signature); err != nil || recorded {
			receipt.Disposition, out = solanamodule.Review, &receipt
			return err
		}
		// One transfer settles one purchase: one that settled another is a
		// duplicate here, whatever it would be on its own.
		elsewhere, err := q.SolanaTransferSettledElsewhere(ctx, gen.SolanaTransferSettledElsewhereParams{MerchantID: mid.UUID(), Signature: t.Signature, ID: collectionID})
		if err != nil {
			return err
		}
		open := session.Status == models.OperationRequiresAction || session.Status == models.OperationExpired
		if open && session.InvoiceID != nil {
			// A transfer pays the invoice only on its current collection while it
			// takes payment; any other is money to review.
			if open, err = solanaInvoiceLive(ctx, d, session); err != nil {
				return err
			}
		}
		if open && session.CheckoutSessionID != nil {
			open, err = checkoutTakesSolana(ctx, d, session)
			if err != nil {
				return err
			}
		}
		receipt.Disposition, receipt.ReviewReason = solanamodule.Decide(w, open, receipt.ExpectedAmount, t, now)
		switch {
		case receipt.Disposition == solanamodule.Ignored:
		case elsewhere:
			err = solanamodule.ErrSignatureClaimed
		case receipt.Disposition == solanamodule.Credited:
			err = s.creditSolanaTransfer(ctx, d, session, &receipt, t)
		}
		switch {
		case errors.Is(err, solanamodule.ErrSignatureClaimed):
			receipt.Disposition, receipt.ReviewReason, receipt.PaymentID = solanamodule.Duplicate, solanamodule.ReasonClaimedElsewhere, nil
		case err != nil && !transientSettleError(err):
			s.logger().WarnContext(ctx, "Solana transfer could not settle its checkout or invoice", "operation_id", session.ID.String(), logx.Err(err))
			receipt.Disposition, receipt.ReviewReason, receipt.PaymentID = solanamodule.Review, solanamodule.ReasonSettleFailed, nil
		case err != nil:
			return err
		}
		if err := solanamodule.RaiseReview(ctx, d, receipt, session.CustomerID.String(), now); err != nil {
			return err
		}
		out = &receipt
		return nil
	})
	return out, err
}

// checkoutTakesSolana leaves a qualified transfer from an expired session to
// checkout settlement. An unresolved different collection must settle before
// the same session can accept this transfer.
func checkoutTakesSolana(ctx context.Context, d *db.DB, attempt *gen.BillingPaymentCollection) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	q := d.Gen(ctx)
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: attempt.CustomerID}); err != nil {
		return false, err
	}
	row, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: mid.UUID(), ID: *attempt.CheckoutSessionID})
	if err != nil {
		return false, err
	}
	if row.Status == string(billing.CheckoutSessionOpen) &&
		(row.CollectionID == nil || *row.CollectionID != attempt.ID) &&
		(row.PaymentStatus == string(billing.PaymentIntentProcessing) || row.PaymentStatus == string(billing.PaymentIntentRequiresAction)) {
		return false, invoices.ErrInProgress
	}
	return true, nil
}

// ExpireSolanaCheckout releases the allocation once the chain watch ends unpaid.
func (s *Collector) ExpireSolanaCheckout(ctx context.Context, d *db.DB, collection gen.BillingPaymentCollection) error {
	row, err := d.Gen(ctx).GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: collection.MerchantID, ID: *collection.CheckoutSessionID})
	if err != nil || row.CreditedAmount == 0 {
		return err
	}
	return s.sessions.Declined(ctx, d, row.ID, collection.ID, nil)
}

// creditSolanaTransfer credits the purchase from its accepted terms, inside
// a savepoint: a transfer that already settled another collection, or a
// purchase that refuses, leaves nothing. Its payment keeps the transfer as
// the chain states it.
func (s *Collector) creditSolanaTransfer(ctx context.Context, d *db.DB, session *gen.BillingPaymentCollection, receipt *solanamodule.Receipt, t solanamodule.ObservedTransfer) error {
	return d.RunInTx(ctx, func(ctx context.Context, sp pgx.Tx) error {
		inner := s.deps.db.NewWithPgxTx(sp)
		// One landed transfer settles at most one purchase, across merchants
		// and PSPs, and a purchase at most one transfer.
		if err := claimSolanaInvoice(ctx, inner, session.ID, t.Signature); errors.Is(err, errSolanaSettlementClaimed) {
			return solanamodule.ErrSignatureClaimed
		} else if err != nil {
			return err
		}
		evidence := map[string]any{"reference": receipt.Reference, "recipient": receipt.Recipient, "token_mint": receipt.TokenMint,
			"token_amount": strconv.FormatUint(t.Amount, 10), "payer": t.Payer}
		paymentID, outcome, err := s.creditSolanaPayable(ctx, inner, session, t, evidence)
		// Under the collection lock, the transfer's payment or purchase
		// transaction id already taken means it settled something else.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && transactionIDConstraints[pgErr.ConstraintName] {
			return solanamodule.ErrSignatureClaimed
		}
		if err != nil {
			return err
		}
		receipt.PaymentID = &paymentID
		if outcome == invoices.OutcomeRefunded {
			receipt.Disposition, receipt.ReviewReason = solanamodule.Review, solanamodule.ReasonSessionClosed
		}
		return nil
	})
}

// transactionIDConstraints are the unique indexes a transfer's transaction id
// collides with when it already settled another payment or purchase.
var transactionIDConstraints = map[string]bool{
	"payments_channel_transaction_id_key":           true,
	"payments_psp_id_transaction_id_key":            true,
	"payment_collections_psp_id_transaction_id_key": true,
	"payment_collections_solana_transaction_id_key": true,
}

// transientSettleError is a failure another attempt can get past: the
// connection, the database or the caller gave out, or a concurrent writer won
// a lock or a race (a retry then sees its result). Every other error repeats.
func transientSettleError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) || pgconn.SafeToRetry(err) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "23505", pgErr.Code == "55P03", pgErr.Code == "55006":
			return true
		case len(pgErr.Code) == 5:
			switch pgErr.Code[:2] {
			case "08", "40", "53", "57", "58":
				return true
			}
		}
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}
