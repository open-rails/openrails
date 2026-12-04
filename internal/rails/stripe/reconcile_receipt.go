package stripe

import (
	"strings"

	"github.com/open-rails/openrails/internal/reconcile"
)

// ResolvePaymentAliases links local PaymentIntent records to pulled Stripe
// charges within this account's snapshot when financial terms agree, and
// returns any conflicting transaction/intent IDs.
func (f *Fetcher) ResolvePaymentAliases(snapshot *reconcile.RemoteSnapshot, payments map[string]*reconcile.LocalPayment) map[string]bool {
	conflicts := map[string]bool{}
	charges := map[string]string{}
	for _, transaction := range snapshot.Transactions {
		if transaction.Type != reconcile.TransactionTypeSale || !transaction.Success {
			continue
		}
		intent := reconcile.DecodeBreadcrumbs(transaction.Raw).PaymentIntent
		if intent == "" {
			continue
		}
		if prior := charges[intent]; prior != "" && prior != transaction.TransactionID {
			conflicts[intent] = true
		}
		charges[intent] = transaction.TransactionID
	}
	for _, transaction := range snapshot.Transactions {
		if transaction.Type != reconcile.TransactionTypeSale || !transaction.Success {
			continue
		}
		intent := reconcile.DecodeBreadcrumbs(transaction.Raw).PaymentIntent
		payment := payments[intent]
		if payment == nil {
			continue
		}
		charge := payments[transaction.TransactionID]
		if conflicts[intent] || (charge != nil && charge.ID != payment.ID) ||
			payment.AmountCents != transaction.AmountCents || !strings.EqualFold(payment.Currency, transaction.Currency) ||
			payment.ReversalKind != "" {
			conflicts[transaction.TransactionID], conflicts[intent] = true, true
			continue
		}
		payments[transaction.TransactionID] = payment
	}
	return conflicts
}
