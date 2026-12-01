package purchasedcredits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/money/books"
	"github.com/open-rails/openrails/internal/modules/money/credits"
	"github.com/open-rails/openrails/internal/modules/money/ledger"
)

// ApplyReversal records the credit adjustment on the settled payment, in
// the same transaction as its unit and money entries. A won dispute only
// recovers money. Its customer can receive a fresh grant separately.
func (s *Service) ApplyReversal(ctx context.Context, paymentID, reversalID uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		grant, err := q.GetPurchasedCreditGrant(ctx, gen.GetPurchasedCreditGrantParams{MerchantID: mid.UUID(), PaymentID: paymentID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		lots := credits.New(q, mid.UUID(), s.now)
		if err := lots.LockCustomer(ctx, grant.CustomerID); err != nil {
			return err
		}
		reversal, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: reversalID})
		if err != nil {
			return err
		}
		if reversal.CreditAdjustmentUnits != nil || reversal.Status != "succeeded" || reversal.Amount == 0 || reversal.DeletedAt != nil {
			return nil
		}
		if grant.PaidAmount == nil || *grant.PaidAmount <= 0 || grant.PaidCurrency == nil ||
			reversal.CustomerID != grant.CustomerID || reversal.Currency != *grant.PaidCurrency ||
			reversal.RefundedPaymentID == nil || *reversal.RefundedPaymentID != paymentID || reversal.Amount == math.MinInt64 {
			return fmt.Errorf("credit reversal contradicts the purchase")
		}

		units := int64(0)
		if reversal.Amount < 0 {
			before, err := q.PreviousCreditReversalCash(ctx, gen.PreviousCreditReversalCashParams{
				MerchantID: mid.UUID(), PaymentID: paymentID, ReversalID: reversalID, PaidAmount: *grant.PaidAmount,
			})
			if err != nil {
				return err
			}
			after := before + min(-reversal.Amount, *grant.PaidAmount-before)
			want := proportional(grant.Units, after, *grant.PaidAmount) - proportional(grant.Units, before, *grant.PaidAmount)
			if want > 0 {
				units, err = s.adjustCredits(ctx, q, lots, grant, reversalID, want)
				if err != nil {
					return err
				}
			}
		}
		if err := s.bookReversal(ctx, tx, q, paymentID, grant, reversal); err != nil {
			return err
		}
		_, err = q.RecordCreditAdjustment(ctx, gen.RecordCreditAdjustmentParams{MerchantID: mid.UUID(), ReversalID: reversalID, Units: units})
		return err
	})
}

// adjustCredits takes the original lot's live units first, then the same
// denomination's other live lots in their existing spend order.
func (s *Service) adjustCredits(ctx context.Context, q *gen.Queries, lots *credits.Lots, grant gen.BillingCreditGrant, reversal uuid.UUID, want int64) (int64, error) {
	now := s.now()
	if _, err := lots.ExpireLapsedBy(ctx, grant.CustomerID, grant.Unit, now); err != nil {
		return 0, err
	}
	if _, err := lots.SettleRunningCharges(ctx, grant.CustomerID, grant.Unit, now); err != nil {
		return 0, err
	}
	balance, unposted, err := s.lockBalance(ctx, q, grant.MerchantID, grant.CustomerID, grant.Unit)
	if err != nil {
		return 0, err
	}
	want = min(want, max(balance-unposted, 0))
	if want == 0 {
		return 0, nil
	}
	live, err := q.ListSpendableCreditLots(ctx, gen.ListSpendableCreditLotsParams{
		MerchantID: grant.MerchantID, CustomerID: grant.CustomerID, Currency: grant.Unit, AsOf: now,
	})
	if err != nil {
		return 0, err
	}
	if i := slices.IndexFunc(live, func(l gen.ListSpendableCreditLotsRow) bool { return l.ID == grant.ID }); i > 0 {
		original := live[i]
		copy(live[1:i+1], live[:i])
		live[0] = original
	}
	l := ledger.New(q, grant.MerchantID)
	from, err := l.EnsureCustomerBalance(ctx, grant.CustomerID, grant.Unit)
	if err != nil {
		return 0, err
	}
	to, err := l.EnsureSystemAccount(ctx, ledger.UnitsRefunded, grant.Unit)
	if err != nil {
		return 0, err
	}
	coord := ledger.Coord{Operation: books.OpCreditRefund, Source: "credit", SourceID: reversal.String()}
	left := want
	for _, lot := range live {
		take := min(left, lot.Available)
		id := lot.ID
		if _, err := l.Apply(ctx, ledger.Transfer{Debit: from, Credit: to, Amount: take, Currency: grant.Unit,
			Type: ledger.CreditRefund, Coord: coord, CreditGrantID: &id, Customer: &grant.CustomerID}); err != nil {
			return 0, err
		}
		if id != grant.ID {
			// The adjustment extinguishes these units' service obligation.
			row, err := lots.Get(ctx, id)
			if err != nil {
				return 0, err
			}
			if err := books.New(q, grant.MerchantID).MoveCredit(ctx, books.CreditLotOf(row), books.CreditMove{
				Kind: books.CreditAdjusted, Units: take, At: now, Coord: coord,
			}); err != nil {
				return 0, err
			}
		}
		left -= take
		if left == 0 {
			break
		}
	}
	return want - left, nil
}

func (s *Service) bookReversal(ctx context.Context, tx pgx.Tx, q *gen.Queries, paymentID uuid.UUID, grant gen.BillingCreditGrant, reversal gen.BillingPayment) error {
	mid := grant.MerchantID
	row, err := q.GetCreditLot(ctx, gen.GetCreditLotParams{MerchantID: mid, ID: grant.ID})
	if err != nil {
		return err
	}
	lot := books.CreditLotOf(row)
	if !lot.Booked() {
		return unbookedLot(ctx, q, grant, paymentID, reversal.ID)
	}
	payment, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid, ID: paymentID})
	if err != nil {
		return err
	}
	zone, err := books.AccountingZone(ctx, s.db.NewWithPgxTx(tx))
	if err != nil {
		return err
	}
	gl := books.New(q, mid)
	at, now, cash := books.SettledAt(reversal), s.now(), books.CashAccount(payment)
	if reversal.Amount < 0 {
		returned, err := q.NetCreditLotCashReturned(ctx, gen.NetCreditLotCashReturnedParams{
			MerchantID: mid, CreditGrantID: lot.ID, PaidAmount: lot.PaidAmount,
		})
		if err != nil {
			return err
		}
		return gl.ReverseCredit(ctx, lot, books.CreditReversal{
			Reversal: reversal.ID, Chargeback: reversal.ReversalKind != nil && *reversal.ReversalKind == "chargeback",
			Cash: min(-reversal.Amount, lot.PaidAmount-max(returned, 0)), CashAccount: cash, At: at, Now: now, Zone: zone,
		})
	}
	return recoverCreditCash(ctx, q, gl, lot, reversal, paymentID, cash, at, now, zone)
}

func recoverCreditCash(ctx context.Context, q *gen.Queries, gl *books.Books, lot books.CreditLot, reversal gen.BillingPayment, paymentID uuid.UUID, cash books.Ref, at, now time.Time, zone *time.Location) error {
	var meta struct {
		Reverses string `json:"reverses_payment_id"`
	}
	if len(reversal.Metadata) > 0 {
		if err := json.Unmarshal(reversal.Metadata, &meta); err != nil {
			return err
		}
	}
	var origin *uuid.UUID
	if meta.Reverses != "" {
		id, err := uuid.Parse(meta.Reverses)
		if err != nil || id == uuid.Nil {
			return fmt.Errorf("credit recovery has invalid chargeback identity")
		}
		origin = &id
	}
	rows, err := q.ListCreditChargebackCash(ctx, gen.ListCreditChargebackCashParams{
		MerchantID: reversal.MerchantID, PaymentID: paymentID, CreditGrantID: lot.ID,
		RecordedAt: reversal.CreatedAt, OriginID: origin,
	})
	if err != nil {
		return err
	}
	left := reversal.Amount
	for _, row := range rows {
		part := min(left, row.Cash)
		if err := gl.RecoverCredit(ctx, lot, books.CreditRecovery{
			Recovery: reversal.ID, Origin: row.ID, Cash: part, Deferred: min(part, max(row.Deferred, 0)),
			CashAccount: cash, At: at, Now: now, Zone: zone,
		}); err != nil {
			return err
		}
		left -= part
		if left == 0 {
			break
		}
	}
	return nil
}

// proportional rounds down, using integer arithmetic past int64 multiplication.
func proportional(face, cash, paid int64) int64 {
	return new(big.Int).Quo(new(big.Int).Mul(big.NewInt(face), big.NewInt(cash)), big.NewInt(paid)).Int64()
}

// UnbookedCreditFindingType is the finding a reversal of a paid lot raises
// when the general ledger never booked the lot.
const UnbookedCreditFindingType = "books.credit.unbooked"

// unbookedLot records, once per lot, that a reversal moved a lot's units
// while the general ledger never booked the lot (its payment's cash did not
// apply: books.credit.unapplied).
func unbookedLot(ctx context.Context, q *gen.Queries, g gen.BillingCreditGrant, paymentID, reversalID uuid.UUID) error {
	raw, err := json.Marshal(map[string]any{"credit_grant_id": g.ID, "payment_id": paymentID, "reversal_id": reversalID, "unit": g.Unit, "paid_currency": g.PaidCurrency})
	if err != nil {
		return err
	}
	action := "The general ledger never booked this credit lot: its reversals withdraw its units, and their money is booked against the payment. Book the lot's price (see books.credit.unapplied) to settle its deferred revenue."
	_, err = findings.Raise(ctx, q, findings.Observation{
		MerchantID: g.MerchantID, FindingType: UnbookedCreditFindingType, SubjectKey: "credit_grant:" + g.ID.String(),
		Status: "requires_review", RecommendedAction: &action, Evidence: raw,
	})
	if err != nil {
		return fmt.Errorf("raise %s: %w", UnbookedCreditFindingType, err)
	}
	return nil
}
