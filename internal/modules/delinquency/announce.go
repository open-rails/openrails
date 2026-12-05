package delinquency

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Host-lifecycle event types emitted on a delinquency transition. One per
// destination state; `from_state` in the payload carries where it came from, so
// a host that only cares about the cutoff can filter on the type alone.
const (
	EventGrace      = "delinquency.grace"
	EventDelinquent = "delinquency.entered"
	EventCleared    = "delinquency.cleared"
)

// Lookback is how far back a pass announces what time began: an invoice
// falling due, a grace window running out. An onset no pass saw within it
// stays unannounced; the state itself is computed by every reader.
const Lookback = 7 * 24 * time.Hour

// transition is one change of a customer's state in a currency: at an
// invoice's due date or grace end, or at a change to an invoice or policy.
type transition struct {
	Key
	// cause is the invoice whose due date, grace end or change it was.
	cause    uuid.UUID
	at       time.Time
	from, to Status
	policy   Policy
	// unread: the policy could not be read, so the state it left is unknown
	// and its policy unstated.
	unread bool
}

func eventType(s State) string {
	switch s {
	case StateDelinquent:
		return EventDelinquent
	case StateGrace:
		return EventGrace
	default:
		return EventCleared
	}
}

// data is t's host event payload: without from_state, grace_days and
// amount_floor when its policy could not be read.
func (t transition) data() ([]byte, error) {
	payload := map[string]any{
		"to_state":         t.to.State.String(),
		"currency":         t.Currency,
		"overdue_amount":   string(moneyutil.FormatWire(t.to.OverdueAmount, t.Currency)),
		"overdue_invoices": t.to.OverdueInvoices,
	}
	if !t.unread {
		payload["from_state"], payload["grace_days"], payload["amount_floor"] = t.from.State.String(), t.policy.GraceDays, string(moneyutil.FormatWire(t.policy.AmountFloor, t.Currency))
	}
	if t.to.State != StateCurrent {
		payload["overdue_started_at"] = t.to.OverdueStartedAt.UTC().Format(time.RFC3339)
	}
	return json.Marshal(payload)
}

// notice is the customer's notice of t: entering delinquent, or leaving it.
// None when the state it left is unknown.
func (t transition) notice() (models.NotificationEventType, bool) {
	switch {
	case t.to.State == StateDelinquent:
		return models.NotificationAccountDelinquent, true
	case t.to.State == StateCurrent && t.from.State == StateDelinquent && !t.unread:
		return models.NotificationAccountDelinquencyClosed, true
	}
	return "", false
}

// record writes t to the event log as a host fact, and the customer's notice of entering
// or leaving delinquent, once each: keyed by its invoice, state and instant,
// so a pass that sees it again records nothing.
func record(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, t transition) error {
	data, err := t.data()
	if err != nil {
		return fmt.Errorf("encode delinquency event: %w", err)
	}
	key := fmt.Sprintf("delinquency:%s:%s:%d", t.cause, t.to.State, t.at.UnixMicro())
	currency := t.Currency
	if err := hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID: merchantID, EventType: eventType(t.to.State), SubjectType: "customer", SubjectID: t.CustomerID,
		Currency: &currency, OccurredAt: t.at, Data: data, DedupeKey: key,
	}); err != nil {
		return err
	}
	notice, ok := t.notice()
	if !ok {
		return nil
	}
	overdue := moneyutil.FormatWire(t.to.OverdueAmount, t.Currency)
	fact := billing.NotificationData{Currency: catalog.Currency(t.Currency), OverdueAmount: &overdue, OverdueInvoices: t.to.OverdueInvoices,
		FromState: t.from.State.String(), ToState: t.to.State.String()}
	if t.to.State != StateCurrent {
		since := t.to.OverdueStartedAt.UTC()
		fact.OverdueStartedAt = &since
	}
	raw, err := json.Marshal(fact)
	if err != nil {
		return err
	}
	if _, err := billingfact.Record(ctx, q, billingfact.Fact{
		ID: uuidutil.DerivedV7(t.at, merchantID, key+":notification"), MerchantID: merchantID, CustomerID: t.CustomerID,
		EventType: string(notice), Data: raw, CreatedAt: t.at,
	}); err != nil {
		return fmt.Errorf("record delinquency notification: %w", err)
	}
	return nil
}

// announceOnset records the onset of a's state at at when time began it
// within the lookback: an invoice falling due, or grace running out.
func announceOnset(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, a account, at time.Time) error {
	st := a.at(at)
	if st.State == StateCurrent || !st.Since.After(at.Add(-Lookback)) || !timely(st, a.open) {
		return nil
	}
	return record(ctx, q, merchantID, transition{Key: a.Key, cause: st.Cause, at: st.Since, from: a.at(st.Since), to: st, policy: a.policy})
}

// announceChange records the transition a change made at at, if any: from
// before to after, caused by the invoice cause.
func announceChange(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, before, after account, cause uuid.UUID, at time.Time) error {
	from, to := before.at(at), after.at(at)
	if from.State == to.State {
		return nil
	}
	return record(ctx, q, merchantID, transition{Key: after.Key, cause: cause, at: at, from: from, to: to, policy: after.policy})
}

// notifyOverdue tells the customer once about each of a's open invoices that
// fell due within the lookback: the notice's id derives from the invoice's.
// One with a collection in flight waits for its outcome.
func notifyOverdue(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, a account, at time.Time) error {
	for _, o := range a.open {
		if !o.Open || !o.DueAt.Before(at) || !o.DueAt.After(at.Add(-Lookback)) {
			continue
		}
		due, dueAt := moneyutil.FormatWire(o.Due, a.Currency), o.DueAt.UTC()
		data, err := json.Marshal(billing.NotificationData{InvoiceID: billing.InvoiceID(o.ID), AmountDue: &due, Currency: catalog.Currency(a.Currency), DueAt: &dueAt})
		if err != nil {
			return err
		}
		if _, err := billingfact.Record(ctx, q, billingfact.Fact{
			ID: uuidutil.ChildV7(o.ID, string(models.NotificationInvoiceOverdue)), MerchantID: merchantID, CustomerID: a.CustomerID,
			EventType: string(models.NotificationInvoiceOverdue), Data: data, CreatedAt: at,
		}); err != nil {
			return err
		}
	}
	return nil
}
