package eventlog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/merchant"
)

// NotifyChannelSuffix: a stream's flush notifies "<schema>.eventlog" with
// "openrails <merchant>", so a LISTENing reader reads once its stream moved.
const NotifyChannelSuffix = ".eventlog"

// Event is one fact of a merchant's log. ID names it within the merchant:
// appending an id the log retains appends nothing, so the first fact recorded
// under an id stands.
type Event struct {
	MerchantID  uuid.UUID
	ID          string
	Source      string
	Type        string
	OccurredAt  time.Time
	SubjectType string
	SubjectID   string
	Data        []byte

	// notice: the merchant's host is told of it (eventnotice.Wanted).
	notice bool
}

// AccountIssuer is the issuer an event's account snapshot names for a
// customer: its issuer, "" when it has none, nil when the customer is unknown.
func AccountIssuer(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) (any, error) {
	issuer, err := q.GetEventCustomerIssuer(ctx, gen.GetEventCustomerIssuerParams{MerchantID: merchantID, CustomerID: customerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return issuer, err
}

// EnsureStream creates a merchant's stream, so a reader has its epoch before
// its first fact. Merchant registration calls it.
func EnsureStream(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	return q.EnsureEventLogStream(ctx, merchantID)
}

// Append records e in the transaction q runs in. A transaction OpenRails
// commits numbers its facts into their streams when it commits (the event-log
// stage, after every other lock it takes); any other numbers e now, holding
// its stream until that transaction ends.
func Append(ctx context.Context, q *gen.Queries, e Event) error {
	if e.MerchantID == uuid.Nil || e.ID == "" || e.Type == "" || e.Source == "" {
		return fmt.Errorf("event log: an event needs a merchant, id, source and type")
	}
	if scoped, ok := merchant.FromContext(ctx); ok && scoped.UUID() != e.MerchantID {
		return fmt.Errorf("event log: event merchant differs from the scoped merchant")
	}
	if len(e.Data) == 0 {
		e.Data = []byte("{}")
	}
	// Looked up now, not at commit, where the stream is held. Only host facts
	// are visible on the external event log, so internal notification facts
	// trigger no event_log.updated webhook notice.
	e.notice = e.Source == "host" && eventnotice.Wanted(ctx, q, e.MerchantID)
	if w, ok := db.CommitWork(q, db.StageEventLog, func() *pending { return &pending{} }); ok {
		w.events = append(w.events, e)
		return nil
	}
	return db.Atomic(ctx, q, func(q *gen.Queries) error { return write(ctx, q, []Event{e}) })
}

// pending is a transaction's facts, numbered at commit.
type pending struct{ events []Event }

func (p *pending) Pending() bool { return len(p.events) > 0 }

func (p *pending) Merge(released db.CommitStage) {
	p.events = append(p.events, released.(*pending).events...)
}

func (p *pending) Settle(ctx context.Context, tx pgx.Tx) error {
	events := p.events
	p.events = nil
	return write(ctx, gen.New(tx), events)
}

// write locks every stream the facts touch, in merchant order, numbers each
// merchant's staged facts in a single batched write preserving append order
// and, holding the locks, queues each told merchant's event notice.
func write(ctx context.Context, q *gen.Queries, events []Event) error {
	if len(events) == 0 {
		return nil
	}
	merchants := make([]uuid.UUID, 0, len(events))
	byMerchant := make(map[uuid.UUID][]Event)
	noticeByMerchant := make(map[uuid.UUID]map[string]bool)
	for _, e := range events {
		notices := noticeByMerchant[e.MerchantID]
		if notices == nil {
			notices = make(map[string]bool)
			noticeByMerchant[e.MerchantID] = notices
			merchants = append(merchants, e.MerchantID)
		}
		if _, duplicate := notices[e.ID]; duplicate {
			continue
		}
		notices[e.ID] = e.notice
		byMerchant[e.MerchantID] = append(byMerchant[e.MerchantID], e)
	}
	slices.SortFunc(merchants, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	for _, m := range merchants {
		locked, err := q.TryLockEventLogStream(ctx, m)
		if err != nil {
			return fmt.Errorf("event log: lock stream of %s: %w", m, err)
		}
		if locked == 0 {
			if err := q.EnsureEventLogStream(ctx, m); err != nil {
				return fmt.Errorf("event log: stream of %s: %w", m, err)
			}
			if err := q.LockEventLogStream(ctx, m); err != nil {
				return fmt.Errorf("event log: lock stream of %s: %w", m, err)
			}
		}
	}
	var told []uuid.UUID
	for _, m := range merchants {
		batch := byMerchant[m]
		ids := make([]string, len(batch))
		sources := make([]string, len(batch))
		eventTypes := make([]string, len(batch))
		occurredAts := make([]time.Time, len(batch))
		subjectTypes := make([]string, len(batch))
		subjectIDs := make([]string, len(batch))
		datas := make([][]byte, len(batch))
		for i, e := range batch {
			ids[i] = e.ID
			sources[i] = e.Source
			eventTypes[i] = e.Type
			occurredAts[i] = e.OccurredAt
			subjectTypes[i] = e.SubjectType
			subjectIDs[i] = e.SubjectID
			datas[i] = e.Data
		}
		inserted, err := q.AppendEventLogEvents(ctx, gen.AppendEventLogEventsParams{
			MerchantID:   m,
			Ids:          ids,
			Sources:      sources,
			EventTypes:   eventTypes,
			OccurredAts:  occurredAts,
			SubjectTypes: subjectTypes,
			SubjectIds:   subjectIDs,
			Datas:        datas,
		})
		if err != nil {
			return fmt.Errorf("event log: append %d events for %s: %w", len(batch), m, err)
		}
		if len(inserted) == 0 {
			continue
		}
		if err := q.Notify(ctx, gen.NotifyParams{Channel: db.SchemaOf(q) + NotifyChannelSuffix, Payload: "openrails " + m.String()}); err != nil {
			return fmt.Errorf("event log: notify stream of %s: %w", m, err)
		}
		notices := noticeByMerchant[m]
		if slices.ContainsFunc(inserted, func(id string) bool { return notices[id] }) {
			told = append(told, m)
		}
	}
	for _, m := range told {
		if err := eventnotice.Queue(ctx, q, m); err != nil {
			return err
		}
	}
	return nil
}

// EraseCustomer scrubs checkout attribution and clears a customer's
// notification facts in q's transaction. It returns those notification facts
// as they were, in log order. It takes the stream's lock first, so a fact
// that committed beside it is cleared too.
func EraseCustomer(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) ([]Event, error) {
	if scoped, ok := merchant.FromContext(ctx); ok && scoped.UUID() != merchantID {
		return nil, fmt.Errorf("event log: erasure merchant differs from the scoped merchant")
	}
	if err := q.LockEventLogStream(ctx, merchantID); err != nil {
		return nil, fmt.Errorf("event log: lock stream of %s: %w", merchantID, err)
	}
	if err := q.EraseCustomerCheckoutEventAttribution(ctx, gen.EraseCustomerCheckoutEventAttributionParams{MerchantID: merchantID, CustomerID: customerID}); err != nil {
		return nil, err
	}
	rows, err := q.ListCustomerNotificationFacts(ctx, gen.ListCustomerNotificationFactsParams{MerchantID: merchantID, CustomerID: customerID})
	if err != nil {
		return nil, err
	}
	facts := make([]Event, len(rows))
	for i, r := range rows {
		facts[i] = Event{MerchantID: merchantID, ID: r.ID, Source: "notification", Type: r.EventType, SubjectType: "customer", SubjectID: customerID.String(), Data: r.Data}
	}
	return facts, q.EraseCustomerNotificationFacts(ctx, gen.EraseCustomerNotificationFactsParams{MerchantID: merchantID, CustomerID: customerID})
}
