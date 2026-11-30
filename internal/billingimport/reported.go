package billingimport

import (
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile"
)

// declaredReported are the book's declared NMI charges and declines of the
// subscriptions it landed, as reported attempts, and each landed
// subscription's accepted schedule, the cycle terms of one with no price.
func declaredReported(book billing.DeclaredBilling, facts []reconcile.DeclaredSubscriptionFact, outcomes map[string]reconcile.DeclaredOutcome, skipped map[string]bool) ([]reconcile.ReportedCharge, map[uuid.UUID]*reconcile.ReportedTerms) {
	type landed struct {
		fact reconcile.DeclaredSubscriptionFact
		id   uuid.UUID
	}
	byRail := map[string]landed{}
	terms := map[uuid.UUID]*reconcile.ReportedTerms{}
	for _, f := range facts {
		o := outcomes[f.SourceID]
		if o.SubscriptionID == uuid.Nil || skipped[f.RailSubscriptionID] {
			continue
		}
		if _, ok := byRail[f.RailSubscriptionID]; !ok {
			byRail[f.RailSubscriptionID] = landed{fact: f, id: o.SubscriptionID}
		}
		if f.AcceptedSchedule != nil {
			terms[o.SubscriptionID] = f.AcceptedSchedule
		}
	}
	var out []reconcile.ReportedCharge
	for _, t := range book.Transactions {
		l, ok := byRail[t.RailSubscriptionID]
		typ := reconcile.TransactionType(strings.ToLower(t.Type))
		if !ok || l.fact.Rail != string(models.RailNMI) || !providerTransactionID(l.fact.Rail, t.TransactionID) ||
			typ != "" && typ != reconcile.TransactionTypeSale && typ != reconcile.TransactionTypeDecline {
			continue
		}
		id := l.id
		out = append(out, reconcile.ReportedCharge{PSPID: l.fact.PspID, CustomerID: l.fact.Customer, SubscriptionID: &id,
			TransactionID: t.TransactionID, Approved: t.Success && typ != reconcile.TransactionTypeDecline, At: t.OccurredAt.UTC()})
	}
	return out, terms
}
