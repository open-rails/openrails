package owed

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/modules/money/balance"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ReopenedSource is the source of a usage invoice line billing owed a
// chargeback reopened: usage billing bills it whatever its minimum.
const ReopenedSource = "chargeback"

// DisputeCreditFindingType is raised when a usage invoice payment's won
// dispute brings back more than the owed it reopened and the chargeback's
// loss: the rest is the customer's, credited as a lot at face.
const DisputeCreditFindingType = "credits.dispute_credit"

// The operations of a usage payment's reversals' movements, at (_,
// usage_payment:<id>, reversal id[:invoice]).
const (
	opChargeback         balance.Operation = "chargeback"
	opDisputeWonReopened balance.Operation = "dispute_won_reopened"
)

// SyncUsageReversals records, once each and in the order they were stored,
// the chargebacks and won disputes of a usage invoice payment, in the
// caller's transaction. A chargeback reopens the owed the payment paid, less
// what its refunds already gave back: the usage was delivered and the network
// took the cash back, so the debt stands again (owed_reopened), billed at once
// on a usage invoice whatever its minimum. Its won dispute settles the
// reopened owed again as funding would, the invoices that claim the
// customer's debt first; what it brings beyond that and the chargeback's
// loss is the customer's, credited as a lot at face with a
// credits.dispute_credit finding. A merchant's refund reopens nothing. A
// payment that settled no owed has nothing to sync.
func SyncUsageReversals(ctx context.Context, d *db.DB, merchantID, paymentID uuid.UUID, now time.Time) error {
	q := d.Gen(ctx)
	p, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: merchantID, ID: paymentID})
	if err != nil || p.RefundedPaymentID != nil || unit.IsUnitCode(p.Currency) {
		return err
	}
	paid, err := q.GetPaymentOwedPayment(ctx, gen.GetPaymentOwedPaymentParams{MerchantID: merchantID, PaymentID: p.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	reversals, err := q.ListUsagePaymentReversals(ctx, gen.ListUsagePaymentReversalsParams{MerchantID: merchantID, PaymentID: p.ID})
	if err != nil {
		return err
	}
	source := "usage_payment:" + p.ID.String()
	legs, err := q.ListBalanceTransactionsAtSource(ctx, gen.ListBalanceTransactionsAtSourceParams{MerchantID: merchantID, CustomerID: p.CustomerID, Source: source})
	if err != nil {
		return err
	}
	// What each reversal already moved of owed, by reversal.
	posted, done := map[string]int64{}, map[string]bool{}
	for _, leg := range legs {
		id, _, _ := strings.Cut(leg.SourceID, ":")
		posted[id] += max(leg.Owed, -leg.Owed)
		done[id] = true
	}
	s := reversalSync{d: d, q: q, book: balance.New(q, merchantID, func() time.Time { return now }), merchant: merchantID, p: p, source: source, now: now}
	// The owed the payment's chargebacks have reopened, its refunds given
	// back and its chargebacks lost beyond what they reopened, as of each
	// reversal in turn.
	var reopened, refunded, lost int64
	for _, r := range reversals {
		kind := ""
		if r.ReversalKind != nil {
			kind = *r.ReversalKind
		}
		id := r.ID.String()
		switch {
		case kind == "refund" && r.Amount < 0:
			refunded += -r.Amount
		case kind == "chargeback" && r.Amount < 0:
			owed := min(-r.Amount, max(-paid.Owed-reopened-refunded, 0))
			if done[id] {
				owed = posted[id]
			} else if err := s.chargeback(ctx, r, owed); err != nil {
				return err
			}
			reopened, lost = reopened+owed, lost+(-r.Amount-owed)
		case kind == "dispute_reversal" && r.Amount > 0:
			settled := posted[id]
			if !done[id] {
				if settled, err = s.recovery(ctx, r, min(r.Amount, reopened)); err != nil {
					return err
				}
			}
			reversed := min(r.Amount-settled, lost)
			if excess := r.Amount - settled - reversed; excess > 0 {
				if err := s.credit(ctx, r, excess); err != nil {
					return err
				}
			}
			reopened, lost = reopened-settled, lost-reversed
		}
	}
	return nil
}

type reversalSync struct {
	d        *db.DB
	q        *gen.Queries
	book     *balance.Book
	merchant uuid.UUID
	p        gen.BillingPayment
	source   string
	now      time.Time
}

// chargeback owes owed again and bills it at once.
func (s reversalSync) chargeback(ctx context.Context, r gen.BillingPayment, owed int64) error {
	if owed <= 0 {
		return nil
	}
	if _, err := s.book.Reopen(ctx, s.p.CustomerID, s.p.Currency, owed, balance.Coord{Operation: opChargeback, Source: s.source, SourceID: r.ID.String()}, s.p.InvoiceID); err != nil {
		return err
	}
	meta, err := json.Marshal(map[string]any{"source": ReopenedSource, "payment_id": s.p.ID.String(), "chargeback_id": r.ID.String()})
	if err != nil {
		return err
	}
	if err := s.q.InsertPendingOwedItem(ctx, gen.InsertPendingOwedItemParams{ID: uuidutil.NewV7(), MerchantID: s.merchant, CustomerID: s.p.CustomerID,
		Currency: s.p.Currency, SourceType: string(balance.OwedReopened), SourceID: r.ID.String(), AccruedAt: s.now, Amount: owed, Metadata: meta,
		CreatedAt: s.now, UpdatedAt: s.now}); err != nil {
		return err
	}
	// Bill it at once: the customer is never held to debt no invoice lets
	// them pay.
	return s.q.FlagUsageCollectionDue(ctx, gen.FlagUsageCollectionDueParams{MerchantID: s.merchant, CustomerID: s.p.CustomerID, Currency: s.p.Currency, Now: s.now})
}

// recovery settles up to reopened of the owed again and returns what it
// settled.
func (s reversalSync) recovery(ctx context.Context, r gen.BillingPayment, reopened int64) (int64, error) {
	recovery := r.ID
	return settle(ctx, s.d, s.merchant, s.p.CustomerID, s.p.Currency, reopened, &recovery, s.now, func(amount int64, invoice *uuid.UUID) error {
		coord := balance.Coord{Operation: opDisputeWonReopened, Source: s.source, SourceID: r.ID.String()}
		if invoice != nil {
			coord.SourceID += ":" + invoice.String()
		}
		_, err := s.book.Pay(ctx, s.p.CustomerID, s.p.Currency, amount, coord, invoice, &recovery)
		return err
	})
}

// credit gives the customer the cash a won dispute brought beyond the owed
// and the loss: a lot at face, bought by the recovery.
func (s reversalSync) credit(ctx context.Context, r gen.BillingPayment, excess int64) error {
	currency := s.p.Currency
	if _, err := s.q.GetCreditGrantBySourceID(ctx, gen.GetCreditGrantBySourceIDParams{MerchantID: s.merchant, CustomerID: s.p.CustomerID, SourceID: r.ID.String()}); err == nil {
		return nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	lot, err := s.book.Issue(ctx, balance.Issue{Customer: s.p.CustomerID, Unit: currency, Units: excess, Funding: balance.Purchase,
		PaidAmount: &excess, PaidCurrency: &currency, Source: "dispute_won_credit", SourceID: r.ID.String(), Invoker: s.p.CustomerID.String(), Payment: &r.ID})
	if err != nil {
		return err
	}
	evidence, err := json.Marshal(map[string]any{"payment_id": s.p.ID.String(), "recovery_id": r.ID.String(), "credit_grant_id": lot.ID.String(),
		"currency": currency, "amount": excess})
	if err != nil {
		return err
	}
	action := "A won dispute of a usage invoice payment brought back more than the owed it reopened and the chargeback's loss; the rest is credited to the customer's balance. Refund it if the customer should have it back as cash."
	_, err = findings.Raise(ctx, s.q, findings.Observation{MerchantID: s.merchant, FindingType: DisputeCreditFindingType,
		SubjectKey: "payment:" + r.ID.String(), Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
	return err
}
