package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/open-rails/openrails/internal/failures"
)

// fetchRecentInvoices reads positive evidence from the newest invoices before a
// full pull can get stuck in history. The short read deadline leaves time to
// apply the captures it verified and still attempt the full read.
func (f *StripeFetcher) fetchRecentInvoices(ctx context.Context, params FetchParams, snap *RemoteSnapshot) (*RemoteSnapshot, error) {
	if params.Since.IsZero() || !params.Until.After(params.Since) {
		return nil, errors.New("recent Stripe invoice read requires a bounded window")
	}
	snap.Capabilities = Capabilities{Transactions: true}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	invoices, err := f.listRaw(ctx, "/v1/invoices", params, url.Values{"status": {"paid"}})
	if err != nil {
		return nil, fmt.Errorf("list recent Stripe invoices: %w", err)
	}
	reader := f.Bills()
	unreadable := failures.New("recent Stripe invoices")
	for _, row := range invoices {
		if ctx.Err() != nil {
			break
		}
		id := stripeID(row)
		bill, err := reader.ReadBillWithCaptures(ctx, id)
		if err != nil {
			unreadable.Add(id, err)
			continue
		}
		if bill.Status != "paid" || bill.SubscriptionID == "" {
			continue
		}
		var captures []RemoteTransaction
		for _, payment := range bill.Payments {
			if len(payment.CapturedCharge) == 0 {
				continue
			}
			if !unreversedStripeCapture(payment.CapturedCharge) {
				// One capture can materialize the whole invoice. Leave an
				// invoice with any reversal to the full reconciliation.
				captures = nil
				break
			}
			txn := normalizeStripeCharge(payment.CapturedCharge)
			txn.AmountCents = payment.Amount
			txn.StripeBill = &bill
			captures = append(captures, txn)
		}
		snap.Transactions = append(snap.Transactions, captures...)
	}
	return snap, errors.Join(unreadable.Err(), ctx.Err())
}

// An isolated positive read cannot apply the reversal along with its sale.
// Keep these charges in the established full and reversal reads.
func unreversedStripeCapture(raw json.RawMessage) bool {
	var charge struct {
		AmountRefunded int64 `json:"amount_refunded"`
		Refunded       bool  `json:"refunded"`
		Disputed       bool  `json:"disputed"`
	}
	return json.Unmarshal(raw, &charge) == nil && charge.AmountRefunded == 0 && !charge.Refunded && !charge.Disputed
}
