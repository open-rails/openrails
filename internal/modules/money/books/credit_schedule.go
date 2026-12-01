package books

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// A lot's spends into an invoice line priced in its unit fund that line's
// revenue schedules. A reversal of the lot's payment takes the consumed share
// of its cash from what the lot's money funds, pro rata: each schedule, as a
// price reduction with catch-up, and usage revenue, as contra. A won dispute
// brings back, pro rata, what its reversal took.

// scheduleShare is one schedule's part of a lot reversal or recovery, and the
// invoice line it schedules: what it moves, and of a recovery the part that
// returns to recognised revenue.
type scheduleShare struct {
	id, invoice, line uuid.UUID
	amount            int64
}

func shareOf(id, invoice, line *uuid.UUID) scheduleShare {
	sh := scheduleShare{id: *id}
	if invoice != nil {
		sh.invoice = *invoice
	}
	if line != nil {
		sh.line = *line
	}
	return sh
}

// lotTakes is the part of the returned cash that reduces the schedules
// funded by the lot's redeemed units, in proportion to their cash funding.
func (b *Books) lotTakes(ctx context.Context, l CreditLot, cash int64) ([]scheduleShare, error) {
	if cash <= 0 {
		return nil, nil
	}
	rows, err := b.q.ListCreditLotRevenue(ctx, gen.ListCreditLotRevenueParams{MerchantID: b.merchant, CreditGrantID: l.ID})
	if err != nil {
		return nil, fmt.Errorf("books: read lot %s's revenue: %w", l.ID, err)
	}
	var shares []scheduleShare
	var weights []int64
	var usage int64
	for _, r := range rows {
		if r.RevenueScheduleID == nil {
			usage += r.Held
			continue
		}
		shares, weights = append(shares, shareOf(r.RevenueScheduleID, r.InvoiceID, r.InvoiceLineID)), append(weights, max(r.Held, 0))
	}
	if len(shares) == 0 {
		return nil, nil
	}
	usage = max(usage, 0)
	parts := spread(min(cash, sum(weights)+usage), append(weights, usage))
	var out []scheduleShare
	for i, sh := range shares {
		if parts[i] > 0 {
			sh.amount = parts[i]
			out = append(out, sh)
		}
	}
	return out, nil
}

// fundMore brings a unit line's schedule up to what the lots' money funds of
// it now, held: money released into it since it was made, already in
// deferred revenue, the latest at at. The schedule takes it as a recovery
// would (moveFunding), and what that recognises at once posts at the
// releases' running total, released: each new release raises it, so a
// funding level reached twice never reuses a coordinate.
func (b *Books) fundMore(ctx context.Context, id uuid.UUID, held, released int64, at time.Time, loc *time.Location) error {
	row, err := b.q.LockRevenueSchedule(ctx, gen.LockRevenueScheduleParams{MerchantID: b.merchant, ID: id})
	if err != nil {
		return fmt.Errorf("books: lock revenue schedule %s: %w", id, err)
	}
	if held <= row.Funded {
		return nil
	}
	s, recognized, _, earned, err := b.moveFunding(ctx, row, held-row.Funded, 0, at, at, loc)
	if err != nil {
		return err
	}
	if amount := recognized + earned; amount > 0 {
		coord := Coord{Operation: OpApplication, Source: "revenue_schedule", SourceID: id.String() + "@released:" + strconv.FormatInt(released, 10)}
		_, applied, err := b.Post(ctx, Posting{
			Debit: Ref{Type: DeferredRevenue}, Credit: Ref{Type: AccountType(row.RevenueAccount)}, Amount: amount, Currency: row.Currency, Type: RevenueRecognized,
			Coord: coord, EffectiveAt: maxTime(at, s.through), Customer: &row.CustomerID, Invoice: &row.InvoiceID, InvoiceLine: &row.InvoiceLineID, Product: row.ProductID,
			RevenueSchedule: &row.ID,
		})
		if err != nil {
			return err
		}
		if !applied {
			return fmt.Errorf("%w: revenue schedule %s already posted %s", ErrCoordinateReused, id, coord)
		}
	}
	return b.saveSchedule(ctx, id, s, loc)
}
