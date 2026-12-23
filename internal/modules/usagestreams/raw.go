package usagestreams

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/customerkey"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	ratingChunkSize         = 500
	defaultRatingFailLimit  = 50
	maxRatingFailLimit      = 200
	maxRatingFailureReason  = 1024
	maxRatingFailureCodeLen = 128
)

// ErrUsageRatingContended signals that another UsageRatingWorker pass already
// holds the merchant's rating advisory lock; callers snooze or skip cleanly.
var ErrUsageRatingContended = errors.New("usage rating: merchant is already being rated")

// IngestRaw validates a batch of decoupled raw usage telemetry events purely
// in memory and writes accepted rows directly to ClickHouse raw_usage_events.
// It executes ZERO PostgreSQL transactions, queries, or locks at intake, never
// requires an active metered price or currency ("ingest before pricing"), and
// refuses invalid or PAN-bearing events individually by index.
func (s Syncer) IngestRaw(ctx context.Context, p billing.IngestRawUsageParams) (*billing.IngestRawUsageResult, error) {
	switch {
	case len(p.Events) == 0:
		return nil, invalid("events", "a batch carries at least one event")
	case len(p.Events) > billing.MaxUsageEvents:
		return nil, invalid("events", "a batch carries at most %d events", billing.MaxUsageEvents)
	}
	var store *eventstore.Store
	if s.DB != nil {
		store = s.DB.EventStore()
	}
	if store == nil {
		return nil, eventstore.Required("usage")
	}
	if err := store.Availability(); err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}

	now := s.Now().UTC()

	events := slices.Clone(p.Events)
	refusals := []billing.UsageEventRefusal{}
	firstIdx := map[uuid.UUID]int{}
	firstErr := map[int]error{}
	rows := make([]eventstore.RawUsageEvent, 0, len(events))
	accepted := 0

	refuse := func(i int, id string, err error) {
		prefixed := prefixParam(err, fmt.Sprintf("events[%d]", i))
		status, details := Details(prefixed)
		firstErr[i] = prefixed
		refusals = append(refusals, billing.UsageEventRefusal{
			Index:  i,
			ID:     id,
			Status: status,
			Error:  &details,
		})
	}

	for i := range events {
		ev := &events[i]
		if ev.ID == "" {
			ev.ID = uuid.Must(uuid.NewV7()).String()
		}
		eventID := eventstore.EventID(mid, ev.Source, ev.ID)
		if j, dup := firstIdx[eventID]; dup {
			if err, failed := firstErr[j]; failed {
				remapped := reparam(err, j, i)
				status, details := Details(remapped)
				refusals = append(refusals, billing.UsageEventRefusal{
					Index:  i,
					ID:     ev.ID,
					Status: status,
					Error:  &details,
				})
			} else {
				accepted++
			}
			continue
		}
		firstIdx[eventID] = i

		if err := ev.DecodeError(); err != nil {
			refuse(i, ev.ID, decodeRefusal(err))
			continue
		}

		row, err := validateRawUsageEvent(mid, eventID, *ev, now, s.Allows)
		if err != nil {
			refuse(i, ev.ID, err)
			continue
		}
		rows = append(rows, row)
		accepted++
	}

	if len(rows) > 0 {
		if err := store.InsertRawUsage(ctx, rows); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(refusals, func(a, b billing.UsageEventRefusal) int { return cmp.Compare(a.Index, b.Index) })
	return &billing.IngestRawUsageResult{
		Accepted: accepted,
		Refused:  len(refusals),
		Refusals: refusals,
	}, nil
}

func validateRawUsageEvent(
	_ billing.MerchantID,
	eventID uuid.UUID,
	ev billing.RawUsageEvent,
	now time.Time,
	allows func(billing.CustomerID) bool,
) (eventstore.RawUsageEvent, error) {
	if err := checkRawTextField("id", ev.ID, 255, true); err != nil {
		return eventstore.RawUsageEvent{}, err
	}
	if err := checkRawTextField("source", ev.Source, 255, false); err != nil {
		return eventstore.RawUsageEvent{}, err
	}
	if err := checkRawTextField("event_type", ev.EventType, 255, true); err != nil {
		return eventstore.RawUsageEvent{}, err
	}
	if strings.TrimSpace(ev.EventType) == "" {
		return eventstore.RawUsageEvent{}, invalid("event_type", "event_type is required")
	}
	if err := checkRawTextField("invoker", ev.Invoker, 255, false); err != nil {
		return eventstore.RawUsageEvent{}, err
	}

	hasID := !ev.CustomerID.IsZero()
	hasKey := ev.CustomerKey != ""
	switch {
	case !hasID && !hasKey:
		return eventstore.RawUsageEvent{}, invalid("customer_id", "customer_id or customer_key is required")
	case hasID && hasKey:
		return eventstore.RawUsageEvent{}, invalid("customer_key", "name the customer by customer_id or customer_key, not both")
	case hasKey:
		if err := customerkey.Check(ev.CustomerKey); err != nil {
			return eventstore.RawUsageEvent{}, invalid("customer_key", "%s", err)
		}
	case allows != nil && !allows(ev.CustomerID):
		return eventstore.RawUsageEvent{}, apperr.New(http.StatusForbidden, billing.CodeServiceCredentialCustomerScopeDenied,
			"the credential's customer scope does not include the customer").WithParam("customer_id")
	}

	rawCur := string(ev.Currency)
	if err := checkRawTextField("currency", rawCur, 32, false); err != nil {
		return eventstore.RawUsageEvent{}, err
	}
	normCur := ledger.NormalizeCurrency(rawCur)
	var stated *int64
	if ev.Amount != nil {
		if normCur == "" {
			return eventstore.RawUsageEvent{}, invalid("currency", "currency is required when amount is set")
		}
		decimals, ok := moneyutil.CurrencyScale(normCur)
		if !ok {
			return eventstore.RawUsageEvent{}, apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported,
				fmt.Sprintf("unknown currency %q: an amount needs its scale", ev.Currency)).WithParam("currency")
		}
		parsed, err := ev.Amount.ParseInt64(decimals)
		if err != nil {
			return eventstore.RawUsageEvent{}, invalid("amount", "amount: %v", err)
		}
		if parsed < 0 {
			return eventstore.RawUsageEvent{}, invalid("amount", "amount must be nonnegative")
		}
		stated = &parsed
	}

	propsJSON, err := validateRawProperties(ev.Properties)
	if err != nil {
		return eventstore.RawUsageEvent{}, err
	}

	if field := cardguard.PANField(ev); field != "" {
		return eventstore.RawUsageEvent{}, invalid(field, "a card number is accepted only in a card field")
	}
	if cardguard.ContainsPAN(propsJSON) {
		return eventstore.RawUsageEvent{}, invalid("properties", "a card number is accepted only in a card field")
	}

	occurred := now.UTC()
	if !ev.Timestamp.IsZero() {
		occurred = ev.Timestamp.UTC()
	}
	if occurred.Before(now.Add(-retention.UsageIngestWindow)) || occurred.After(now.Add(retention.UsageClockSkew)) {
		return eventstore.RawUsageEvent{}, ledger.ErrUsageOutsideIngestWindow
	}

	var cid *billing.CustomerID
	if hasID {
		c := ev.CustomerID
		cid = &c
	}

	return eventstore.RawUsageEvent{
		EventID:     eventID,
		CustomerID:  cid,
		CustomerKey: ev.CustomerKey,
		EventType:   ev.EventType,
		Invoker:     ev.Invoker,
		Source:      ev.Source,
		ID:          ev.ID,
		OccurredAt:  occurred,
		Properties:  propsJSON,
		Currency:    normCur,
		Stated:      stated,
	}, nil
}

func checkRawTextField(name, val string, maxBytes int, required bool) error {
	if val == "" {
		if required {
			return invalid(name, "%s is required", name)
		}
		return nil
	}
	if !utf8.ValidString(val) || strings.ContainsRune(val, 0) {
		return invalid(name, "%s must be valid UTF-8 without NUL bytes", name)
	}
	if len(val) > maxBytes {
		return invalid(name, "%s must be at most %d bytes", name, maxBytes)
	}
	return nil
}

func validateRawProperties(m map[string]any) (string, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return "", invalid("properties", "properties must be a JSON object")
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(raw) > billing.MaxUsagePropertiesBytes {
		return "", ledger.ErrUsagePropertiesTooLarge
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", invalid("properties", "properties must be valid UTF-8 without NUL bytes")
	}
	var decoded map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&decoded); err != nil {
		return "", invalid("properties", "properties must be a JSON object")
	}
	if path, ok := checkRawPropertyValues(decoded, "properties"); !ok {
		return "", invalid(path, "%s must be a string, number, boolean or object", path)
	}
	return string(raw), nil
}

func checkRawPropertyValues(object map[string]any, path string) (string, bool) {
	for _, k := range slices.Sorted(maps.Keys(object)) {
		if !utf8.ValidString(k) || strings.ContainsRune(k, 0) {
			return path + "." + k, false
		}
		switch v := object[k].(type) {
		case string:
			if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
				return path + "." + k, false
			}
		case json.Number, bool:
		case map[string]any:
			if at, ok := checkRawPropertyValues(v, path+"."+k); !ok {
				return at, false
			}
		default:
			return path + "." + k, false
		}
	}
	return "", true
}

// RateWindowResult summarizes one drained ClickHouse raw_usage_events window.
type RateWindowResult struct {
	Scanned int
	Rated   int
	Skipped int
	Failed  int
}

type ratingFailureRecord struct {
	raw        eventstore.RawUsageEvent
	customerID *uuid.UUID
	code       billing.ErrorCode
	reason     string
}

// RateRawUsageWindow drains all deduplicated non-erased raw_usage_events for
// merchantID in ClickHouse ingest window [from, to) matching eventTypes, skips
// any event_id already present in usage_events_by_id (re-queueing their
// postings if needed), stamps billable events into usage_events using
// PrepareUsageTx + QueueUsage (with closed-period enforcement), and records
// unresolvable events in billing.usage_rating_failures while raising
// usage.rating_failed incidents.
func (s Syncer) RateRawUsageWindow(
	ctx context.Context,
	merchantID uuid.UUID,
	from, to time.Time,
	eventTypes []string,
) (RateWindowResult, error) {
	var total RateWindowResult
	if len(eventTypes) == 0 || !from.Before(to) {
		return total, nil
	}
	store := s.DB.EventStore()
	if store == nil {
		return total, eventstore.Required("usage")
	}
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))

	var afterIngestedAt *time.Time
	var afterEventID *uuid.UUID
	for {
		chunk, err := store.ReadRawUsageWindow(ctx, from, to, eventTypes, afterIngestedAt, afterEventID, ratingChunkSize)
		if err != nil {
			return total, err
		}
		if len(chunk) == 0 {
			return total, nil
		}
		res, err := s.rateRawChunk(ctx, merchantID, chunk)
		if err != nil {
			return total, err
		}
		total.Scanned += res.Scanned
		total.Rated += res.Rated
		total.Skipped += res.Skipped
		total.Failed += res.Failed

		if len(chunk) < ratingChunkSize {
			return total, nil
		}
		last := chunk[len(chunk)-1]
		t := last.IngestedAt
		id := last.EventID
		afterIngestedAt, afterEventID = &t, &id
	}
}

// RateRawUsageBatch rates an explicit batch of raw usage events (used for
// automatic retry of previously dead-lettered usage_rating_failures).
func (s Syncer) RateRawUsageBatch(ctx context.Context, merchantID uuid.UUID, batch []eventstore.RawUsageEvent) (RateWindowResult, error) {
	var total RateWindowResult
	if len(batch) == 0 {
		return total, nil
	}
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	for chunk := range slices.Chunk(batch, ratingChunkSize) {
		res, err := s.rateRawChunk(ctx, merchantID, chunk)
		if err != nil {
			return total, err
		}
		total.Scanned += res.Scanned
		total.Rated += res.Rated
		total.Skipped += res.Skipped
		total.Failed += res.Failed
	}
	return total, nil
}

// ResolveAlreadyRatedFailures marks dead-lettered failure rows whose event_ids
// are already present in usage_events_by_id as resolved (for example after the
// raw_usage_events row aged out) and clears their incident items in batches.
func (s Syncer) ResolveAlreadyRatedFailures(ctx context.Context, merchantID uuid.UUID, eventIDs []uuid.UUID) error {
	if len(eventIDs) == 0 {
		return nil
	}
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	now := s.Now().UTC()
	var resolved []gen.ResolveUsageRatingFailuresRow
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := gen.New(tx).ResolveUsageRatingFailures(ctx, gen.ResolveUsageRatingFailuresParams{
			MerchantID: merchantID,
			EventIds:   eventIDs,
			Now:        now,
		})
		if err != nil {
			return err
		}
		resolved = rows
		return nil
	}); err != nil {
		return err
	}
	return s.clearResolvedIncidents(ctx, resolved)
}

// ExpireUnrateableFailures marks dead-lettered failure rows whose raw usage
// event is no longer available within the dedup horizon (aged out or erased)
// and was never rated as expired, clearing their incident items in batches.
func (s Syncer) ExpireUnrateableFailures(ctx context.Context, merchantID uuid.UUID, eventIDs []uuid.UUID) error {
	if len(eventIDs) == 0 {
		return nil
	}
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	now := s.Now().UTC()
	var expired []gen.ExpireUsageRatingFailuresRow
	if err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := gen.New(tx).ExpireUsageRatingFailures(ctx, gen.ExpireUsageRatingFailuresParams{
			MerchantID: merchantID,
			EventIds:   eventIDs,
			Now:        now,
		})
		if err != nil {
			return err
		}
		expired = rows
		return nil
	}); err != nil {
		return err
	}
	resolved := make([]gen.ResolveUsageRatingFailuresRow, len(expired))
	for i, r := range expired {
		resolved[i] = gen.ResolveUsageRatingFailuresRow{EventID: r.EventID, EventType: r.EventType}
	}
	return s.clearResolvedIncidents(ctx, resolved)
}

func (s Syncer) rateRawChunk(ctx context.Context, merchantID uuid.UUID, chunk []eventstore.RawUsageEvent) (RateWindowResult, error) {
	res := RateWindowResult{Scanned: len(chunk)}
	store := s.DB.EventStore()

	ids := make([]uuid.UUID, len(chunk))
	for i, raw := range chunk {
		ids[i] = raw.EventID
	}
	already, err := store.StoredUsageEventIDs(ctx, ids)
	if err != nil {
		return res, err
	}

	var (
		unrated         []eventstore.RawUsageEvent
		alreadyRatedIDs []uuid.UUID
	)
	for _, raw := range chunk {
		if already[raw.EventID] {
			alreadyRatedIDs = append(alreadyRatedIDs, raw.EventID)
			continue
		}
		unrated = append(unrated, raw)
	}

	now := s.Now().UTC()

	// Phase 1: batch-resolve customer keys before taking the rating locks.
	var keys []string
	var missingCurTypes []string
	for _, raw := range unrated {
		if raw.CustomerID == nil && raw.CustomerKey != "" {
			keys = append(keys, raw.CustomerKey)
		}
		if raw.Currency == "" && raw.EventType != "" && !slices.Contains(missingCurTypes, raw.EventType) {
			missingCurTypes = append(missingCurTypes, raw.EventType)
		}
	}

	resolvedKeys := map[string]billing.CustomerID{}
	if len(keys) > 0 {
		found, err := customerkey.Resolve(ctx, s.DB.Gen(ctx), merchantID, keys)
		if err != nil {
			return res, err
		}
		resolvedKeys = found
	}

	// Phase 2: serialize per merchant with a PgBouncer-safe advisory xact lock,
	// lock customers, re-check usage_events_by_id inside the lock (eliminating
	// concurrent double-insert races and recovering any prior post-CH crash via
	// StoredUsage + QueueUsage), persist all PostgreSQL writes and check
	// SyncElapsed BEFORE calling store.InsertUsage as the final step before commit.
	var (
		committedFailures []ratingFailureRecord
		resolvedRows      []gen.ResolveUsageRatingFailuresRow
	)
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{
			Setting: "transaction_timeout",
			Value:   strconv.Itoa(int(allowances.SyncTimeout / time.Millisecond)),
			IsLocal: true,
		}); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, q, lockBudget); err != nil {
			return err
		}
		locked, err := q.TryLockUsageRating(ctx, merchantID.String())
		if err != nil {
			return err
		}
		if !locked {
			return ErrUsageRatingContended
		}
		if _, err := q.ReadMerchantSettingsLock(ctx, merchantID); err != nil {
			return err
		}

		if len(missingCurTypes) > 0 {
			var eventTypes []string
			for _, raw := range unrated {
				eventType := strings.TrimSpace(raw.EventType)
				if eventType != "" && !slices.Contains(eventTypes, eventType) {
					eventTypes = append(eventTypes, eventType)
				}
			}
			if err := q.ShareUsageEventTypes(ctx, gen.ShareUsageEventTypesParams{MerchantID: merchantID, EventTypes: eventTypes}); err != nil {
				return err
			}
		}
		pricedCurrencies := map[string][]gen.ListEventTypeCurrenciesRow{}
		allowanceCurrencies := map[string][]*string{}
		hasAllowance := map[string]bool{}
		allowanceFallbackCurrency := ""
		if len(missingCurTypes) > 0 {
			rows, err := q.ListEventTypeCurrencies(ctx, gen.ListEventTypeCurrenciesParams{
				MerchantID: merchantID,
				EventTypes: missingCurTypes,
			})
			if err != nil {
				return err
			}
			for _, r := range rows {
				pricedCurrencies[r.EventType] = append(pricedCurrencies[r.EventType], r)
			}
			// Check meter-bound catalog allowances for any event_type without a
			// metered price so pure allowance-only meters infer currency cleanly.

			if len(missingCurTypes) > 0 {
				aRows, err := q.ListAllowanceEventTypeCurrencies(ctx, gen.ListAllowanceEventTypeCurrenciesParams{
					MerchantID: merchantID,
					EventTypes: missingCurTypes,
				})
				if err != nil {
					return err
				}
				for _, r := range aRows {
					hasAllowance[r.EventType] = true
					allowanceCurrencies[r.EventType] = append(allowanceCurrencies[r.EventType], r.Currency)
				}
				if len(hasAllowance) > 0 {
					allowanceFallbackCurrency = s.inferAllowanceFallbackCurrency(ctx)
				}
			}
		}

		var (
			items    []ledger.UsageItem
			itemRaws []eventstore.RawUsageEvent
			failures []ratingFailureRecord
		)

		for _, raw := range unrated {
			var cid billing.CustomerID
			switch {
			case raw.CustomerID != nil && !raw.CustomerID.IsZero():
				cid = *raw.CustomerID
			case raw.CustomerKey != "":
				found, ok := resolvedKeys[raw.CustomerKey]
				if !ok {
					failures = append(failures, ratingFailureRecord{
						raw:    raw,
						code:   billing.CodeResourceNotFound,
						reason: "no customer of the merchant holds the key",
					})
					continue
				}
				cid = found
			default:
				failures = append(failures, ratingFailureRecord{
					raw:    raw,
					code:   billing.CodeInvalidParam,
					reason: "customer_id or customer_key is required",
				})
				continue
			}
			cidUUID := cid.UUID()

			cur := raw.Currency
			if cur == "" {
				var curErr error
				cur, curErr = resolveRawEventCurrency(raw.EventType, eventCurrencies(pricedCurrencies[raw.EventType], cidUUID, raw.OccurredAt, now), hasAllowance[raw.EventType], allowanceCurrencies[raw.EventType], allowanceFallbackCurrency)
				if curErr != nil {
					failures = append(failures, ratingFailureRecord{
						raw:        raw,
						customerID: &cidUUID,
						code:       billing.CodeInvalidParam,
						reason:     curErr.Error(),
					})
					continue
				}
			}

			var props billing.UsageProperties
			if raw.Properties != "" && raw.Properties != "{}" {
				if err := json.Unmarshal([]byte(raw.Properties), &props); err != nil {
					failures = append(failures, ratingFailureRecord{
						raw:        raw,
						customerID: &cidUUID,
						code:       billing.CodeInvalidParam,
						reason:     "properties is not a valid JSON object",
					})
					continue
				}
			}

			items = append(items, ledger.UsageItem{
				EventID:    raw.EventID,
				StreamID:   uuid.Nil,
				Source:     raw.Source,
				ID:         raw.ID,
				Customer:   cid,
				Invoker:    raw.Invoker,
				Currency:   cur,
				EventType:  raw.EventType,
				Properties: props,
				Amount:     raw.Stated,
				OccurredAt: raw.OccurredAt,
			})
			itemRaws = append(itemRaws, raw)
		}

		// Lock target customers in sorted UUID order so concurrent usage invoice
		// issuance cannot race with the closed-period guard.
		if len(items) > 0 {
			seenCust := map[uuid.UUID]bool{}
			custIDs := make([]uuid.UUID, 0, len(items))
			for _, it := range items {
				u := it.Customer.UUID()
				if !seenCust[u] {
					seenCust[u] = true
					custIDs = append(custIDs, u)
				}
			}
			slices.SortFunc(custIDs, compareUUID)
			for _, cid := range custIDs {
				if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
					MerchantID: merchantID,
					ID:         cid,
				}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
		}

		// Re-check usage_events_by_id inside the advisory+customer locks so
		// concurrent workers can never double-insert into usage_events.
		inLockAlreadyIDs := slices.Clone(alreadyRatedIDs)
		var lockedItems []ledger.UsageItem
		var lockedRaws []eventstore.RawUsageEvent
		if len(items) > 0 {
			probeIDs := make([]uuid.UUID, len(items))
			for i, it := range items {
				probeIDs[i] = it.EventID
			}
			inLockStored, err := store.StoredUsageEventIDs(ctx, probeIDs)
			if err != nil {
				return err
			}
			for i, it := range items {
				if inLockStored[it.EventID] {
					inLockAlreadyIDs = append(inLockAlreadyIDs, it.EventID)
					continue
				}
				lockedItems = append(lockedItems, it)
				lockedRaws = append(lockedRaws, itemRaws[i])
			}
		}

		txLedger := s.Ledger.WithDatabase(s.DB.NewWithPgxTx(tx))
		settled := ledger.NewUsageSettlement(store)
		var (
			requeuedEvents []eventstore.UsageEvent
			stampedEvents  []eventstore.UsageEvent
			chunkFailures  = slices.Clone(failures)
			resolveIDs     = slices.Clone(inLockAlreadyIDs)
		)

		// Recover any prior crash where ClickHouse accepted usage_events before
		// PostgreSQL committed QueueUsage (matching intake.go:320-326).
		if len(inLockAlreadyIDs) > 0 {
			storedMap, err := store.LookupUsageEvents(ctx, inLockAlreadyIDs)
			if err != nil {
				return err
			}
			var copies []eventstore.UsageEvent
			for _, ev := range storedMap {
				if ev.Outcome != eventstore.UsageRefused {
					copies = append(copies, ev)
				}
			}
			if len(copies) > 0 {
				requeued, err := txLedger.StoredUsage(ctx, q, merchantID, copies)
				if err != nil {
					return err
				}
				requeuedEvents = requeued
			}
		}

		if len(lockedItems) > 0 {
			type acctKey struct {
				customer uuid.UUID
				currency string
			}
			closedEnds := map[acctKey]time.Time{}
			hasClosed := map[acctKey]bool{}
			getClosedEnd := func(cid uuid.UUID, cur string) (time.Time, bool, error) {
				k := acctKey{cid, cur}
				if end, ok := closedEnds[k]; ok {
					return end, hasClosed[k], nil
				}
				end, ok, err := latestIssuedUsageEnd(ctx, q, merchantID, cid, cur)
				if err != nil {
					return time.Time{}, false, err
				}
				closedEnds[k] = end
				hasClosed[k] = ok
				return end, ok, nil
			}

			in, err := txLedger.PrepareUsageTx(ctx, q, settled, lockedItems)
			if err != nil {
				return err
			}
			var closedCheckErr error
			in.FilterEvents(func(_ int, ev *eventstore.UsageEvent) error {
				if closedCheckErr != nil {
					return nil
				}
				end, ok, err := getClosedEnd(ev.CustomerID.UUID(), ev.Currency)
				if err != nil {
					closedCheckErr = err
					return nil
				}
				// A statement cut can fall inside the pricing period. New usage
				// after the cut still accrues in that period, on the next invoice.
				if ok && ev.OccurredAt.Before(end) {
					return errUsagePeriodClosed("the event occurred before the last issued usage invoice ended")
				}
				return nil
			})
			if closedCheckErr != nil {
				return closedCheckErr
			}
			txLedger.CommitUsageTx(q, in)

			for j, r := range in.Results {
				if r.Err == nil {
					resolveIDs = append(resolveIDs, lockedRaws[j].EventID)
					continue
				}
				if _, coded := asCoded(r.Err); !coded {
					return r.Err
				}
				_, details := Details(r.Err)
				cidUUID := lockedItems[j].Customer.UUID()
				chunkFailures = append(chunkFailures, ratingFailureRecord{
					raw:        lockedRaws[j],
					customerID: &cidUUID,
					code:       details.Code,
					reason:     details.Message,
				})
			}

			for _, ev := range settled.Events() {
				if ev.Outcome != eventstore.UsageRefused {
					stampedEvents = append(stampedEvents, ev)
				}
			}
		}

		// Perform ALL PostgreSQL writes and the SyncElapsed timeout check BEFORE
		// writing to ClickHouse so store.InsertUsage is strictly the final step
		// before tx.Commit().
		toQueue := make([]eventstore.UsageEvent, 0, len(requeuedEvents)+len(stampedEvents))
		toQueue = append(toQueue, requeuedEvents...)
		toQueue = append(toQueue, stampedEvents...)
		if len(toQueue) > 0 {
			if err := txLedger.QueueUsage(ctx, q, merchantID, toQueue); err != nil {
				return err
			}
		}

		var txResolved []gen.ResolveUsageRatingFailuresRow
		if len(resolveIDs) > 0 {
			txResolved, err = q.ResolveUsageRatingFailures(ctx, gen.ResolveUsageRatingFailuresParams{
				MerchantID: merchantID,
				EventIds:   resolveIDs,
				Now:        now,
			})
			if err != nil {
				return err
			}
		}

		for _, f := range chunkFailures {
			code := truncateUTF8(string(f.code), maxRatingFailureCodeLen)
			if code == "" {
				code = string(billing.CodeInvalidParam)
			}
			reason := truncateUTF8(strings.TrimSpace(f.reason), maxRatingFailureReason)
			if reason == "" {
				reason = "usage event could not be rated"
			}
			if _, err := q.UpsertUsageRatingFailure(ctx, gen.UpsertUsageRatingFailureParams{
				MerchantID:  merchantID,
				EventID:     f.raw.EventID,
				EventType:   f.raw.EventType,
				CustomerKey: f.raw.CustomerKey,
				CustomerID:  f.customerID,
				OccurredAt:  f.raw.OccurredAt.UTC(),
				Code:        code,
				Reason:      reason,
				Now:         now,
			}); err != nil {
				return err
			}
		}

		elapsed, err := q.SyncElapsed(ctx)
		if err != nil {
			return err
		}
		if time.Duration(elapsed)*time.Microsecond > allowances.SyncTimeout-commitMargin {
			return apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the rating pass ran too long to commit; retry it")
		}

		if len(stampedEvents) > 0 {
			if err := store.InsertUsage(ctx, stampedEvents); err != nil {
				return err
			}
			txLedger.CountThrottles(ctx, q, settled)
		}

		committedFailures = chunkFailures
		resolvedRows = txResolved
		res.Skipped = len(inLockAlreadyIDs)
		res.Rated = len(stampedEvents)
		res.Failed = len(chunkFailures)
		return nil
	})
	if lockTimedOut(err) {
		return res, errLockBudget
	}
	if err != nil {
		return res, err
	}

	// Phase 3: raise operator incidents for dead-letter failures and clear ONLY
	// incident items for rows actually updated from resolved_at IS NULL.
	// Never store customer_key in incident bodies so GDPR erasure leaves zero
	// personal data in incidents.
	byType := map[string][]incidents.Item{}
	for _, f := range committedFailures {
		body, _ := json.Marshal(map[string]any{
			"event_id":    f.raw.EventID.String(),
			"event_type":  f.raw.EventType,
			"code":        string(f.code),
			"reason":      truncateUTF8(f.reason, maxRatingFailureReason),
			"occurred_at": f.raw.OccurredAt.UTC().Format(time.RFC3339),
		})
		byType[f.raw.EventType] = append(byType[f.raw.EventType], incidents.Item{
			Key:  f.raw.EventID.String(),
			Body: body,
		})
	}
	var incidentErr error
	for eventType, incItems := range byType {
		evidence, _ := json.Marshal(map[string]any{
			"event_type":    eventType,
			"failed_events": len(incItems),
		})
		if err := incidents.RaiseOn(ctx, s.DB, incidents.Incident{
			Type:     incidents.UsageRatingFailed,
			Subject:  eventType,
			Action:   fmt.Sprintf("Inspect GET /v1/usage/rating-failures for %d unrated %q raw usage event(s) and resolve the underlying customer, catalog, or period issue.", len(incItems), eventType),
			Evidence: evidence,
		}, incItems...); err != nil {
			if s.DB != nil && s.DB.Log != nil {
				s.DB.Log.WarnContext(ctx, "usage rating: failed to raise usage.rating_failed incident", "event_type", eventType, "failed_events", len(incItems), logx.Err(err))
			}
			incidentErr = errors.Join(incidentErr, fmt.Errorf("raise usage.rating_failed incident for %q: %w", eventType, err))
		}
	}
	if err := s.clearResolvedIncidents(ctx, resolvedRows); err != nil {
		incidentErr = errors.Join(incidentErr, err)
	}

	return res, incidentErr
}

func (s Syncer) clearResolvedIncidents(ctx context.Context, resolved []gen.ResolveUsageRatingFailuresRow) error {
	if len(resolved) == 0 {
		return nil
	}
	byType := map[string][]string{}
	for _, r := range resolved {
		byType[r.EventType] = append(byType[r.EventType], r.EventID.String())
	}
	var clearErr error
	for eventType, keys := range byType {
		if err := incidents.ClearOn(ctx, s.DB, incidents.UsageRatingFailed, eventType, keys...); err != nil {
			if s.DB != nil && s.DB.Log != nil {
				s.DB.Log.WarnContext(ctx, "usage rating: failed to clear usage.rating_failed incident", "event_type", eventType, "resolved_events", len(keys), logx.Err(err))
			}
			clearErr = errors.Join(clearErr, fmt.Errorf("clear usage.rating_failed incident for %q: %w", eventType, err))
		}
	}
	return clearErr
}

func (s Syncer) inferAllowanceFallbackCurrency(ctx context.Context) string {
	st, err := merchantconfig.NewStore(s.DB).Settings(ctx)
	if err == nil && st.Config.UsageBilling != nil && len(st.Config.UsageBilling.Currencies) == 1 {
		if code := ledger.NormalizeCurrency(string(st.Config.UsageBilling.Currencies[0].Currency)); code != "" {
			return code
		}
	}
	return "USD"
}

func resolveRawEventCurrency(
	eventType string,
	priced []*string,
	allowanceBound bool,
	allowanceCurs []*string,
	allowanceFallback string,
) (string, error) {
	switch {
	case len(priced) == 1 && priced[0] != nil:
		return *priced[0], nil
	case len(priced) == 0:
		if allowanceBound {
			var nonNull []string
			for _, c := range allowanceCurs {
				if c != nil && *c != "" && !slices.Contains(nonNull, *c) {
					nonNull = append(nonNull, *c)
				}
			}
			switch len(nonNull) {
			case 1:
				return nonNull[0], nil
			case 0:
				if allowanceFallback != "" {
					return allowanceFallback, nil
				}
				return "USD", nil
			default:
				return "", fmt.Errorf("currency is required: allowance event type %q spans more than one currency", eventType)
			}
		}
		return "", fmt.Errorf("currency is required: no metered price prices event type %q", eventType)
	case slices.Contains(priced, nil):
		return "", fmt.Errorf("currency is required: a metered price prices event type %q in any currency", eventType)
	default:
		return "", fmt.Errorf("currency is required: event type %q is priced in more than one currency", eventType)
	}
}

type ratingFailureCursor struct {
	LastFailedAt int64  `json:"t"`
	EventID      string `json:"id"`
}

// ListRatingFailures reads one page of dead-letter raw usage rating failures
// ordered newest-failed first.
func (s Syncer) ListRatingFailures(ctx context.Context, p billing.UsageRatingFailureListParams) (billing.ListPage[billing.UsageRatingFailure], error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.UsageRatingFailure]{}, err
	}
	limit := p.Limit
	if limit == 0 {
		limit = defaultRatingFailLimit
	} else if limit < 1 || limit > maxRatingFailLimit {
		return billing.ListPage[billing.UsageRatingFailure]{}, invalid("limit", "limit must be between 1 and %d", maxRatingFailLimit)
	}
	var eventType *string
	if et := strings.TrimSpace(p.EventType); et != "" {
		if len(et) > 255 || !utf8.ValidString(et) || strings.ContainsRune(et, 0) {
			return billing.ListPage[billing.UsageRatingFailure]{}, invalid("event_type", "event_type must be valid UTF-8 up to 255 bytes")
		}
		eventType = &et
	}
	var afterTime *time.Time
	var afterID *uuid.UUID
	if p.Cursor != "" {
		var cur ratingFailureCursor
		present, err := pagination.Decode(p.Cursor, &cur)
		if err != nil || !present || pagination.Encode(cur) != p.Cursor {
			return billing.ListPage[billing.UsageRatingFailure]{}, pagination.ErrInvalidCursor
		}
		id, err := uuid.Parse(cur.EventID)
		if err != nil || id == uuid.Nil {
			return billing.ListPage[billing.UsageRatingFailure]{}, pagination.ErrInvalidCursor
		}
		t := time.UnixMicro(cur.LastFailedAt).UTC()
		afterTime, afterID = &t, &id
	}

	rows, err := s.DB.Gen(ctx).ListUsageRatingFailures(ctx, gen.ListUsageRatingFailuresParams{
		MerchantID:        mid.UUID(),
		IncludeResolved:   p.IncludeResolved,
		EventType:         eventType,
		AfterLastFailedAt: afterTime,
		AfterEventID:      afterID,
		PageLimit:         int32(limit + 1), // #nosec G115 -- bounded by maxRatingFailLimit
	})
	if err != nil {
		return billing.ListPage[billing.UsageRatingFailure]{}, err
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	data := make([]billing.UsageRatingFailure, 0, len(rows))
	for _, r := range rows {
		var cid *billing.CustomerID
		if r.CustomerID != nil {
			c := billing.CustomerID(*r.CustomerID)
			cid = &c
		}
		var resolvedAt *time.Time
		if r.ResolvedAt != nil {
			u := r.ResolvedAt.UTC()
			resolvedAt = &u
		}
		data = append(data, billing.UsageRatingFailure{
			EventID:       r.EventID.String(),
			EventType:     r.EventType,
			CustomerKey:   r.CustomerKey,
			CustomerID:    cid,
			OccurredAt:    r.OccurredAt.UTC(),
			Code:          billing.ErrorCode(r.Code),
			Reason:        r.Reason,
			Attempts:      int(r.Attempts),
			FirstFailedAt: r.FirstFailedAt.UTC(),
			LastFailedAt:  r.LastFailedAt.UTC(),
			ResolvedAt:    resolvedAt,
		})
	}
	var nextCursor string
	if hasMore {
		last := rows[len(rows)-1]
		nextCursor = pagination.Encode(ratingFailureCursor{
			LastFailedAt: last.LastFailedAt.UTC().UnixMicro(),
			EventID:      last.EventID.String(),
		})
	}
	return billing.ListPage[billing.UsageRatingFailure]{
		Items:   data,
		HasMore: hasMore,
		Next:    nextCursor,
	}, nil
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	out := s[:maxBytes]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out
}
