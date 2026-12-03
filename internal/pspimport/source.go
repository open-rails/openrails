package pspimport

import (
	"context"
	"encoding/json"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/reconcile"
)

// staged is one provider object as a source read it.
type staged struct {
	kind            billing.PSPImportRecordKind
	ref             string
	customerRef     string
	subscriptionRef string
	occurredAt      time.Time
	facts           facts
	data            any
	// merge fills a record other reads also fill: its data and facts replace
	// only their own keys (data is then a partial object).
	merge bool
}

// source reads one PSP. Implementations only read: list, report and get
// calls on a read-only client.
type source interface {
	// roster reads the PSP's customers and live subscriptions now.
	roster(ctx context.Context) ([]staged, error)
	// history reads the transactions in [since, until). The last window ends
	// at the pull: a provider that selects by last change reads through now.
	history(ctx context.Context, since, until time.Time, last bool) ([]staged, error)
}

// customerData is a provider customer's saved cards. Remote is the vault as
// a pull reads it: what a reconcile diffs a held one by.
type customerData struct {
	Cards  []cardData                      `json:"cards"`
	Remote []reconcile.RemotePaymentMethod `json:"remote,omitempty"`
}

type cardData struct {
	MethodRef string `json:"method_ref"`
	Primary   bool   `json:"primary,omitempty"`
	Brand     string `json:"brand,omitempty"`
	Last4     string `json:"last4,omitempty"`
	ExpMonth  int    `json:"exp_month,omitempty"`
	ExpYear   int    `json:"exp_year,omitempty"`
}

// subscriptionData is a provider subscription's terms and, once it ended, its
// end. Amount is in the currency's native units.
type subscriptionData struct {
	Plan string `json:"plan,omitempty"`
	// Items is how many prices the provider bills it as (Stripe's items);
	// one billing several lands on none.
	Items int `json:"items,omitempty"`
	// PlanTerms are the plan's terms as the subscription's read states them
	// (NMI's copy of its plan, Stripe's item price): the import's plans list
	// them, and they price a plan its provider no longer has.
	PlanTerms *providercatalog.Price `json:"plan_terms,omitempty"`
	Amount    int64                  `json:"amount,string"`
	Currency  string                 `json:"currency"`
	// Decimal is a major-unit amount a provider states without a currency
	// (NMI); the subscription's price denominates it.
	Decimal        string     `json:"decimal,omitempty"`
	IntervalHours  int        `json:"interval_hours,omitempty"`
	IntervalMonths int        `json:"interval_months,omitempty"`
	StartedAt      time.Time  `json:"started_at"`
	NextBillingAt  *time.Time `json:"next_billing_at,omitempty"`
	// Ended is a subscription the provider no longer bills. EndedAt is when
	// its paid service ended; CanceledAt when someone canceled it, as the
	// provider states it; EndKind why it ended (user_canceled, chargeback or payment_failed), ""
	// when the provider states no reason.
	Ended      bool       `json:"ended,omitempty"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	CanceledAt *time.Time `json:"canceled_at,omitempty"`
	EndKind    string     `json:"end_kind,omitempty"`
	// Stated are the recurring terms a provider stated at signup (CCBill),
	// which price a subscription that never rebilled.
	Stated *statedTerms `json:"stated,omitempty"`
	// Inferred is a deleted NMI schedule read from its recurring sales: its
	// start and end unknown, its last paid one at LastPaidAt.
	Inferred   bool       `json:"inferred,omitempty"`
	LastPaidAt *time.Time `json:"last_paid_at,omitempty"`
	// MethodRef is the saved card the provider bills, when it names one.
	MethodRef string          `json:"method_ref,omitempty"`
	Evidence  json.RawMessage `json:"evidence,omitempty"`
	// Remote is the subscription as a pull reads it.
	Remote *reconcile.RemoteSubscription `json:"remote,omitempty"`
}

// statedTerms are the recurring terms a CCBill signup states: a USD
// accounting amount and a period.
type statedTerms struct {
	Decimal       string `json:"decimal"`
	IntervalHours int    `json:"interval_hours"`
}

// transactionData is one charge, decline or refund. Amount is in the
// currency's native units.
type transactionData struct {
	// TransactionID is the provider's id; a refund's record ref also names
	// the refund.
	TransactionID         string    `json:"transaction_id"`
	OriginalTransactionID string    `json:"original_transaction_id,omitempty"`
	Type                  string    `json:"type"`
	Success               bool      `json:"success"`
	Amount                int64     `json:"amount,string"`
	Currency              string    `json:"currency"`
	OccurredAt            time.Time `json:"occurred_at"`
	// Decimal is the major-unit amount provided without a billed currency.
	// CCBill's Remote carries the accounting currency of that amount.
	Decimal string `json:"decimal,omitempty"`
	// Recurring is a charge a provider's schedule made (NMI's source
	// recurring).
	Recurring bool `json:"recurring,omitempty"`
	// Remote is the transaction as a pull reads it.
	Remote *reconcile.RemoteTransaction `json:"remote,omitempty"`
}

// attribution places transactions on the subscription they paid when the
// provider does not name it: by the subscription's order id, else by a
// vault with one subscription that had started.
type attribution struct {
	byOrder map[string][]string
	byVault map[string][]vaultSub
}

type vaultSub struct {
	ref     string
	started time.Time
}

func newAttribution() *attribution {
	return &attribution{byOrder: map[string][]string{}, byVault: map[string][]vaultSub{}}
}

func (a *attribution) addSubscription(ref, customerRef string, f facts, started time.Time) {
	for _, order := range f[FactOrderID] {
		a.byOrder[order] = append(a.byOrder[order], ref)
	}
	if customerRef != "" {
		a.byVault[customerRef] = append(a.byVault[customerRef], vaultSub{ref: ref, started: started})
	}
}

// place fills a transaction's subscription_ref when exactly one subscription
// fits.
func (a *attribution) place(t *staged) {
	if t.subscriptionRef != "" {
		return
	}
	for _, order := range t.facts[FactOrderID] {
		if subs := a.byOrder[order]; len(subs) == 1 {
			t.subscriptionRef = subs[0]
			return
		}
	}
	if subs := a.byVault[t.customerRef]; len(subs) == 1 && !t.occurredAt.Before(subs[0].started.Truncate(24*time.Hour)) {
		t.subscriptionRef = subs[0].ref
	}
}
