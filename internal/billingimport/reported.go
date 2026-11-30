package billingimport

import (
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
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
		out = append(out, reconcile.ReportedCharge{PSPID: l.fact.PspID, CustomerID: l.fact.Customer, SourceID: "transaction:" + t.TransactionID,
			SubscriptionID: &id, TransactionID: t.TransactionID, Approved: t.Success && typ != reconcile.TransactionTypeDecline, At: t.OccurredAt.UTC(),
			Currency: moneyutil.NormalizeCurrency(string(t.Currency))})
	}
	return out, terms
}

// reportedAttempts are the attempts the book's source logged, checked: a
// source id once per PSP, a customer, an NMI PSP, a kind, approved or
// declined, a time not after as_of, NMI's own id when one is given, and no
// schedule named by a checkout.
func reportedAttempts(psps *pspResolver, declared []billing.DeclaredReportedAttempt, asOf time.Time) ([]reconcile.ReportedCharge, error) {
	seen := map[string]bool{}
	out := make([]reconcile.ReportedCharge, 0, len(declared))
	for _, r := range declared {
		invalid := func(why string) error {
			return apperr.Invalidf("reported attempt %q: %s", r.SourceID, why).WithParam("reported_attempts")
		}
		switch {
		case strings.TrimSpace(r.SourceID) == "" || r.Customer.IsZero():
			return nil, invalid("requires source_id and customer")
		case r.Kind != billing.ReportedRenewal && r.Kind != billing.ReportedCheckout:
			return nil, invalid("kind must be renewal or checkout")
		case r.Outcome != billing.AttemptApproved && r.Outcome != billing.AttemptDeclined:
			return nil, invalid("outcome must be approved or declined")
		case r.At.IsZero() || r.At.After(asOf):
			return nil, invalid("at is required and not after as_of")
		case r.TransactionID != "" && !providerTransactionID(string(models.RailNMI), r.TransactionID):
			return nil, invalid("transaction_id must be NMI's own (digits)")
		case r.Kind == billing.ReportedCheckout && r.RailSubscriptionID != "":
			return nil, invalid("a checkout names no subscription")
		case r.Currency != "" && moneyutil.RequireFiatCurrency(string(r.Currency)) != nil:
			return nil, invalid("currency must be a fiat currency")
		}
		psp, err := psps.resolve(r.PSP, string(models.RailNMI), "reported attempt "+r.SourceID)
		if err != nil {
			return nil, err
		}
		key := psp.String() + "\x1f" + r.SourceID
		if seen[key] {
			return nil, invalid("declared twice")
		}
		seen[key] = true
		out = append(out, reconcile.ReportedCharge{PSPID: psp, CustomerID: r.Customer.UUID(), SourceID: r.SourceID, Checkout: r.Kind == billing.ReportedCheckout,
			RailSubscriptionID: r.RailSubscriptionID, TransactionID: r.TransactionID, Approved: r.Outcome == billing.AttemptApproved, At: r.At.UTC(),
			Currency: strings.ToUpper(string(r.Currency))})
	}
	return out, nil
}
