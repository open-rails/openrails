package usagestreams

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/customerkey"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// batch is a sync's or an endpoint call's events as read before its
// transaction: each names its customer by id and has an id and a currency,
// or is refused early, by index.
type batch struct {
	events []billing.UsageEvent
	early  map[int]error
	reg    currency.Registry
}

// prepare reads what a batch's transaction needs first, each in one read:
// its customers' keys. An event
// with no id is given a UUIDv7, and one that did not decode from JSON is
// refused early. A new
// customer's accounts then open, and their postings queue, in a short
// transaction of their own: syncs that carry its first usage wait on each
// other only for that, never for each other's whole sync. A stream that may
// be forgotten (stream, zero for the events route) opens none ahead: its
// sync opens what it takes, if it takes any.
func (s Syncer) prepare(ctx context.Context, merchant uuid.UUID, stream uuid.UUID, events []billing.UsageEvent) (*batch, error) {
	reg, err := merchantconfig.NewStore(s.DB).Registry(ctx)
	if err != nil {
		return nil, err
	}
	b := &batch{events: slices.Clone(events), early: map[int]error{}, reg: reg}
	for i := range b.events {
		if b.events[i].ID == "" {
			b.events[i].ID = uuid.Must(uuid.NewV7()).String()
		}
		if err := b.events[i].DecodeError(); err != nil {
			b.early[i] = decodeRefusal(err)
		}
	}
	if err := s.customers(ctx, merchant, b); err != nil {
		return nil, err
	}
	if stream != uuid.Nil && mayBeForgotten(stream, s.Now()) {
		return b, nil
	}
	if err := s.openAccounts(ctx, merchant, b); err != nil {
		return nil, intakeTxError(ctx, err)
	}
	return b, nil
}

// customers names each event's customer by id: an event naming it by key
// takes the id of the merchant's customer holding the key, every key
// resolved in one read. An event naming both, a key no key can be or one no
// customer holds is refused early, naming no customer.
func (s Syncer) customers(ctx context.Context, merchant uuid.UUID, b *batch) error {
	var keys []string
	for i, u := range b.events {
		switch {
		case u.CustomerKey == "" || b.early[i] != nil:
		case !u.CustomerID.IsZero():
			b.early[i] = invalid("customer_key", "name the customer by customer_id or customer_key, not both")
		default:
			if err := customerkey.Check(u.CustomerKey); err != nil {
				b.early[i] = invalid("customer_key", "%s", err)
				continue
			}
			keys = append(keys, u.CustomerKey)
		}
	}
	if len(keys) == 0 && len(b.early) == 0 {
		return nil
	}
	found, err := customerkey.Resolve(ctx, s.DB.Gen(ctx), merchant, keys)
	if err != nil {
		return err
	}
	for i, u := range b.events {
		if u.CustomerKey == "" {
			continue
		}
		id, ok := found[u.CustomerKey]
		if !ok && b.early[i] == nil {
			b.early[i] = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "no customer of the merchant holds the key").WithParam("customer_key")
		}
		if b.early[i] != nil {
			id = billing.CustomerID{}
		}
		b.events[i].CustomerID = id
	}
	return nil
}

// currencies gives each event naming no currency the one the merchant's
// metered prices price its event type in, every type read at once; with none
// or several, or a price in any money currency, the event is refused early.
func inferUsageCurrencies(ctx context.Context, q *gen.Queries, merchant uuid.UUID, b *batch, asOf time.Time) error {
	var types []string
	for i, u := range b.events {
		if b.early[i] == nil && u.Currency == "" && u.EventType != "" && !slices.Contains(types, u.EventType) {
			types = append(types, u.EventType)
		}
	}
	if len(types) == 0 {
		return nil
	}
	var fence []string
	for i, u := range b.events {
		eventType := strings.TrimSpace(u.EventType)
		if b.early[i] == nil && eventType != "" && !slices.Contains(fence, eventType) {
			fence = append(fence, eventType)
		}
	}
	if err := q.ShareUsageEventTypes(ctx, gen.ShareUsageEventTypesParams{MerchantID: merchant, EventTypes: fence}); err != nil {
		return err
	}
	rows, err := q.ListEventTypeCurrencies(ctx, gen.ListEventTypeCurrenciesParams{MerchantID: merchant, EventTypes: types})
	if err != nil {
		return err
	}
	priced := map[string][]gen.ListEventTypeCurrenciesRow{}
	for _, r := range rows {
		priced[r.EventType] = append(priced[r.EventType], r)
	}
	for i, u := range b.events {
		if b.early[i] != nil || u.Currency != "" {
			continue
		}
		at := u.Timestamp
		if at.IsZero() {
			at = asOf
		}
		switch in := eventCurrencies(priced[u.EventType], u.CustomerID.UUID(), at.Truncate(time.Microsecond), asOf); {
		case u.EventType == "":
		case len(in) == 1 && in[0] != nil:
			b.events[i].Currency = catalog.Currency(*in[0])
		case len(in) == 0:
			b.early[i] = invalid("currency", "currency is required: no metered price prices event type %q", u.EventType)
		case slices.Contains(in, nil):
			b.early[i] = invalid("currency", "currency is required: a metered price prices event type %q in any currency", u.EventType)
		default:
			b.early[i] = invalid("currency", "currency is required: event type %q is priced in more than one currency", u.EventType)
		}
	}
	return nil
}

func eventCurrencies(rows []gen.ListEventTypeCurrenciesRow, customer uuid.UUID, at, asOf time.Time) []*string {
	var out []*string
	for _, row := range rows {
		if row.EffectiveFrom != nil && at.Before(*row.EffectiveFrom) ||
			row.EffectiveUntil != nil && !at.Before(*row.EffectiveUntil) {
			continue
		}
		if row.CustomerID != nil && (*row.CustomerID != customer ||
			row.RecordedAt != nil && asOf.Before(*row.RecordedAt) ||
			row.SupersededAt != nil && !asOf.Before(*row.SupersededAt)) {
			continue
		}
		if !slices.ContainsFunc(out, func(c *string) bool {
			return c == nil && row.Currency == nil || c != nil && row.Currency != nil && *c == *row.Currency
		}) {
			out = append(out, row.Currency)
		}
	}
	return out
}

// openAccounts opens, in a short transaction, the accounts of the batch's
// events that intake takes (UsageCurrencies.Check) and this replica has not
// opened and queued. It opens nothing for an event intake refuses, nor while
// the event store is out of reach.
func (s Syncer) openAccounts(ctx context.Context, merchant uuid.UUID, b *batch) error {
	if store := s.DB.EventStore(); store == nil || store.Availability() != nil {
		return nil
	}
	now := s.Now()
	check := &intake{Syncer: s, b: b}
	units := s.Ledger.UsageCurrencies()
	var items []ledger.UsageItem
	for i, u := range b.events {
		if b.early[i] != nil || u.Currency == "" {
			continue
		}
		item, err := check.usageItem(u)
		if err == nil {
			err = units.Check(ctx, &item, now)
		}
		if err == nil {
			items = append(items, item)
		}
	}
	accounts := s.Ledger.NewUsageAccounts(merchant, items, now)
	if len(accounts) == 0 {
		return nil
	}
	return s.Ledger.EnsureUsageAccounts(ctx, merchant, accounts, now, func(ctx context.Context, mine []ledger.UsageAccountDue) error {
		return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "transaction_timeout", Value: strconv.Itoa(int(allowances.SyncTimeout / time.Millisecond)), IsLocal: true}); err != nil {
				return err
			}
			if err := setLockTimeout(ctx, q, lockBudget); err != nil {
				return err
			}
			return s.Ledger.WithDatabase(s.DB.NewWithPgxTx(tx)).OpenUsageAccounts(ctx, q, merchant, mine)
		})
	})
}

// intake is one attempt of taking a batch's events in, in its caller's
// transaction: a stream's sync, or the endpoint's call (stream zero).
type intake struct {
	Syncer
	ctx      context.Context
	q        *gen.Queries
	merchant uuid.UUID
	now      time.Time
	ledger   *ledger.Service
	b        *batch
	streamID uuid.UUID
	// kind names the attempt at its failpoints.
	kind string
	// settled is what intake took, which the store takes before it commits.
	settled *ledger.UsageSettlement
	// storedQueued are the events an earlier copy stored whose postings the
	// intake queues.
	storedQueued []eventstore.UsageEvent
	refused      []billing.UsageEventRefusal
	// expiresBefore, when set, refuses an event dated before it whose
	// earlier copy is not found: one could have been stored and dropped.
	expiresBefore time.Time
	// errs are the refusals by index, which a later copy in the batch answers
	// too.
	errs map[int]error
}

func (s Syncer) newIntake(ctx context.Context, q *gen.Queries, tx pgx.Tx, merchant uuid.UUID, now time.Time, b *batch, stream uuid.UUID, kind string) *intake {
	return &intake{Syncer: s, ctx: ctx, q: q, merchant: merchant, now: now, ledger: s.Ledger.WithDatabase(s.DB.NewWithPgxTx(tx)), b: b, streamID: stream, kind: kind,
		settled: ledger.NewUsageSettlement(s.DB.EventStore()), refused: []billing.UsageEventRefusal{}, errs: map[int]error{}}
}

// eventID is event i's identity.
func (r *intake) eventID(i int) uuid.UUID {
	u := r.b.events[i]
	return eventstore.EventID(billing.MerchantID(r.merchant), u.Source, u.ID)
}

// settle takes the batch's events in, all of them or none. An event whose
// identity an earlier event of the batch has is answered as that one is: the
// first copy wins. expired, when set, refuses every event (stored refused).
// With lookup, each event's earlier copy stored since then is found by its
// id, under whichever customer: a refused copy answers its refusal, a stored
// one is answered stored (its posting queued as the copy says) and not taken
// again: allowances and grace windows read its stamp in the store once.
// Without it nothing is read from the store.
func (r *intake) settle(lookup bool, since time.Time, expired error) error {
	ids := make([]uuid.UUID, len(r.b.events))
	first := map[uuid.UUID]int{}
	copyOf := map[int]int{}
	var probe []uuid.UUID
	for i := range r.b.events {
		ids[i] = r.eventID(i)
		if j, ok := first[ids[i]]; ok {
			copyOf[i] = j
			continue
		}
		first[ids[i]] = i
		probe = append(probe, ids[i])
	}
	if expired != nil {
		for i := range r.b.events {
			if _, dup := copyOf[i]; !dup {
				r.refuse(i, expired)
			}
		}
		r.answerCopies(copyOf)
		return nil
	}
	if store := r.DB.EventStore(); store != nil && lookup {
		stored, err := store.StoredSince(r.ctx, since, probe)
		if err != nil {
			return err
		}
		r.settled.SetStored(stored)
	}
	// Infer currency under the same fence as the rating snapshot.
	if err := inferUsageCurrencies(r.ctx, r.q, r.merchant, r.b, r.now); err != nil {
		return err
	}
	stored := r.settled.Stored()
	var copies []eventstore.UsageEvent
	var items []ledger.UsageItem
	var index []int
	for i, u := range r.b.events {
		if _, dup := copyOf[i]; dup {
			continue
		}
		if c, ok := stored[ids[i]]; ok {
			if c.Outcome == eventstore.UsageRefused {
				r.answer(i, storedRefusal(c.Refusal, i))
			} else {
				copies = append(copies, c)
			}
			continue
		}
		if err := r.b.early[i]; err != nil {
			r.refuse(i, prefixParam(err, fmt.Sprintf("events[%d]", i)))
			continue
		}
		if r.expires(u) {
			r.refuse(i, apperr.New(http.StatusUnprocessableEntity, billing.CodeUsageExpired,
				"the event is dated longer ago than the event store keeps raw usage, less a day: an earlier copy may have been stored and dropped since, so it is not billed").
				WithParam(fmt.Sprintf("events[%d].timestamp", i)))
			continue
		}
		item, err := r.usageItem(u)
		if err != nil {
			if _, coded := asCoded(err); !coded {
				return err
			}
			r.refuse(i, prefixParam(err, fmt.Sprintf("events[%d]", i)))
			continue
		}
		item.EventID, item.StreamID = ids[i], r.streamID
		items = append(items, item)
		index = append(index, i)
	}
	if len(copies) > 0 {
		queued, err := r.ledger.StoredUsage(r.ctx, r.q, r.merchant, copies)
		if err != nil {
			return err
		}
		r.storedQueued = queued
	}
	if len(items) > 0 {
		in, err := r.ledger.PrepareUsageTx(r.ctx, r.q, r.settled, items)
		if err != nil {
			return err
		}
		r.ledger.CommitUsageTx(r.q, in)
		for j, res := range in.Results {
			if res.Err == nil {
				continue
			}
			if _, coded := asCoded(res.Err); !coded {
				return res.Err
			}
			r.refuse(index[j], prefixParam(res.Err, fmt.Sprintf("events[%d]", index[j])))
		}
	}
	r.answerCopies(copyOf)
	return nil
}

// expires is whether u is dated, less clockSkew, before expiresBefore. One
// dated outside the ingest window is left to its refusal.
func (r *intake) expires(u billing.UsageEvent) bool {
	if r.expiresBefore.IsZero() || u.Timestamp.IsZero() || u.Timestamp.Before(r.now.Add(-retention.UsageIngestWindow)) {
		return false
	}
	return u.Timestamp.Add(-clockSkew).Before(r.expiresBefore)
}

// decodeRefusal refuses an event that did not decode from JSON: a field of
// the wrong type, one the event does not declare, or a value its type does
// not parse (a customer id or a timestamp). It echoes no value, and no field
// name that is a card number.
func decodeRefusal(err error) error {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" && !cardguard.ContainsPAN(typeErr.Field) {
		return invalid(typeErr.Field, "%s is invalid", typeErr.Field)
	}
	if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		field = strings.Trim(field, `"`)
		if cardguard.ContainsPAN(field) {
			return apperr.New(http.StatusBadRequest, billing.CodeUnknownField, "unknown field "+cardguard.Redacted)
		}
		return apperr.New(http.StatusBadRequest, billing.CodeUnknownField, "unknown field "+field).WithParam(field)
	}
	return apperr.Invalidf("the event is not a usage event: a field has the wrong type or format")
}

// withinTimeout is intake's last statement: one that ran past its timeout
// less the margin rolls back.
func (r *intake) withinTimeout() error {
	elapsed, err := r.q.SyncElapsed(r.ctx)
	if err != nil {
		return err
	}
	if time.Duration(elapsed)*time.Microsecond > allowances.SyncTimeout-commitMargin {
		return errIntakeTimeout
	}
	return nil
}

// answerCopies answers each later copy in the batch as its first copy was.
func (r *intake) answerCopies(copyOf map[int]int) {
	for i, j := range copyOf {
		if err, ok := r.errs[j]; ok {
			r.answer(i, reparam(err, j, i))
		}
	}
	slices.SortFunc(r.refused, func(a, b billing.UsageEventRefusal) int { return cmp.Compare(a.Index, b.Index) })
}

// storedRefusal answers an event whose stored copy was refused with code.
func storedRefusal(code billing.ErrorCode, i int) error {
	status, meaning := http.StatusUnprocessableEntity, "the usage event was refused when an earlier copy of it was stored"
	if info, ok := billing.LookupErrorCode(code); ok {
		status = info.Status
		if info.Meaning != "" {
			meaning = info.Meaning
		}
	}
	return apperr.New(status, code, meaning).WithParam(fmt.Sprintf("events[%d]", i))
}

// reparam is a refusal of event from named as event to's.
func reparam(err error, from, to int) error {
	coded, ok := asCoded(err)
	if !ok {
		return err
	}
	out := *coded
	old, now := fmt.Sprintf("events[%d]", from), fmt.Sprintf("events[%d]", to)
	if rest, found := strings.CutPrefix(out.Param, old); found {
		out.Param = now + rest
	}
	return &out
}

// answer answers event i refused without storing it.
func (r *intake) answer(i int, err error) {
	status, details := Details(err)
	r.errs[i] = err
	r.refused = append(r.refused, billing.UsageEventRefusal{Index: i, ID: r.b.events[i].ID, Status: status, Error: &details})
}

// refuse answers event i refused and has the store keep it with its code.
func (r *intake) refuse(i int, err error) {
	u := r.b.events[i]
	r.answer(i, err)
	_, details := Details(err)
	occurred := u.Timestamp.UTC()
	if u.Timestamp.IsZero() {
		occurred = r.now.UTC()
	}
	admitted := occurred
	if u.AdmittedAt != nil {
		admitted = u.AdmittedAt.UTC()
	}
	r.settled.Refuse(eventstore.UsageEvent{EventID: r.eventID(i), CustomerID: u.CustomerID, Currency: ledger.NormalizeCurrency(string(u.Currency)),
		EventType: u.EventType, Invoker: u.Invoker, Refusal: details.Code, Source: u.Source, ID: u.ID,
		StreamID: r.streamID, OccurredAt: occurred, AdmittedAt: admitted})
}

// store has the event store take the intake's events, its last step before
// it commits. Events an earlier copy holds (found in settle) are not taken
// again. Every taken event's posting is queued, those too. What the events
// it took count of rate allowances counts once the transaction ends,
// committed or not: their resend finds them stored and counts nothing.
func (r *intake) store(closed ...eventstore.UsageEvent) error {
	events := r.settled.Events()
	if len(events) == 0 && len(r.storedQueued) == 0 && len(closed) == 0 {
		return nil
	}
	store := r.DB.EventStore()
	if store == nil {
		return eventstore.Required("usage")
	}
	held := r.settled.Stored()
	queued := slices.Clone(r.storedQueued)
	var fresh []eventstore.UsageEvent
	for _, e := range events {
		if e.Outcome != eventstore.UsageRefused {
			queued = append(queued, e)
		}
		if _, ok := held[e.EventID]; !ok {
			fresh = append(fresh, e)
		}
	}
	if err := r.ledger.QueueUsage(r.ctx, r.q, r.merchant, queued); err != nil {
		return err
	}
	if err := store.InsertUsage(r.ctx, append(fresh, closed...)); err != nil {
		return err
	}
	// The store holds the events now, whatever becomes of the transaction.
	r.ledger.CountThrottles(r.ctx, r.q, r.settled)
	return failpoint.Hit(r.ctx, failpoint.Site{Point: failpoint.AfterStore, Kind: r.kind, Operation: r.streamID})
}

// checkEvent refuses an event no intake takes for how it names itself.
func (r *intake) checkEvent(u billing.UsageEvent) error {
	switch {
	case u.CustomerID.IsZero():
		return invalid("customer_id", "customer_id or customer_key is required")
	case r.Allows != nil && !r.Allows(u.CustomerID):
		return apperr.New(http.StatusForbidden, billing.CodeServiceCredentialCustomerScopeDenied, "the credential's customer scope does not include the customer").WithParam("customer_id")
	case len(u.ID) > 255:
		return invalid("id", "id must be at most 255 bytes")
	case len(u.Source) > 255:
		return invalid("source", "source must be at most 255 bytes")
	}
	return nil
}

// usageItem is an event as intake takes it, priced by the cards in force and
// counted by its meters.
func (r *intake) usageItem(u billing.UsageEvent) (ledger.UsageItem, error) {
	if err := r.checkEvent(u); err != nil {
		return ledger.UsageItem{}, err
	}
	var amount *int64
	if u.Amount != nil {
		code := ledger.NormalizeCurrency(string(u.Currency))
		var reg currency.Registry
		if r.b != nil {
			reg = r.b.reg
		}
		cur, ok := reg.Lookup(code)
		if !ok {
			return ledger.UsageItem{}, apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, fmt.Sprintf("unknown currency %q: an amount needs its scale", u.Currency)).WithParam("currency")
		}
		parsed, err := u.Amount.ParseInt64(cur.Decimals)
		if err != nil {
			return ledger.UsageItem{}, invalid("amount", "amount: %v", err)
		}
		amount = &parsed
	}
	return ledger.UsageItem{Customer: u.CustomerID, Invoker: u.Invoker,
		Currency: string(u.Currency), EventType: u.EventType, Properties: u.Properties, Amount: amount,
		OccurredAt: u.Timestamp, AdmittedAt: u.AdmittedAt, Source: u.Source, ID: u.ID}, nil
}
