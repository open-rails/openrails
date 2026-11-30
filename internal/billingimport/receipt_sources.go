package billingimport

import (
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// receiptRails maps each receipt's subscription id to the rail of the one
// declared subscription it names, and so to one PSP. An id the book does not
// declare, or declares more than once (a CCBill id also without its leading
// zeros), refuses the book: its receipt would land on each of them.
func receiptRails(book billing.DeclaredBilling) (map[string]string, error) {
	if len(book.Transactions) == 0 {
		return nil, nil
	}
	type match struct {
		rail string
		n    int
	}
	const ccbill = string(billing.RailCCBill)
	exact := make(map[string]match, len(book.Subscriptions))
	ccbillRefs := map[string]int{}
	for _, s := range book.Subscriptions {
		ref := s.RailSubscriptionID
		m := exact[ref]
		m.rail, m.n = strings.ToLower(strings.TrimSpace(string(s.Rail))), m.n+1
		exact[ref] = m
		if m.rail == ccbill {
			ccbillRefs[rails.SubscriptionKey(ccbill, ref)]++
		}
	}
	out := make(map[string]string, len(book.Transactions))
	for _, t := range book.Transactions {
		ref := t.RailSubscriptionID
		m, ok := exact[ref]
		if !ok {
			return nil, apperr.Invalidf("transaction %s names subscription %q, which this book does not declare: declare the subscription in the same book, or the charge as a transaction ref", t.TransactionID, ref).WithParam("transactions")
		}
		aliases := ccbillRefs[rails.SubscriptionKey(ccbill, ref)]
		if m.rail == ccbill {
			aliases-- // the exact match is already counted
		}
		if m.n > 1 || aliases > 0 {
			return nil, apperr.Invalidf("transaction %s names subscription %q, which is ambiguous: more than one of this book's subscriptions declares it. Declare the receipt with only the subscription it paid", t.TransactionID, ref).WithParam("transactions")
		}
		out[ref] = m.rail
	}
	return out, nil
}

func validateReceiptSources(book billing.DeclaredBilling, receiptRail map[string]string, history *reconcile.DeclaredHistory) error {
	sources := map[string]bool{}
	for _, s := range book.Subscriptions {
		sources[s.SourceID] = true
	}
	for _, p := range book.Purchases {
		sources[p.SourceID] = true
	}
	for _, p := range book.HistoricalPayments {
		sources[p.SourceID] = true
	}
	for _, g := range book.AdminGrants {
		sources[g.SourceID] = true
	}
	for _, t := range book.Transactions {
		if t.SourceID == "" && t.OriginalTransactionID == "" {
			continue
		}
		if receiptRail[t.RailSubscriptionID] != string(billing.RailNMI) {
			return apperr.Invalidf("named receipts and original transaction links require NMI")
		}
		if t.SourceID != "" && t.Type == "refund" && t.Success && t.OriginalTransactionID == "" {
			return apperr.Invalidf("named refund %s requires its original payment ID", t.TransactionID)
		}
		if t.OriginalTransactionID != "" {
			if t.Success {
				if !providerTransactionID("nmi", t.TransactionID) || !providerTransactionID("nmi", t.OriginalTransactionID) || t.TransactionID == t.OriginalTransactionID {
					return apperr.Invalidf("refund requires distinct NMI provider transaction IDs")
				}
				matched := false
				for _, charge := range book.Transactions {
					if charge.TransactionID == t.OriginalTransactionID && charge.RailSubscriptionID == t.RailSubscriptionID && charge.Success && (charge.Type == "" || charge.Type == "sale") && charge.Amount > 0 {
						matched = true
					}
				}
				if !matched {
					return apperr.Invalidf("refund %s requires its original successful payment in the same subscription group", t.TransactionID)
				}
			}
			if t.Type != "refund" {
				return apperr.Invalidf("original_transaction_id is supported only for refund receipts")
			}
			history.Track(t.RailSubscriptionID, t.OriginalTransactionID)
			history.Track(t.RailSubscriptionID, t.TransactionID)
		}
		if t.SourceID != "" {
			if strings.TrimSpace(t.SourceID) != t.SourceID || sources[t.SourceID] {
				return apperr.Invalidf("receipt source_id must be unique and unpadded")
			}
			sources[t.SourceID] = true
			history.Track(t.RailSubscriptionID, t.TransactionID)
		}
	}
	if history.HasReceipts() {
		seen := map[string]bool{}
		for _, t := range book.Transactions {
			key := t.RailSubscriptionID + "\x1f" + t.TransactionID
			if seen[key] {
				return apperr.Invalidf("duplicate subscription receipt %s", t.TransactionID)
			}
			seen[key] = true
		}
	}
	return nil
}
