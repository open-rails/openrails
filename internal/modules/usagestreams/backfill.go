package usagestreams

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

func backfillToPublic(row gen.BillingUsageBackfillJob) (*billing.UsageBackfill, error) {
	refused := []billing.UsageEventRefusal{}
	if len(row.RefusedDetails) > 0 {
		if err := json.Unmarshal(row.RefusedDetails, &refused); err != nil {
			return nil, fmt.Errorf("decode refused_details for backfill %s: %w", row.ID, err)
		}
	}
	if refused == nil {
		refused = []billing.UsageEventRefusal{}
	}
	var diffDigest *string
	if len(row.DiffDigest) > 0 {
		h := hex.EncodeToString(row.DiffDigest)
		diffDigest = &h
	}
	return &billing.UsageBackfill{
		ID:               billing.UsageBackfillID(row.ID),
		Reason:           row.Reason,
		Status:           billing.UsageBackfillStatus(row.Status),
		ClosedPeriodMode: billing.UsageBackfillClosedPeriodMode(row.ClosedPeriodMode),
		TotalEvents:      int(row.TotalEvents),
		OpenEventCount:   int(row.OpenEventCount),
		AcceptedCount:    int(row.AcceptedCount),
		RefusedCount:     int(row.RefusedCount),
		Refused:          refused,
		DiffDigest:       diffDigest,
		CreatedAt:        row.CreatedAt.UTC(),
		StartedAt:        row.StartedAt,
		CompletedAt:      row.CompletedAt,
		ConfirmedAt:      row.ConfirmedAt,
		DiscardedAt:      row.DiscardedAt,
		LastError:        row.LastError,
	}, nil
}

func backfillRequestDigest(p billing.CreateUsageBackfillParams) ([]byte, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

func optionalIdempotencyKey(key string) (*string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	if !utf8.ValidString(key) || strings.ContainsRune(key, 0) {
		return nil, invalid("Idempotency-Key", "Idempotency-Key must be valid UTF-8 without NUL bytes")
	}
	if len(key) > 255 {
		return nil, invalid("Idempotency-Key", "Idempotency-Key is 1 to 255 bytes")
	}
	if cardguard.ContainsPAN(key) {
		return nil, invalid("Idempotency-Key", "Idempotency-Key must not contain card data")
	}
	return &key, nil
}

// prepareBackfill resolves customer keys, enforces credential
// customer scope BEFORE opening any customer/wallet accounts, and then opens
// accounts for the remaining valid events.
func (s Syncer) prepareBackfill(ctx context.Context, merchantID uuid.UUID, events []billing.UsageEvent, preview bool) (*batch, error) {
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
	if err := s.customers(ctx, merchantID, b); err != nil {
		return nil, err
	}
	// Check credential customer scope BEFORE openAccounts so an out-of-scope
	// customer never gets created or opened in PostgreSQL.
	if s.Allows != nil {
		for i, u := range b.events {
			if b.early[i] == nil && !u.CustomerID.IsZero() && !s.Allows(u.CustomerID) {
				b.early[i] = apperr.New(http.StatusForbidden, billing.CodeServiceCredentialCustomerScopeDenied,
					"the credential's customer scope does not include the customer").WithParam("customer_id")
			}
		}
	}
	if !preview {
		if err := s.openAccounts(ctx, merchantID, b); lockTimedOut(err) {
			return nil, errLockBudget
		} else if err != nil {
			return nil, err
		}
	}
	return b, nil
}

// CreateBackfill ingests historical usage events dated within the 35-day
// ingest window (bypassing the 6-day POST /v1/usage/events cutoff) while
// strictly refusing events that fall in closed (invoiced) billing periods with
// 409 usage_period_closed. Batches of <= billing.UsageBackfillSyncLimit run
// synchronously; larger batches enqueue an asynchronous openrails.usage_backfill
// River job.
func (s Syncer) CreateBackfill(ctx context.Context, idempotencyKey string, p billing.CreateUsageBackfillParams) (*billing.UsageBackfill, bool, error) {
	if err := validateReason(p.Reason); err != nil {
		return nil, false, err
	}
	mode, err := validateClosedPeriodMode(p.ClosedPeriodMode)
	if err != nil {
		return nil, false, err
	}
	hasWindow := p.WindowFrom != nil || p.WindowTo != nil
	if mode == billing.UsageBackfillClosedPeriodRefuse {
		if hasWindow {
			return nil, false, invalid("window_from", "window_from and window_to require closed_period_mode=preview")
		}
		if len(p.CustomerIDs) > 0 {
			return nil, false, invalid("customer_ids", "customer_ids requires closed_period_mode=preview")
		}
		switch {
		case len(p.Events) == 0:
			return nil, false, invalid("events", "a backfill carries at least one event")
		case len(p.Events) > billing.MaxUsageEvents:
			return nil, false, invalid("events", "a backfill carries at most %d events", billing.MaxUsageEvents)
		}
	} else {
		if hasWindow {
			if p.WindowFrom == nil || p.WindowTo == nil || !p.WindowTo.After(*p.WindowFrom) {
				return nil, false, invalid("window_to", "window_from and window_to must define a non-empty window with window_to > window_from")
			}
		}
		if len(p.Events) == 0 && !hasWindow {
			return nil, false, invalid("events", "a preview backfill requires at least one event or a re-rating window (window_from and window_to)")
		}
		if len(p.Events) > billing.UsageBackfillSyncLimit {
			return nil, false, invalid("events", "closed_period_mode=preview supports at most %d events per request", billing.UsageBackfillSyncLimit)
		}
		for i, cid := range p.CustomerIDs {
			if cid.IsZero() {
				return nil, false, invalid(fmt.Sprintf("customer_ids[%d]", i), "customer_id is required")
			}
			if s.Allows != nil && !s.Allows(cid) {
				return nil, false, apperr.New(http.StatusForbidden, billing.CodeServiceCredentialCustomerScopeDenied,
					"the credential's customer scope does not include the customer").WithParam(fmt.Sprintf("customer_ids[%d]", i))
			}
		}
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, false, invalid(field, "a card number is accepted only in a card field")
	}
	keyPtr, err := optionalIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	var digest []byte
	if keyPtr != nil {
		digest, err = backfillRequestDigest(p)
		if err != nil {
			return nil, false, err
		}
	}
	store := s.DB.EventStore()
	if store == nil {
		return nil, false, eventstore.Required("usage")
	}
	if err := store.Availability(); err != nil {
		return nil, false, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	reg, err := merchantconfig.NewStore(s.DB).Registry(ctx)
	if err != nil {
		return nil, false, err
	}

	// Fast-path idempotency check before preparing accounts or locking.
	if keyPtr != nil {
		if existing, found, err := backfillByIdempotencyKey(ctx, s.DB.Gen(ctx), reg, mid.UUID(), *keyPtr, digest); err != nil {
			return nil, false, err
		} else if found {
			return existing, true, nil
		}
	}

	reason := strings.TrimSpace(p.Reason)
	now := s.Now().UTC()

	if mode == billing.UsageBackfillClosedPeriodPreview {
		var b *batch
		if len(p.Events) > 0 {
			b, err = s.prepareBackfill(ctx, mid.UUID(), p.Events, true)
			if err != nil {
				return nil, false, err
			}
		} else {
			b = &batch{early: map[int]error{}, reg: reg}
		}
		return s.createBackfillPreviewSync(ctx, mid.UUID(), reg, reason, keyPtr, digest, b, p.WindowFrom, p.WindowTo, p.CustomerIDs, now)
	}

	b, err := s.prepareBackfill(ctx, mid.UUID(), p.Events, false)
	if err != nil {
		return nil, false, err
	}

	// Synchronous path for batches <= UsageBackfillSyncLimit.
	if len(p.Events) <= billing.UsageBackfillSyncLimit {
		return s.createBackfillSync(ctx, mid.UUID(), reg, reason, keyPtr, digest, b, now)
	}

	// Async path: preserve early decode/resolution/scope refusals verbatim and
	// clear CustomerKey on resolved events so the worker never sees both
	// customer_id and customer_key set on the same item.
	items := make([]jobargs.UsageBackfillItem, 0, len(b.events))
	var earlyRefusals []billing.UsageEventRefusal
	for i, ev := range b.events {
		if err := b.early[i]; err != nil {
			status, details := Details(prefixParam(err, fmt.Sprintf("events[%d]", i)))
			earlyRefusals = append(earlyRefusals, billing.UsageEventRefusal{
				Index:  i,
				ID:     ev.ID,
				Status: status,
				Error:  &details,
			})
			continue
		}
		ev.CustomerKey = ""
		items = append(items, jobargs.UsageBackfillItem{Index: i, Event: ev})
	}

	var (
		out      *billing.UsageBackfill
		replayed bool
		noRiver  bool
	)
	jobID := uuidutil.NewV7()
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if keyPtr != nil {
			if existing, found, err := backfillByIdempotencyKey(ctx, q, reg, mid.UUID(), *keyPtr, digest); err != nil {
				return err
			} else if found {
				out, replayed = existing, true
				return nil
			}
		}
		row, err := q.InsertUsageBackfillJob(ctx, gen.InsertUsageBackfillJobParams{
			MerchantID:       mid.UUID(),
			ID:               jobID,
			Reason:           reason,
			Status:           string(billing.UsageBackfillQueued),
			ClosedPeriodMode: string(billing.UsageBackfillClosedPeriodRefuse),
			TotalEvents:      int32(len(b.events)), // #nosec G115 -- bounded by MaxUsageEvents
			AcceptedCount:    0,
			RefusedCount:     0,
			RefusedDetails:   []byte("[]"),
			IdempotencyKey:   keyPtr,
			RequestDigest:    digest,
			CreatedAt:        now,
		})
		if err != nil {
			return err
		}
		if err := jobargs.QueueUsageBackfill(ctx, q, jobargs.UsageBackfillArgs{
			MerchantID:    mid.UUID(),
			BackfillID:    jobID,
			Items:         items,
			EarlyRefusals: earlyRefusals,
		}); errors.Is(err, db.ErrNoRiverProducer) {
			noRiver = true
			return err
		} else if err != nil {
			return err
		}
		out, err = backfillToPublic(row)
		return err
	})
	if noRiver {
		// Graceful fallback when no River producer is attached.
		return s.createBackfillSync(ctx, mid.UUID(), reg, reason, keyPtr, digest, b, now)
	}
	if err != nil {
		if keyPtr != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "usage_backfill_jobs_idempotency_key" {
				if existing, found, lookupErr := backfillByIdempotencyKey(ctx, s.DB.Gen(ctx), reg, mid.UUID(), *keyPtr, digest); lookupErr == nil && found {
					return existing, true, nil
				} else if lookupErr != nil {
					return nil, false, lookupErr
				}
			}
		}
		return nil, false, err
	}
	return out, replayed, nil
}

// GetBackfill reads one usage backfill job by id.
func (s Syncer) GetBackfill(ctx context.Context, id billing.UsageBackfillID) (*billing.UsageBackfill, error) {
	if id.IsZero() {
		return nil, errUsageBackfillNotFound()
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	reg, err := merchantconfig.NewStore(s.DB).Registry(ctx)
	if err != nil {
		return nil, err
	}
	q := s.DB.Gen(ctx)
	row, err := q.GetUsageBackfillJob(ctx, gen.GetUsageBackfillJobParams{
		MerchantID: mid.UUID(),
		ID:         id.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errUsageBackfillNotFound()
	}
	if err != nil {
		return nil, err
	}
	return backfillWithDiffsToPublic(ctx, q, reg, row)
}

func lockBackfillCustomers(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, b *batch) error {
	var customerIDs []uuid.UUID
	seenCust := map[uuid.UUID]bool{}
	for i, ev := range b.events {
		if b.early[i] != nil || ev.CustomerID.IsZero() {
			continue
		}
		cid := ev.CustomerID.UUID()
		if !seenCust[cid] {
			seenCust[cid] = true
			customerIDs = append(customerIDs, cid)
		}
	}
	slices.SortFunc(customerIDs, compareUUID)
	for _, cid := range customerIDs {
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: cid}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (s Syncer) createBackfillSync(
	ctx context.Context,
	merchantID uuid.UUID,
	reg currency.Registry,
	reason string,
	keyPtr *string,
	digest []byte,
	b *batch,
	now time.Time,
) (*billing.UsageBackfill, bool, error) {
	var (
		out      *billing.UsageBackfill
		replayed bool
	)
	jobID := uuidutil.NewV7()
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "transaction_timeout", Value: strconv.Itoa(int(allowances.SyncTimeout / time.Millisecond)), IsLocal: true}); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, q, lockBudget); err != nil {
			return err
		}
		if _, err := q.ReadMerchantSettingsLock(ctx, merchantID); err != nil {
			return err
		}
		// Lock customers first, then enforce Idempotency-Key uniqueness in
		// PostgreSQL BEFORE writing any events to ClickHouse so concurrent
		// duplicate or conflicting requests never leak events into ClickHouse.
		if err := lockBackfillCustomers(ctx, q, merchantID, b); err != nil {
			return err
		}
		if keyPtr != nil {
			if existing, found, err := backfillByIdempotencyKey(ctx, q, reg, merchantID, *keyPtr, digest); err != nil {
				return err
			} else if found {
				out, replayed = existing, true
				return nil
			}
		}

		total := len(b.events)
		if _, err := q.InsertUsageBackfillJob(ctx, gen.InsertUsageBackfillJobParams{
			MerchantID:       merchantID,
			ID:               jobID,
			Reason:           reason,
			Status:           string(billing.UsageBackfillRunning),
			ClosedPeriodMode: string(billing.UsageBackfillClosedPeriodRefuse),
			TotalEvents:      int32(total), // #nosec G115 -- bounded by MaxUsageEvents
			AcceptedCount:    0,
			RefusedCount:     0,
			RefusedDetails:   []byte("[]"),
			IdempotencyKey:   keyPtr,
			RequestDigest:    digest,
			CreatedAt:        now,
			StartedAt:        &now,
		}); err != nil {
			return err
		}

		refused, err := s.backfillBatchTx(ctx, q, tx, merchantID, b, nil)
		if err != nil {
			return err
		}
		refusedJSON, err := json.Marshal(refused)
		if err != nil {
			return err
		}
		refusedCount := len(refused)
		acceptedCount := max(total-refusedCount, 0)
		finishedAt := s.Now().UTC()
		row, err := q.CompleteUsageBackfillJob(ctx, gen.CompleteUsageBackfillJobParams{
			MerchantID:     merchantID,
			ID:             jobID,
			AcceptedCount:  int32(acceptedCount), // #nosec G115 -- bounded by MaxUsageEvents
			RefusedCount:   int32(refusedCount),  // #nosec G115 -- bounded by MaxUsageEvents
			RefusedDetails: refusedJSON,
			Now:            finishedAt,
		})
		if err != nil {
			return err
		}
		out, err = backfillToPublic(row)
		return err
	})
	if lockTimedOut(err) {
		return nil, false, errLockBudget
	}
	if err != nil {
		if keyPtr != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "usage_backfill_jobs_idempotency_key" {
				if existing, found, lookupErr := backfillByIdempotencyKey(ctx, s.DB.Gen(ctx), reg, merchantID, *keyPtr, digest); lookupErr == nil && found {
					return existing, true, nil
				} else if lookupErr != nil {
					return nil, false, lookupErr
				}
			}
		}
		return nil, false, err
	}
	return out, replayed, nil
}

// RunBackfillChunkItems ingests one chunk of pre-validated async backfill
// items inside a single transaction, enforcing the closed-period guard per
// event and mapping refusal indexes and param paths back to the original
// submitted batch indexes.
func (s Syncer) RunBackfillChunkItems(ctx context.Context, merchantID uuid.UUID, items []jobargs.UsageBackfillItem) (accepted int, refused []billing.UsageEventRefusal, err error) {
	if len(items) == 0 {
		return 0, nil, nil
	}
	events := make([]billing.UsageEvent, len(items))
	for i, it := range items {
		events[i] = it.Event
	}
	b, err := s.prepareBackfill(ctx, merchantID, events, false)
	if err != nil {
		return 0, nil, err
	}
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "transaction_timeout", Value: strconv.Itoa(int(allowances.SyncTimeout / time.Millisecond)), IsLocal: true}); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, q, lockBudget); err != nil {
			return err
		}
		if _, err := q.ReadMerchantSettingsLock(ctx, merchantID); err != nil {
			return err
		}
		if err := lockBackfillCustomers(ctx, q, merchantID, b); err != nil {
			return err
		}
		ref, err := s.backfillBatchTx(ctx, q, tx, merchantID, b, nil)
		if err != nil {
			return err
		}
		for i := range ref {
			localIdx := ref[i].Index
			origIdx := items[localIdx].Index
			ref[i].Index = origIdx
			if ref[i].Error != nil && ref[i].Error.Param != nil {
				oldPrefix := fmt.Sprintf("events[%d]", localIdx)
				newPrefix := fmt.Sprintf("events[%d]", origIdx)
				if rest, ok := strings.CutPrefix(*ref[i].Error.Param, oldPrefix); ok {
					remapped := newPrefix + rest
					ref[i].Error.Param = &remapped
				}
			}
		}
		refused = ref
		accepted = max(len(items)-len(ref), 0)
		return nil
	})
	if lockTimedOut(err) {
		return 0, nil, errLockBudget
	}
	return accepted, refused, err
}

// backfillBatchTx runs usage intake for a backfill batch with no 6-day expiry
// cutoff, assuming customer locks are already held, and strictly enforcing
// closed-period protection (409 usage_period_closed) per event and sync
// transaction timeout before commit.
// confirmedClosed is non-nil on confirmation. Closed events share the store write
// with open intake, and any new refusal aborts confirmation before that write.
func (s Syncer) backfillBatchTx(ctx context.Context, q *gen.Queries, tx pgx.Tx, merchantID uuid.UUID, b *batch, confirmedClosed []eventstore.UsageEvent) ([]billing.UsageEventRefusal, error) {
	store := s.DB.EventStore()
	if store == nil {
		return nil, eventstore.Required("usage")
	}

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

	if err := inferUsageCurrencies(ctx, q, merchantID, b, s.Now()); err != nil {
		return nil, err
	}
	run := s.newIntake(ctx, q, tx, merchantID, s.Now(), b, uuid.Nil, EventsFailpointKind)
	// Deliberately leave run.expiresBefore zero so historical events up to
	// retention.UsageIngestWindow (35d) are admitted.
	ids := make([]uuid.UUID, len(b.events))
	first := map[uuid.UUID]int{}
	copyOf := map[int]int{}
	var probe []uuid.UUID
	for i := range b.events {
		ids[i] = run.eventID(i)
		if j, ok := first[ids[i]]; ok {
			copyOf[i] = j
			continue
		}
		first[ids[i]] = i
		probe = append(probe, ids[i])
	}

	realNow := time.Now() //openrails:clock event dedup retention uses wall clock
	stored, err := store.StoredSince(ctx, realNow.Add(-store.EventDedupKept()).UTC(), probe)
	if err != nil {
		return nil, err
	}
	run.settled.SetStored(stored)

	var copies []eventstore.UsageEvent
	var items []ledger.UsageItem
	var index []int
	for i, u := range b.events {
		if _, dup := copyOf[i]; dup {
			continue
		}
		if c, ok := stored[ids[i]]; ok {
			if confirmedClosed != nil && !c.CustomerID.IsZero() && c.CustomerID != u.CustomerID {
				return nil, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "open-period usage changed since the backfill preview; preview again")
			}
			if c.Outcome == eventstore.UsageRefused {
				run.answer(i, storedRefusal(c.Refusal, i))
			} else {
				copies = append(copies, c)
			}
			continue
		}
		if err := b.early[i]; err != nil {
			run.answer(i, prefixParam(err, fmt.Sprintf("events[%d]", i)))
			continue
		}
		item, err := run.usageItem(u)
		if err != nil {
			if _, coded := asCoded(err); !coded {
				return nil, err
			}
			run.answer(i, prefixParam(err, fmt.Sprintf("events[%d]", i)))
			continue
		}
		item.EventID, item.StreamID = ids[i], uuid.Nil
		items = append(items, item)
		index = append(index, i)
	}

	if len(copies) > 0 {
		queued, err := run.ledger.StoredUsage(ctx, q, merchantID, copies)
		if err != nil {
			return nil, err
		}
		run.storedQueued = queued
	}

	if len(items) > 0 {
		in, err := run.ledger.PrepareUsageTx(ctx, q, run.settled, items)
		if err != nil {
			return nil, err
		}
		var closedCheckErr error
		in.FilterEvents(func(j int, ev *eventstore.UsageEvent) error {
			if closedCheckErr != nil {
				return nil
			}
			end, ok, err := getClosedEnd(ev.CustomerID.UUID(), ev.Currency)
			if err != nil {
				closedCheckErr = err
				return nil
			}
			if ok && (ev.OccurredAt.Before(end) || ev.PeriodStartsAt.Before(end)) {
				return errUsagePeriodClosed("an issued usage invoice already closes the period covering this event")
			}
			return nil
		})
		if closedCheckErr != nil {
			return nil, closedCheckErr
		}
		run.ledger.CommitUsageTx(q, in)
		for j, res := range in.Results {
			if res.Err == nil {
				continue
			}
			if _, coded := asCoded(res.Err); !coded {
				return nil, res.Err
			}
			run.answer(index[j], prefixParam(res.Err, fmt.Sprintf("events[%d]", index[j])))
		}
	}

	run.answerCopies(copyOf)
	if confirmedClosed != nil {
		if len(run.refused) > 0 {
			return nil, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "open-period usage changed since the backfill preview; preview again")
		}
		accounts := run.ledger.NewUsageAccounts(merchantID, items, run.now)
		if err := run.ledger.OpenUsageAccounts(ctx, q, merchantID, accounts); err != nil {
			return nil, err
		}
	}
	if err := run.store(confirmedClosed...); err != nil {
		return nil, err
	}
	if confirmedClosed == nil {
		if err := run.withinTimeout(); err != nil {
			return nil, err
		}
	}

	// Ensure deterministic order of refusals.
	slices.SortFunc(run.refused, func(a, b billing.UsageEventRefusal) int { return cmp.Compare(a.Index, b.Index) })
	return run.refused, nil
}

func backfillByIdempotencyKey(ctx context.Context, q *gen.Queries, reg currency.Registry, merchantID uuid.UUID, key string, digest []byte) (*billing.UsageBackfill, bool, error) {
	row, err := q.GetUsageBackfillJobByIdempotencyKey(ctx, gen.GetUsageBackfillJobByIdempotencyKeyParams{
		MerchantID:     merchantID,
		IdempotencyKey: key,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !bytes.Equal(row.RequestDigest, digest) {
		return nil, false, apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused,
			"Idempotency-Key was already used for a different usage backfill request")
	}
	out, err := backfillWithDiffsToPublic(ctx, q, reg, row)
	return out, true, err
}

func errUsageBackfillNotFound() error {
	return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound,
		"no usage backfill job matches the id")
}
