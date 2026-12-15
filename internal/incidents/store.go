package incidents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
)

// ItemCap is how many items one incident holds open; a new one past it is
// not stored, and counted (items_dropped), unless it is a kept provider
// fact.
const ItemCap = 10_000

// itemCap and overflowLogger are overridden only by package tests.
var (
	itemCap        = ItemCap
	overflowLogger = func() *slog.Logger { return logx.New(nil) }
)

// Incident is what Raise opens, or sees again: one problem of a type about a
// subject, a merchant's or, with Merchant uuid.Nil, the deployment's.
type Incident struct {
	Merchant uuid.UUID
	Type     string
	// PSP is the PSP it is on; part of its identity.
	PSP *uuid.UUID
	// Subject is what it is about within its type and PSP: "" for one per
	// type and PSP, else a cause key, a configuration key or a record.
	Subject string
	// Severity raises the type's for this sighting; a lesser one is the
	// type's.
	Severity Severity
	// Repairing: OpenRails is repairing it; no person is needed yet, and
	// none is told.
	Repairing bool
	// Action is what to do about it; Evidence its latest evidence (a JSON
	// object).
	Action   string
	Evidence []byte
	// Expires is when a new episode of a type resolved by timeout ends by
	// itself.
	Expires *time.Time
	// Run is the PSP read that raised it, a pull.* finding.
	Run *uuid.UUID
	// Import is the import an import.review incident names.
	Import *uuid.UUID
}

// Item is one record an incident is about.
type Item struct {
	Key string
	// Body is what the record was seen with, a JSON object: provider ids,
	// codes and amounts, never a person's details or card data (redacted).
	Body []byte
	// Cleared: seen repaired. An open incident's item clears; a new or closed
	// incident is not raised for it.
	Cleared bool
}

// scope is a merchant id, or NULL for the deployment.
func scope(merchant uuid.UUID) *uuid.UUID {
	if merchant == uuid.Nil {
		return nil
	}
	return &merchant
}

// DefaultKey is the item a raise naming none is about: its subject, else its
// PSP, else its scope.
func DefaultKey(in Incident) string {
	switch {
	case in.Subject != "":
		return in.Subject
	case in.PSP != nil:
		return "psp:" + in.PSP.String()
	case in.Merchant == uuid.Nil:
		return "deployment"
	}
	return "merchant"
}

// SubjectKey is DefaultKey of a stored incident: the key of the item that is
// its subject itself.
func SubjectKey(row gen.BillingIncident) string {
	in := Incident{Subject: row.Subject, PSP: row.PspID}
	if row.MerchantID != nil {
		in.Merchant = *row.MerchantID
	}
	return DefaultKey(in)
}

// Raise opens, or sees again, in's incident with its items, in q's
// transaction (its own when q holds none). A resolved incident opens a new
// episode; a dismissed one stays dismissed while only previously seen items
// recur, and reopens when a brand-new unseen open item arrives; an open one
// clears its acknowledgement and snooze when a brand-new unseen open item
// arrives or it grows graver. An incident whose items all cleared resolves.
// A dismissed kept item (Type.Kept) stores what it is seen with, its incident
// open or not, and opens nothing. It returns the incident as it now stands,
// or none (uuid.Nil id) when only cleared items were seen and no incident
// was open.
func Raise(ctx context.Context, q *gen.Queries, in Incident, items ...Item) (row gen.BillingIncident, err error) {
	t, ok := Lookup(in.Type)
	if !ok {
		return row, fmt.Errorf("incident type %q is not registered", in.Type)
	}
	if in.Merchant == uuid.Nil && !t.Deployment {
		return row, fmt.Errorf("incident type %s is a merchant's", in.Type)
	}
	if len(items) == 0 {
		items = []Item{{Key: DefaultKey(in), Body: in.Evidence}}
	}
	keys := make([]string, 0, len(items))
	for i := range items {
		if items[i].Key == "" {
			return row, fmt.Errorf("incident type %s: an item names its key", in.Type)
		}
		items[i].Body = Redact(items[i].Body)
		keys = append(keys, items[i].Key)
	}
	severity := t.Severity
	if in.Severity != "" && in.Severity.Graver(severity) {
		severity = in.Severity
	}
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		row, err = raise(ctx, q, t, in, severity, items, keys)
		return err
	})
	return row, err
}

func raise(ctx context.Context, q *gen.Queries, t Type, in Incident, severity Severity, items []Item, keys []string) (gen.BillingIncident, error) {
	m := scope(in.Merchant)
	if t.Exclusive {
		lockScope := t.Name
		if m != nil {
			lockScope = m.String() + ":" + t.Name
		}
		if err := q.LockIncidentKeys(ctx, gen.LockIncidentKeysParams{Scope: "openrails.incident_item:" + lockScope, Keys: keys}); err != nil {
			return gen.BillingIncident{}, fmt.Errorf("lock %s keys: %w", t.Name, err)
		}
	}
	if err := q.LockIncidentsForRaise(ctx, gen.LockIncidentsForRaiseParams{Type: t.Name, Subject: in.Subject, MerchantID: m, PspID: in.PSP, Keys: keys}); err != nil {
		return gen.BillingIncident{}, fmt.Errorf("lock %s incidents: %w", t.Name, err)
	}
	before, err := q.GetIncidentByIdentity(ctx, gen.GetIncidentByIdentityParams{Type: t.Name, Subject: in.Subject, MerchantID: m, PspID: in.PSP})
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingIncident{}, err
	}
	stored := map[string]bool{}
	var dismissed []Item
	if exists {
		rows, err := q.ListIncidentItemKeys(ctx, gen.ListIncidentItemKeysParams{IncidentID: before.ID, Keys: keys})
		if err != nil {
			return gen.BillingIncident{}, fmt.Errorf("read %s items: %w", t.Name, err)
		}
		for _, r := range rows {
			stored[r.Key] = true
			if r.Dismissed {
				// A dismissed item is never raised again.
				for i := range items {
					if items[i].Key == r.Key {
						items[i].Cleared = true
						dismissed = append(dismissed, items[i])
					}
				}
			}
		}
	}
	open := slices.ContainsFunc(items, func(i Item) bool { return !i.Cleared })
	hasNewOpen := exists && slices.ContainsFunc(items, func(i Item) bool { return !i.Cleared && !stored[i.Key] })
	if !open && (!exists || before.State == StateResolved) {
		if t.Kept && len(dismissed) > 0 {
			// A dismissed provider fact still stores what it is seen with,
			// its resolved incident left closed.
			_, _, err := storeItems(ctx, q, t, before, dismissed, stored)
			return gen.BillingIncident{}, err
		}
		return gen.BillingIncident{}, nil
	}
	var after gen.BillingIncident
	if !exists {
		after, err = q.InsertIncident(ctx, gen.InsertIncidentParams{MerchantID: m, Type: t.Name, PspID: in.PSP, Subject: in.Subject,
			Severity: string(severity), NeedsPerson: !in.Repairing, Action: text(in.Action), Evidence: Redact(in.Evidence), ExpiresAt: in.Expires,
			LastSeenRun: in.Run, ImportID: in.Import})
		if errors.Is(err, pgx.ErrNoRows) {
			// A racing raise inserted it: see it again, locked.
			return raise(ctx, q, t, in, severity, items, keys)
		}
		if err != nil {
			return gen.BillingIncident{}, fmt.Errorf("open %s incident: %w", t.Name, err)
		}
		before, stored = gen.BillingIncident{}, map[string]bool{}
	} else {
		after, err = see(ctx, q, before, in, severity, open, hasNewOpen)
		if err != nil {
			return gen.BillingIncident{}, err
		}
	}
	held, dropped, err := storeItems(ctx, q, t, after, items, stored)
	if err != nil {
		return after, err
	}
	after.ItemsDropped += dropped
	touched := []uuid.UUID{after.ID}
	if t.Exclusive && after.State != StateResolved {
		// Only what this incident now holds open leaves the others.
		open := held
		if len(open) > 0 {
			moved, err := q.ClearItemsElsewhere(ctx, gen.ClearItemsElsewhereParams{Type: t.Name, Keys: open, IncidentID: after.ID, MerchantID: m})
			if err != nil {
				return after, fmt.Errorf("move %s items: %w", t.Name, err)
			}
			for _, r := range moved {
				touched = append(touched, r.IncidentID)
			}
		}
	}
	closed, err := settle(ctx, q, touched)
	if err != nil {
		return after, err
	}
	for _, c := range closed {
		if c.BillingIncident.ID == after.ID {
			after = c.BillingIncident
			continue
		}
		if err := changed(ctx, q, previous(c.BillingIncident, c.PreviousState), c.BillingIncident); err != nil {
			return after, err
		}
	}
	if err := changed(ctx, q, before, after); err != nil {
		return after, err
	}
	return after, nil
}

// see updates a locked incident seen again; seeing only cleared items
// changes neither its severity nor whether it needs a person. A brand-new
// unseen open item reopens a dismissed incident and clears acknowledgement
// and snooze on an open incident. An open incident that grows graver also
// loses its acknowledgement and snooze.
func see(ctx context.Context, q *gen.Queries, f gen.BillingIncident, in Incident, severity Severity, open, hasNewOpen bool) (gen.BillingIncident, error) {
	// Dismissed stays so while only previously seen items recur; a brand-new
	// unseen open item reopens it so future failures in a rolled-up bucket are
	// never silently muted.
	reopen := f.State == StateResolved || (f.State == StateDismissed && hasNewOpen)
	keep := f.State == StateDismissed && !reopen
	wake := f.State == StateOpen && hasNewOpen
	needs := !in.Repairing
	graver := false
	if !reopen && f.State == StateOpen {
		if Severity(f.Severity).Graver(severity) {
			severity = Severity(f.Severity)
		} else {
			graver = severity.Graver(Severity(f.Severity))
		}
		needs = needs || f.NeedsPerson
	}
	if f.State == StateDismissed && !reopen || !open {
		severity, needs, graver = Severity(f.Severity), f.NeedsPerson && !reopen, false
	}
	row, err := q.SeeIncident(ctx, gen.SeeIncidentParams{ID: f.ID, Reopen: reopen, Wake: wake, Graver: graver, Severity: string(severity), NeedsPerson: needs,
		Keep: keep, Action: text(in.Action), Evidence: Redact(in.Evidence), ExpiresAt: in.Expires, ImportID: in.Import, LastSeenRun: in.Run})
	if err != nil {
		return row, fmt.Errorf("see %s incident: %w", f.Type, err)
	}
	return row, nil
}

// storeItems records a locked incident's items (known are the keys it
// already stores): a new one past the cap of open items is counted, not
// stored, except a kept provider fact, which is always kept; a dismissed one
// stays dismissed. It answers the keys it holds open and how many new items
// were dropped past the cap.
func storeItems(ctx context.Context, q *gen.Queries, t Type, f gen.BillingIncident, items []Item, known map[string]bool) ([]string, int64, error) {
	room := -1
	if !t.Kept {
		n, err := q.CountOpenIncidentItems(ctx, f.ID)
		if err != nil {
			return nil, 0, fmt.Errorf("count %s items: %w", t.Name, err)
		}
		room = max(itemCap-int(n), 0)
	}
	var open []string
	var added, dropped int
	for _, i := range items {
		if !known[i.Key] {
			if i.Cleared {
				continue
			}
			if room >= 0 && added >= room {
				dropped++
				continue
			}
			added++
			known[i.Key] = true
		}
		// A closed incident's items are cleared as it is.
		cleared := i.Cleared || f.State == StateResolved
		if err := q.UpsertIncidentItem(ctx, gen.UpsertIncidentItemParams{IncidentID: f.ID, MerchantID: f.MerchantID, Type: t.Name, Key: i.Key,
			Body: i.Body, Cleared: cleared, Kept: t.Kept}); err != nil {
			return nil, 0, fmt.Errorf("record %s item %q: %w", t.Name, i.Key, err)
		}
		if !cleared {
			open = append(open, i.Key)
		}
	}
	if dropped == 0 {
		return open, 0, nil
	}
	if err := q.CountDroppedIncidentItems(ctx, gen.CountDroppedIncidentItemsParams{ID: f.ID, Dropped: int64(dropped)}); err != nil {
		return open, 0, err
	}
	totalDropped := f.ItemsDropped + int64(dropped)
	attrs := []any{
		"incident_id", f.ID.String(),
		"type", t.Name,
		"subject", f.Subject,
		"item_cap", itemCap,
		"dropped_now", dropped,
		"items_dropped", totalDropped,
	}
	if f.MerchantID != nil {
		attrs = append(attrs, "merchant_id", f.MerchantID.String())
	}
	if f.ItemsDropped == 0 {
		overflowLogger().ErrorContext(ctx, "incident item cap reached; dropping new items", attrs...)
	} else {
		overflowLogger().WarnContext(ctx, "incident item cap exceeded; additional items dropped", attrs...)
	}
	return open, int64(dropped), nil
}

// settle resolves the locked incidents among ids left with no open item.
func settle(ctx context.Context, q *gen.Queries, ids []uuid.UUID) ([]gen.SettleIncidentsRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	closed, err := q.SettleIncidents(ctx, sortedUnique(ids))
	if err != nil {
		return nil, fmt.Errorf("settle incidents: %w", err)
	}
	return closed, nil
}

// itemsCleared settles the incidents of items a statement just cleared and
// tells of those that resolved.
func itemsCleared(ctx context.Context, q *gen.Queries, rows []gen.BillingIncidentItem) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.IncidentID)
	}
	closed, err := settle(ctx, q, ids)
	if err != nil {
		return err
	}
	for _, c := range closed {
		if err := changed(ctx, q, previous(c.BillingIncident, c.PreviousState), c.BillingIncident); err != nil {
			return err
		}
	}
	return nil
}

// previous is f as it stood in state before a statement closed it.
func previous(f gen.BillingIncident, state string) gen.BillingIncident {
	f.State = state
	if state == StateOpen {
		f.ResolvedAt = nil
	}
	return f
}

// Clear clears the merchant's open items of a type with these keys,
// whatever incident holds them; an incident whose last item cleared
// resolves. An item a person approved waits for its work (Acted). It answers
// how many cleared.
func Clear(ctx context.Context, q *gen.Queries, merchant uuid.UUID, typ string, keys ...string) (int64, error) {
	return clear(ctx, q, merchant, typ, nil, "", keys)
}

// ClearSubject is Clear for the items of the type's incident about subject.
func ClearSubject(ctx context.Context, q *gen.Queries, merchant uuid.UUID, typ, subject string, keys ...string) (int64, error) {
	return clear(ctx, q, merchant, typ, &subject, "", keys)
}

// ClearPrefix is Clear for the items of the type's incidents whose subject
// begins with prefix: one problem of a type that holds several.
func ClearPrefix(ctx context.Context, q *gen.Queries, merchant uuid.UUID, typ, prefix string, keys ...string) (int64, error) {
	return clear(ctx, q, merchant, typ, nil, prefix, keys)
}

func clear(ctx context.Context, q *gen.Queries, merchant uuid.UUID, typ string, subject *string, prefix string, keys []string) (n int64, err error) {
	if len(keys) == 0 {
		return 0, nil
	}
	m := scope(merchant)
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		rows, err := q.ListOpenItemsToClear(ctx, gen.ListOpenItemsToClearParams{Type: typ, Keys: keys, MerchantID: m, Subject: subject, Prefix: prefix})
		if err != nil {
			return err
		}
		cleared, err := clearItems(ctx, q, m, rows, true)
		n = int64(len(cleared))
		return err
	})
	return n, err
}

// ClearItems clears items a caller selected (an index read), locking their
// incidents first; those still open and unchanged clear, but for one whose
// approved work has not all succeeded, and an incident whose last item
// cleared resolves.
func ClearItems(ctx context.Context, q *gen.Queries, merchant uuid.UUID, rows []gen.BillingIncidentItem) (n int64, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		cleared, err := clearItems(ctx, q, scope(merchant), rows, true)
		n = int64(len(cleared))
		return err
	})
	return n, err
}

// clearItems clears rows still open and unchanged; approvedWait leaves an
// item a person approved open until its work succeeded.
func clearItems(ctx context.Context, q *gen.Queries, m *uuid.UUID, rows []gen.BillingIncidentItem, approvedWait bool) ([]gen.BillingIncidentItem, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	type pick struct {
		IncidentID uuid.UUID `json:"incident_id"`
		Key        string    `json:"key"`
		LastSeenAt time.Time `json:"last_seen_at"`
	}
	ids := make([]uuid.UUID, len(rows))
	sel := make([]pick, len(rows))
	for i, r := range rows {
		ids[i], sel[i] = r.IncidentID, pick{r.IncidentID, r.Key, r.LastSeenAt}
	}
	if err := q.LockIncidents(ctx, gen.LockIncidentsParams{Ids: sortedUnique(ids), MerchantID: m}); err != nil {
		return nil, fmt.Errorf("lock incidents: %w", err)
	}
	picked, err := json.Marshal(sel)
	if err != nil {
		return nil, err
	}
	cleared, err := q.ClearSelectedItems(ctx, gen.ClearSelectedItemsParams{Selected: picked, ApprovedWait: approvedWait})
	if err != nil {
		return nil, fmt.Errorf("clear incident items: %w", err)
	}
	return cleared, itemsCleared(ctx, q, cleared)
}

// Resolve resolves the incident of a cause that no longer holds, open or
// dismissed, with every item it holds. Seen again, it opens a new episode.
func Resolve(ctx context.Context, q *gen.Queries, merchant uuid.UUID, typ string, psp *uuid.UUID, subject string) (n int64, err error) {
	m := scope(merchant)
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		rows, err := q.ResolveIncidentOf(ctx, gen.ResolveIncidentOfParams{Type: typ, Subject: subject, MerchantID: m, PspID: psp})
		if err != nil {
			return err
		}
		n = int64(len(rows))
		closed := make([]Closed, 0, len(rows))
		for _, r := range rows {
			closed = append(closed, Closed{r.BillingIncident, r.PreviousState})
		}
		return Closing(ctx, q, closed)
	})
	return n, err
}

// ResolveBy is Resolve recording who resolved it and why: a person, or
// OpenRails (no actor) with its reason.
func ResolveBy(ctx context.Context, q *gen.Queries, merchant uuid.UUID, typ string, psp *uuid.UUID, subject, actor, reason string) (n int64, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		rows, err := q.ResolveIncidentOf(ctx, gen.ResolveIncidentOfParams{Type: typ, Subject: subject, MerchantID: scope(merchant), PspID: psp})
		if err != nil || len(rows) == 0 {
			return err
		}
		n = int64(len(rows))
		ids := make([]uuid.UUID, 0, len(rows))
		closed := make([]Closed, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.BillingIncident.ID)
			closed = append(closed, Closed{r.BillingIncident, r.PreviousState})
		}
		if err := q.AttributeIncidentClose(ctx, gen.AttributeIncidentCloseParams{Ids: ids, ResolvedBy: text(actor), Reason: text(reason)}); err != nil {
			return err
		}
		return Closing(ctx, q, closed)
	})
	return n, err
}

// Closed is an incident a statement just closed, with its state before.
type Closed struct {
	Incident gen.BillingIncident
	Before   string
}

// Closing clears the items of incidents a statement just closed, in its
// transaction, and tells of each.
func Closing(ctx context.Context, q *gen.Queries, rows []Closed) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.Incident.ID)
	}
	if _, err := q.ClearIncidentItems(ctx, ids); err != nil {
		return fmt.Errorf("clear closed incidents' items: %w", err)
	}
	for _, r := range rows {
		prev := previous(r.Incident, r.Before)
		if err := resetNoticeEndpoints(ctx, q, prev, r.Incident); err != nil {
			return err
		}
		if err := changed(ctx, q, prev, r.Incident); err != nil {
			return err
		}
	}
	return nil
}

// Close resolves (state resolved) or dismisses (state dismissed) one
// incident as actor's, with why; an empty actor is OpenRails'. A dismissed
// incident keeps its items, and resolves when they clear. It answers the
// incident, or pgx.ErrNoRows when it was not open (or, to resolve, dismissed).
func Close(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID, state, actor, reason string) (gen.BillingIncident, error) {
	return CloseAt(ctx, q, merchant, id, state, actor, reason, time.Time{})
}

// CloseAt is Close at at, on its caller's clock (a breaker's); zero is now.
func CloseAt(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID, state, actor, reason string, at time.Time) (row gen.BillingIncident, err error) {
	var when *time.Time
	if !at.IsZero() {
		at = at.UTC()
		when = &at
	}
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		m := scope(merchant)
		if err := q.LockIncidents(ctx, gen.LockIncidentsParams{Ids: []uuid.UUID{id}, MerchantID: m}); err != nil {
			return err
		}
		before, err := q.GetIncident(ctx, gen.GetIncidentParams{ID: id, MerchantID: m})
		if err != nil {
			return err
		}
		row, err = q.CloseIncident(ctx, gen.CloseIncidentParams{ID: id, MerchantID: m, State: state, ResolvedBy: text(actor), Reason: text(reason), At: when})
		if err != nil {
			return err
		}
		if state == StateResolved {
			if _, err := q.ClearIncidentItems(ctx, []uuid.UUID{id}); err != nil {
				return err
			}
		}
		if err := resetNoticeEndpoints(ctx, q, before, row); err != nil {
			return err
		}
		return changed(ctx, q, before, row)
	})
	return row, err
}

// ClearByPerson is Clear for an item a person settled: an incident whose
// last item it was resolves as theirs.
func ClearByPerson(ctx context.Context, q *gen.Queries, merchant uuid.UUID, typ, key, actor, reason string) (n int64, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		m := scope(merchant)
		rows, err := q.ListOpenItemsToClear(ctx, gen.ListOpenItemsToClearParams{Type: typ, Keys: []string{key}, MerchantID: m})
		if err != nil {
			return err
		}
		cleared, err := clearItems(ctx, q, m, rows, false)
		if err != nil || len(cleared) == 0 {
			return err
		}
		n = int64(len(cleared))
		ids := make([]uuid.UUID, 0, len(cleared))
		for _, r := range cleared {
			ids = append(ids, r.IncidentID)
		}
		return q.AttributeIncidentClose(ctx, gen.AttributeIncidentCloseParams{Ids: sortedUnique(ids), ResolvedBy: text(actor), Reason: text(reason)})
	})
	return n, err
}

// ClearItemByPerson clears one open item a person settled; an incident
// whose last item it was resolves as theirs.
func ClearItemByPerson(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID, key, actor, reason string) error {
	return db.Atomic(ctx, q, func(q *gen.Queries) error {
		item, err := q.GetOpenIncidentItem(ctx, gen.GetOpenIncidentItemParams{IncidentID: id, Key: key})
		if err != nil {
			return err
		}
		cleared, err := clearItems(ctx, q, scope(merchant), []gen.BillingIncidentItem{item}, false)
		if err != nil || len(cleared) == 0 {
			return err
		}
		return q.AttributeIncidentClose(ctx, gen.AttributeIncidentCloseParams{Ids: []uuid.UUID{id}, ResolvedBy: text(actor), Reason: text(reason)})
	})
}

// DismissItem closes one open item as a person's, with why: it clears, its
// key seen again raises nothing, and an incident whose last item it was
// resolves as theirs. It answers whether the item was open.
func DismissItem(ctx context.Context, q *gen.Queries, merchant, id uuid.UUID, key, actor, reason string) (dismissed bool, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		m := scope(merchant)
		if err := q.LockIncidents(ctx, gen.LockIncidentsParams{Ids: []uuid.UUID{id}, MerchantID: m}); err != nil {
			return err
		}
		rows, err := q.DismissIncidentItem(ctx, gen.DismissIncidentItemParams{IncidentID: id, Key: key, Actor: actor, Reason: reason, MerchantID: m})
		if err != nil {
			return err
		}
		if dismissed = len(rows) > 0; !dismissed {
			return nil
		}
		if err := itemsCleared(ctx, q, rows); err != nil {
			return err
		}
		return q.AttributeIncidentClose(ctx, gen.AttributeIncidentCloseParams{Ids: []uuid.UUID{id}, ResolvedBy: text(actor), Reason: text(reason)})
	})
	return dismissed, err
}

// DowngradeBackgroundOrphans reclassifies locked open customer.unlinked
// orphan.unplaced incidents that hold only kept transaction items (no live
// subscription, price, event, or placement_error) to low severity and
// needs_person = false, updating their grouped operator notices.
func DowngradeBackgroundOrphans(ctx context.Context, q *gen.Queries, merchant uuid.UUID, ids []uuid.UUID) (n int64, err error) {
	if len(ids) == 0 {
		return 0, nil
	}
	unique := sortedUnique(ids)
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		if err := q.LockIncidents(ctx, gen.LockIncidentsParams{Ids: unique, MerchantID: scope(merchant)}); err != nil {
			return fmt.Errorf("lock incidents: %w", err)
		}
		rows, err := q.DowngradeBackgroundOrphans(ctx, gen.DowngradeBackgroundOrphansParams{Ids: unique, MerchantID: merchant})
		if err != nil {
			return fmt.Errorf("downgrade background orphans: %w", err)
		}
		n = int64(len(rows))
		for _, r := range rows {
			before := r.BillingIncident
			before.Severity = r.PreviousSeverity
			before.NeedsPerson = r.PreviousNeedsPerson
			if err := changed(ctx, q, before, r.BillingIncident); err != nil {
				return err
			}
		}
		return nil
	})
	return n, err
}

// Incident states.
const (
	StateOpen      = "open"
	StateResolved  = "resolved"
	StateDismissed = "dismissed"
)

func text(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func sortedUnique(ids []uuid.UUID) []uuid.UUID {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(out)
}

// sensitive are body keys that may name a person or a card: Redact drops
// them wherever they nest.
var sensitive = []string{"email", "customer_email", "first_name", "last_name", "full_name", "customer_name", "billing_name",
	"address", "billing_address", "shipping_address", "phone", "ip", "ip_address", "card_number", "pan", "cvv", "cvc", "account_number"}

// Redact drops what may name a person or a card from a JSON object, wherever
// it nests; anything that is not a JSON object is returned as it is.
func Redact(body []byte) []byte {
	if len(body) == 0 {
		return nil
	}
	var v map[string]any
	if json.Unmarshal(body, &v) != nil {
		return body
	}
	if !redact(v) {
		return body
	}
	out, err := json.Marshal(v)
	if err != nil {
		return body
	}
	return out
}

func redact(v any) bool {
	changed := false
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if slices.Contains(sensitive, strings.ToLower(k)) {
				delete(v, k)
				changed = true
				continue
			}
			changed = redact(e) || changed
		}
	case []any:
		for _, e := range v {
			changed = redact(e) || changed
		}
	}
	return changed
}
