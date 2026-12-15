package usagestreams

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

const maxCorrectionReasonBytes = 1024

// storedUsageSnapshot persists both the public snapshot fields and the exact
// stamped charges/limits/stated micro-units of an event revision so subsequent
// revisions can negate them accurately without re-deriving past pricing.
type storedUsageSnapshot struct {
	ID             string                   `json:"id"`
	Source         string                   `json:"source,omitempty"`
	CustomerID     billing.CustomerID       `json:"customer_id"`
	Currency       catalog.Currency         `json:"currency"`
	EventType      string                   `json:"event_type"`
	Invoker        string                   `json:"invoker,omitempty"`
	Timestamp      time.Time                `json:"timestamp"`
	AdmittedAt     time.Time                `json:"admitted_at"`
	IngestedAt     time.Time                `json:"ingested_at,omitempty"`
	PeriodStartsAt time.Time                `json:"period_starts_at"`
	Properties     string                   `json:"properties,omitempty"`
	Stated         *int64                   `json:"stated,omitempty"`
	Amount         *catalog.Decimal         `json:"amount,omitempty"`
	Charges        []eventstore.UsageCharge `json:"charges,omitempty"`
	Limits         []eventstore.UsageLimit  `json:"limits,omitempty"`
	Throttles      []admissionstate.Count   `json:"throttles,omitempty"`
	ThrottlesKnown bool                     `json:"throttles_known,omitempty"`
}

func snapshotFromEvent(reg currency.Registry, ev eventstore.UsageEvent) storedUsageSnapshot {
	snap := storedUsageSnapshot{
		ID:             ev.ID,
		Source:         ev.Source,
		CustomerID:     ev.CustomerID,
		Currency:       catalog.Currency(ev.Currency),
		EventType:      ev.EventType,
		Invoker:        ev.Invoker,
		Timestamp:      ev.OccurredAt.UTC(),
		AdmittedAt:     ev.AdmittedAt.UTC(),
		IngestedAt:     ev.IngestedAt.UTC(),
		PeriodStartsAt: ev.PeriodStartsAt.UTC(),
		Properties:     ev.Properties,
		Charges:        ev.Charges,
		Limits:         ev.Limits,
	}
	if ev.Stated != nil {
		v := *ev.Stated
		snap.Stated = &v
		if cur, ok := reg.Lookup(ev.Currency); ok {
			dec := catalog.FormatDecimal(v, cur.Decimals)
			snap.Amount = &dec
		}
	}
	return snap
}

func (s storedUsageSnapshot) toPublic() billing.UsageEventSnapshot {
	var props billing.UsageProperties
	if s.Properties != "" {
		_ = json.Unmarshal([]byte(s.Properties), &props)
	}
	return billing.UsageEventSnapshot{
		ID:             s.ID,
		Source:         s.Source,
		CustomerID:     s.CustomerID,
		Currency:       s.Currency,
		EventType:      s.EventType,
		Invoker:        s.Invoker,
		Timestamp:      s.Timestamp.UTC(),
		AdmittedAt:     s.AdmittedAt.UTC(),
		PeriodStartsAt: s.PeriodStartsAt.UTC(),
		Properties:     props,
		Amount:         s.Amount,
	}
}

func correctionToPublic(row gen.BillingUsageEventCorrection) (*billing.UsageEventCorrection, error) {
	var before storedUsageSnapshot
	if err := json.Unmarshal(row.BeforeSnapshot, &before); err != nil {
		return nil, fmt.Errorf("decode before_snapshot for correction %s: %w", row.ID, err)
	}
	var after *billing.UsageEventSnapshot
	if len(row.AfterSnapshot) > 0 {
		var a storedUsageSnapshot
		if err := json.Unmarshal(row.AfterSnapshot, &a); err != nil {
			return nil, fmt.Errorf("decode after_snapshot for correction %s: %w", row.ID, err)
		}
		pub := a.toPublic()
		after = &pub
	}
	return &billing.UsageEventCorrection{
		ID:         billing.UsageCorrectionID(row.ID),
		EventID:    row.ExternalID,
		Source:     row.Source,
		CustomerID: billing.CustomerID(row.CustomerID),
		Revision:   int(row.Revision),
		Action:     billing.UsageCorrectionAction(row.Action),
		Reason:     row.Reason,
		Before:     before.toPublic(),
		After:      after,
		CreatedAt:  row.CreatedAt.UTC(),
	}, nil
}

func validateCleanText(param, value string, required bool, maxBytes int) error {
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return invalid(param, "%s must be valid UTF-8 without NUL bytes", param)
	}
	trimmed := strings.TrimSpace(value)
	if required && trimmed == "" {
		return invalid(param, "%s is required", param)
	}
	if len(value) > maxBytes {
		return invalid(param, "%s must be at most %d bytes", param, maxBytes)
	}
	return nil
}

func validatePropertiesUTF8(props map[string]any, path string) error {
	for k, v := range props {
		if !utf8.ValidString(k) || strings.ContainsRune(k, 0) {
			return invalid(path, "%s contains invalid UTF-8 or NUL bytes", path)
		}
		switch x := v.(type) {
		case string:
			if !utf8.ValidString(x) || strings.ContainsRune(x, 0) {
				return invalid(path+"."+k, "%s must be valid UTF-8 without NUL bytes", path+"."+k)
			}
		case map[string]any:
			if err := validatePropertiesUTF8(x, path+"."+k); err != nil {
				return err
			}
		case billing.UsageProperties:
			if err := validatePropertiesUTF8(x, path+"."+k); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateReason(reason string) error {
	if err := validateCleanText("reason", reason, true, maxCorrectionReasonBytes); err != nil {
		return err
	}
	if cardguard.ContainsPAN(reason) {
		return invalid("reason", "a card number is accepted only in a card field")
	}
	return nil
}

func validateEventIdentity(externalID, source string) error {
	if externalID == "" || len(externalID) > 255 || !utf8.ValidString(externalID) || strings.ContainsRune(externalID, 0) {
		return invalid("id", "id must be 1 to 255 bytes of valid UTF-8 without NUL bytes")
	}
	if cardguard.ContainsPAN(externalID) {
		return invalid("id", "a card number is accepted only in a card field")
	}
	if len(source) > 255 || !utf8.ValidString(source) || strings.ContainsRune(source, 0) {
		return invalid("source", "source must be at most 255 bytes of valid UTF-8 without NUL bytes")
	}
	if cardguard.ContainsPAN(source) {
		return invalid("source", "a card number is accepted only in a card field")
	}
	return nil
}

func correctionRequestDigest(action billing.UsageCorrectionAction, externalID string, params any) ([]byte, error) {
	raw, err := json.Marshal(struct {
		Action billing.UsageCorrectionAction `json:"action"`
		ID     string                        `json:"id"`
		Params any                           `json:"params"`
	}{Action: action, ID: externalID, Params: params})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

// AmendEvent appends a compensating -1 row and a replacement +1 row for an
// active usage event in an open billing period, recording an immutable audit
// entry in billing.usage_event_corrections.
func (s Syncer) AmendEvent(ctx context.Context, idempotencyKey, externalID string, p billing.AmendUsageEventParams) (*billing.UsageEventCorrection, bool, error) {
	if err := validateEventIdentity(externalID, p.Source); err != nil {
		return nil, false, err
	}
	if err := validateReason(p.Reason); err != nil {
		return nil, false, err
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, false, invalid(field, "a card number is accepted only in a card field")
	}
	if p.Properties != nil {
		if err := validatePropertiesUTF8(p.Properties, "properties"); err != nil {
			return nil, false, err
		}
	}
	if p.Invoker != nil {
		if err := validateCleanText("invoker", *p.Invoker, false, 255); err != nil {
			return nil, false, err
		}
	}
	if p.EventType != "" {
		if err := validateCleanText("event_type", p.EventType, false, 255); err != nil {
			return nil, false, err
		}
	}
	if !utf8.ValidString(idempotencyKey) || strings.ContainsRune(idempotencyKey, 0) {
		return nil, false, invalid("Idempotency-Key", "Idempotency-Key must be valid UTF-8 without NUL bytes")
	}
	digest, err := correctionRequestDigest(billing.UsageCorrectionAmend, externalID, p)
	if err != nil {
		return nil, false, err
	}
	return s.applyCorrection(ctx, idempotencyKey, digest, billing.UsageCorrectionAmend, externalID, p.Source, p.Reason, &p)
}

// VoidEvent appends a compensating -1 row for an active usage event in an open
// billing period, recording an immutable audit entry in
// billing.usage_event_corrections.
func (s Syncer) VoidEvent(ctx context.Context, idempotencyKey, externalID string, p billing.VoidUsageEventParams) (*billing.UsageEventCorrection, bool, error) {
	if err := validateEventIdentity(externalID, p.Source); err != nil {
		return nil, false, err
	}
	if err := validateReason(p.Reason); err != nil {
		return nil, false, err
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, false, invalid(field, "a card number is accepted only in a card field")
	}
	if !utf8.ValidString(idempotencyKey) || strings.ContainsRune(idempotencyKey, 0) {
		return nil, false, invalid("Idempotency-Key", "Idempotency-Key must be valid UTF-8 without NUL bytes")
	}
	digest, err := correctionRequestDigest(billing.UsageCorrectionVoid, externalID, p)
	if err != nil {
		return nil, false, err
	}
	return s.applyCorrection(ctx, idempotencyKey, digest, billing.UsageCorrectionVoid, externalID, p.Source, p.Reason, nil)
}

func (s Syncer) applyCorrection(
	ctx context.Context,
	idempotencyKey string,
	digest []byte,
	action billing.UsageCorrectionAction,
	externalID, source, reason string,
	amend *billing.AmendUsageEventParams,
) (*billing.UsageEventCorrection, bool, error) {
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

	// Fast-path idempotency check before any ClickHouse lookup or customer lock.
	if existing, found, err := correctionByIdempotencyKey(ctx, s.DB.Gen(ctx), mid.UUID(), idempotencyKey, digest); err != nil {
		return nil, false, err
	} else if found {
		return existing, true, nil
	}

	rootEventID := eventstore.EventID(mid, source, externalID)

	// Read prior correction (if any) and ClickHouse root event outside any
	// Postgres lock solely to discover customer_id before acquiring
	// LockCustomerForSpend. Never short-circuit on void state here so a
	// concurrent retry with the same Idempotency-Key replays cleanly under the
	// customer lock.
	var (
		priorRow   *gen.BillingUsageEventCorrection
		rootEvent  eventstore.UsageEvent
		rootFound  bool
		customerID billing.CustomerID
	)
	if row, err := s.DB.Gen(ctx).GetLatestUsageEventCorrection(ctx, gen.GetLatestUsageEventCorrectionParams{
		MerchantID:  mid.UUID(),
		RootEventID: rootEventID,
	}); err == nil {
		priorRow = &row
		customerID = billing.CustomerID(row.CustomerID)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}

	rootEvent, rootFound, err = store.LookupUsageEvent(ctx, rootEventID)
	if err != nil {
		return nil, false, err
	}
	if rootFound {
		if rootEvent.Outcome == eventstore.UsageRefused {
			return nil, false, errUsageEventNotFound()
		}
		if customerID.IsZero() {
			customerID = rootEvent.CustomerID
		}
	}
	if !rootFound && priorRow == nil {
		return nil, false, errUsageEventNotFound()
	}
	if s.Allows != nil && !s.Allows(customerID) {
		return nil, false, apperr.New(http.StatusForbidden, billing.CodeServiceCredentialCustomerScopeDenied,
			"the credential's customer scope does not include the customer").WithParam("customer_id")
	}

	var (
		out      *billing.UsageEventCorrection
		replayed bool
	)
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "transaction_timeout", Value: strconv.Itoa(int(allowances.SyncTimeout / time.Millisecond)), IsLocal: true}); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, q, lockBudget); err != nil {
			return err
		}
		if _, err := q.ReadMerchantSettingsLock(ctx, mid.UUID()); err != nil {
			return err
		}

		// Serialize with postings, invoice issuance, and concurrent corrections
		// BEFORE checking idempotency key so a concurrent same-key retry waits
		// for the winner to commit and replays 200 OK instead of racing into
		// 409 usage_event_voided.
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customerID.UUID()}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errUsageEventNotFound()
			}
			return err
		}

		// Re-check idempotency key under the customer lock.
		if existing, found, err := correctionByIdempotencyKey(ctx, q, mid.UUID(), idempotencyKey, digest); err != nil {
			return err
		} else if found {
			out, replayed = existing, true
			return nil
		}

		// Re-read the latest correction under the customer lock.
		var (
			before   storedUsageSnapshot
			revision uint32 = 1
		)
		latest, err := q.GetLatestUsageEventCorrection(ctx, gen.GetLatestUsageEventCorrectionParams{
			MerchantID:  mid.UUID(),
			RootEventID: rootEventID,
		})
		switch {
		case err == nil:
			if latest.Action == string(billing.UsageCorrectionVoid) {
				return errUsageEventVoided()
			}
			if len(latest.AfterSnapshot) == 0 {
				return fmt.Errorf("usagestreams: amend correction %s missing after_snapshot", latest.ID)
			}
			if err := json.Unmarshal(latest.AfterSnapshot, &before); err != nil {
				return fmt.Errorf("usagestreams: decode after_snapshot %s: %w", latest.ID, err)
			}
			revision = uint32(latest.Revision + 1) // #nosec G115 -- revision is positive int32
		case errors.Is(err, pgx.ErrNoRows):
			before = snapshotFromEvent(reg, rootEvent)
		default:
			return err
		}

		// Check raw event retention expiry (ClickHouse TTL minus clock skew)
		// after ruling out idempotent replay and already-voided state.
		realNow := time.Now().UTC() //openrails:clock raw event retention uses wall clock
		retentionLimit := max(store.EventsKept()-retention.UsageClockSkew, 0)
		if !rootFound || (!rootEvent.IngestedAt.IsZero() && realNow.Sub(rootEvent.IngestedAt) > retentionLimit) {
			return apperr.New(http.StatusUnprocessableEntity, billing.CodeUsageExpired,
				"the usage event is outside the event store's raw retention window and can no longer be amended or voided")
		}

		// Enforce immutability of customer_id and currency on amend.
		if amend != nil {
			if !amend.CustomerID.IsZero() && amend.CustomerID != before.CustomerID {
				return invalid("customer_id", "customer_id is immutable on amend")
			}
			if amend.Currency != "" && ledger.NormalizeCurrency(string(amend.Currency)) != string(before.Currency) {
				return invalid("currency", "currency is immutable on amend")
			}
		}

		// Closed-period guard: refuse if any issued usage invoice covers the
		// event's current period or occurred_at.
		latestIssuedEnd, hasIssued, err := latestIssuedUsageEnd(ctx, q, mid.UUID(), customerID.UUID(), string(before.Currency))
		if err != nil {
			return err
		}
		if hasIssued && (before.Timestamp.Before(latestIssuedEnd) || before.PeriodStartsAt.Before(latestIssuedEnd)) {
			return errUsagePeriodClosed("an issued usage invoice already closes the period covering this event")
		}

		txLedger := s.Ledger.WithDatabase(s.DB.NewWithPgxTx(tx))
		beforeThrottles := before.Throttles
		if !before.ThrottlesKnown {
			var beforeProps map[string]any
			if before.Properties != "" {
				var existing billing.UsageProperties
				if err := json.Unmarshal([]byte(before.Properties), &existing); err != nil {
					return fmt.Errorf("decode prior event properties: %w", err)
				}
				beforeProps = existing
			}
			beforeAt := before.AdmittedAt
			if beforeAt.IsZero() {
				beforeAt = before.Timestamp
			}
			var err error
			beforeThrottles, err = txLedger.CounterCountsTx(ctx, q, mid.UUID(), customerID.UUID(), before.EventType, beforeProps, beforeAt)
			if err != nil {
				return err
			}
			before.Throttles = beforeThrottles
			before.ThrottlesKnown = true
		}

		negEvent := negatingEvent(mid, rootEventID, revision, before)
		negEnd, err := txLedger.PeriodEndFor(ctx, q, mid.UUID(), customerID.UUID(), string(before.Currency), before.PeriodStartsAt)
		if err != nil {
			return err
		}
		negEvent.PeriodEndsAt = negEnd

		chRows := []eventstore.UsageEvent{negEvent}
		var (
			afterSnap      *storedUsageSnapshot
			afterThrottles []admissionstate.Count
			posEventID     *uuid.UUID
			posEventPtr    *eventstore.UsageEvent
		)
		if amend != nil {
			posID := eventstore.CorrectionEventID(mid, rootEventID, revision, true)
			item, err := buildAmendedItem(reg, before, *amend, posID)
			if err != nil {
				return err
			}
			stamped, stampedThrottles, err := txLedger.StampUsageItemTx(ctx, q, item)
			if err != nil {
				return err
			}
			// Closed-period guard for the amended timestamp / pricing period.
			if hasIssued && (stamped.OccurredAt.Before(latestIssuedEnd) || stamped.PeriodStartsAt.Before(latestIssuedEnd)) {
				return errUsagePeriodClosed("the amended timestamp falls in a closed billing period")
			}
			stamped.Sign = 1
			stamped.Revision = revision
			stamped.SupersedesEventID = rootEventID
			stamped.IngestedAt = before.IngestedAt
			afterThrottles = nonRateCounts(stampedThrottles)
			snap := snapshotFromEvent(reg, *stamped)
			snap.Throttles = afterThrottles
			snap.ThrottlesKnown = true
			afterSnap = &snap
			posEventID = &posID
			posEventPtr = stamped
			chRows = append(chRows, *stamped)
		}

		// Always probe BOTH neg and pos deterministic IDs for this revision to
		// detect prior crashed commits and refuse any divergent/orphaned rows.
		expectedPosID := eventstore.CorrectionEventID(mid, rootEventID, revision, true)
		alreadyStored, err := store.LookupUsageEvents(ctx, []uuid.UUID{negEvent.EventID, expectedPosID})
		if err != nil {
			return err
		}
		if existingNeg, ok := alreadyStored[negEvent.EventID]; ok {
			if !usageEventContentEqual(existingNeg, negEvent) {
				return fmt.Errorf("usagestreams: conflicting compensating event %s already stored for revision %d of %s", negEvent.EventID, revision, rootEventID)
			}
		}
		if posEventPtr == nil {
			if _, hasOrphanPos := alreadyStored[expectedPosID]; hasOrphanPos {
				return fmt.Errorf("usagestreams: orphaned replacement event %s already stored for revision %d of %s", expectedPosID, revision, rootEventID)
			}
		} else if existingPos, ok := alreadyStored[expectedPosID]; ok {
			if !usageEventContentEqual(existingPos, *posEventPtr) {
				return fmt.Errorf("usagestreams: conflicting replacement event %s already stored for revision %d of %s", expectedPosID, revision, rootEventID)
			}
		}

		// Already-posted guard: refuse any void or downward amend that would
		// push any (period_starts_at, meter_key, cell, price_id) below
		// billing.usage_totals already posted to the ledger.
		if err := checkAlreadyPosted(ctx, q, store, mid.UUID(), customerID, string(before.Currency), negEvent, posEventPtr, alreadyStored); err != nil {
			return err
		}

		// Queue affected period(s) for posting and hold the usage account by
		// key share so concurrent postings observe the ClickHouse write.
		if err := txLedger.QueueUsage(ctx, q, mid.UUID(), chRows); err != nil {
			return err
		}

		beforeJSON, err := json.Marshal(before)
		if err != nil {
			return err
		}
		var afterJSON []byte
		if afterSnap != nil {
			afterJSON, err = json.Marshal(afterSnap)
			if err != nil {
				return err
			}
		}

		row, err := q.InsertUsageEventCorrection(ctx, gen.InsertUsageEventCorrectionParams{
			MerchantID:     mid.UUID(),
			ID:             uuidutil.NewV7(),
			RootEventID:    rootEventID,
			Source:         source,
			ExternalID:     externalID,
			CustomerID:     customerID.UUID(),
			Revision:       int32(revision), // #nosec G115 -- revision is positive
			Action:         string(action),
			Reason:         strings.TrimSpace(reason),
			BeforeSnapshot: beforeJSON,
			AfterSnapshot:  afterJSON,
			NegEventID:     negEvent.EventID,
			PosEventID:     posEventID,
			IdempotencyKey: idempotencyKey,
			RequestDigest:  digest,
			CreatedAt:      s.Now().UTC(),
		})
		if err != nil {
			return err
		}

		// Insert only compensating rows not already stored in ClickHouse as the
		// last step before Postgres commit.
		var fresh []eventstore.UsageEvent
		for _, r := range chRows {
			if _, ok := alreadyStored[r.EventID]; !ok {
				fresh = append(fresh, r)
			}
		}
		if err := store.InsertUsage(ctx, fresh); err != nil {
			return err
		}
		txLedger.ApplyCorrectionThrottles(ctx, q, mid.UUID(), customerID.UUID(), s.Now().UTC(), "corr:"+negEvent.EventID.String(), beforeThrottles, afterThrottles)

		txLedger.InvalidateViewPending(q, mid.UUID(), customerID.UUID(), string(before.Currency))

		out, err = correctionToPublic(row)
		return err
	})
	if lockTimedOut(err) {
		return nil, false, errLockBudget
	}
	if err != nil {
		// Handle concurrent idempotency-key race cleanly.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "usage_event_corrections_idempotency_key" {
			if existing, found, lookupErr := correctionByIdempotencyKey(ctx, s.DB.Gen(ctx), mid.UUID(), idempotencyKey, digest); lookupErr == nil && found {
				return existing, true, nil
			} else if lookupErr != nil {
				return nil, false, lookupErr
			}
		}
		return nil, false, err
	}
	return out, replayed, nil
}

func correctionByIdempotencyKey(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, key string, digest []byte) (*billing.UsageEventCorrection, bool, error) {
	row, err := q.GetUsageEventCorrectionByIdempotencyKey(ctx, gen.GetUsageEventCorrectionByIdempotencyKeyParams{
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
			"Idempotency-Key was already used for a different usage event correction request")
	}
	out, err := correctionToPublic(row)
	return out, true, err
}

func latestIssuedUsageEnd(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string) (time.Time, bool, error) {
	end, err := q.LatestIssuedUsageInvoiceEnd(ctx, gen.LatestIssuedUsageInvoiceEndParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		Currency:   currency,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return end.UTC(), true, nil
}

func buildAmendedItem(reg currency.Registry, before storedUsageSnapshot, amend billing.AmendUsageEventParams, eventID uuid.UUID) (ledger.UsageItem, error) {
	eventType := before.EventType
	if amend.EventType != "" {
		eventType = amend.EventType
	}
	occurredAt := before.Timestamp.UTC()
	if amend.Timestamp != nil && !amend.Timestamp.IsZero() {
		occurredAt = amend.Timestamp.UTC()
	}
	admittedAt := before.AdmittedAt.UTC()
	if amend.AdmittedAt != nil && !amend.AdmittedAt.IsZero() {
		admittedAt = amend.AdmittedAt.UTC()
	} else if amend.Timestamp != nil && !amend.Timestamp.IsZero() && before.AdmittedAt.Equal(before.Timestamp) {
		admittedAt = occurredAt
	}
	invoker := before.Invoker
	if amend.Invoker != nil {
		invoker = *amend.Invoker
	}
	var props map[string]any
	if amend.Properties != nil {
		props = amend.Properties
	} else if before.Properties != "" {
		var existing billing.UsageProperties
		if err := json.Unmarshal([]byte(before.Properties), &existing); err != nil {
			return ledger.UsageItem{}, fmt.Errorf("decode prior event properties: %w", err)
		}
		props = existing
	}
	var amount *int64
	if amend.Amount != nil {
		cur, ok := reg.Lookup(string(before.Currency))
		if !ok {
			return ledger.UsageItem{}, apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported,
				fmt.Sprintf("unknown currency %q: an amount needs its scale", before.Currency)).WithParam("currency")
		}
		parsed, err := amend.Amount.ParseInt64(cur.Decimals)
		if err != nil {
			return ledger.UsageItem{}, invalid("amount", "amount: %v", err)
		}
		amount = &parsed
	} else if before.Stated != nil {
		v := *before.Stated
		amount = &v
	}
	return ledger.UsageItem{
		EventID:    eventID,
		Source:     before.Source,
		ID:         before.ID,
		Customer:   before.CustomerID,
		Invoker:    invoker,
		Currency:   string(before.Currency),
		EventType:  eventType,
		Properties: props,
		Amount:     amount,
		OccurredAt: occurredAt,
		AdmittedAt: &admittedAt,
	}, nil
}

func negatingEvent(mid billing.MerchantID, rootEventID uuid.UUID, revision uint32, prev storedUsageSnapshot) eventstore.UsageEvent {
	negCharges := make([]eventstore.UsageCharge, len(prev.Charges))
	for i, c := range prev.Charges {
		negCharges[i] = eventstore.UsageCharge{
			Meter:    c.Meter,
			Cell:     c.Cell,
			PriceID:  c.PriceID,
			Quantity: -c.Quantity,
			Stated:   -c.Stated,
		}
	}
	negLimits := make([]eventstore.UsageLimit, len(prev.Limits))
	for i, l := range prev.Limits {
		negLimits[i] = eventstore.UsageLimit{
			Key:            l.Key,
			WindowStartsAt: l.WindowStartsAt.UTC(),
			WindowEndsAt:   l.WindowEndsAt,
			Units:          -l.Units,
		}
	}
	var negStated *int64
	if prev.Stated != nil {
		v := -*prev.Stated
		negStated = &v
	}
	return eventstore.UsageEvent{
		EventID:           eventstore.CorrectionEventID(mid, rootEventID, revision, false),
		CustomerID:        prev.CustomerID,
		Currency:          string(prev.Currency),
		EventType:         prev.EventType,
		Invoker:           prev.Invoker,
		Outcome:           eventstore.UsageSucceeded,
		Sign:              -1,
		Revision:          revision,
		SupersedesEventID: rootEventID,
		Source:            prev.Source,
		ID:                prev.ID,
		OccurredAt:        prev.Timestamp.UTC(),
		AdmittedAt:        prev.AdmittedAt.UTC(),
		PeriodStartsAt:    prev.PeriodStartsAt.UTC(),
		Properties:        prev.Properties,
		Stated:            negStated,
		Charges:           negCharges,
		Limits:            negLimits,
	}
}

type usagePositionKey struct {
	period  time.Time
	meter   string
	cell    string
	priceID uuid.UUID
}

type usagePositionVal struct {
	quantity int64
	stated   int64
}

func checkAlreadyPosted(
	ctx context.Context,
	q *gen.Queries,
	store *eventstore.Store,
	merchantID uuid.UUID,
	customerID billing.CustomerID,
	currency string,
	negEvent eventstore.UsageEvent,
	posEvent *eventstore.UsageEvent,
	alreadyStored map[uuid.UUID]eventstore.UsageEvent,
) error {
	minPeriod := negEvent.PeriodStartsAt.UTC()
	if posEvent != nil && posEvent.PeriodStartsAt.UTC().Before(minPeriod) {
		minPeriod = posEvent.PeriodStartsAt.UTC()
	}
	postedRows, err := q.ListUsagePositions(ctx, gen.ListUsagePositionsParams{
		MerchantID:  merchantID,
		CustomerIds: []uuid.UUID{customerID.UUID()},
		Currency:    currency,
		StartedFrom: minPeriod,
	})
	if err != nil {
		return err
	}
	if len(postedRows) == 0 {
		return nil
	}
	posted := make(map[usagePositionKey]usagePositionVal, len(postedRows))
	for _, r := range postedRows {
		k := usagePositionKey{
			period:  r.PeriodStartsAt.UTC(),
			meter:   r.MeterKey,
			cell:    r.Cell,
			priceID: r.VersionID,
		}
		posted[k] = usagePositionVal{quantity: r.Quantity, stated: r.Stated}
	}

	periods, err := store.UsagePeriods(ctx, []billing.CustomerID{customerID}, currency, minPeriod)
	if err != nil {
		return err
	}
	totals := make(map[usagePositionKey]usagePositionVal, len(periods))
	for _, p := range periods {
		k := usagePositionKey{
			period:  p.PeriodStartsAt.UTC(),
			meter:   p.Meter,
			cell:    p.Cell,
			priceID: p.PriceID,
		}
		totals[k] = usagePositionVal{quantity: p.Quantity, stated: p.Stated}
	}

	applyCharges := func(ev eventstore.UsageEvent) {
		if _, exists := alreadyStored[ev.EventID]; exists {
			return
		}
		for _, c := range ev.Charges {
			k := usagePositionKey{
				period:  ev.PeriodStartsAt.UTC(),
				meter:   c.Meter,
				cell:    c.Cell,
				priceID: c.PriceID,
			}
			cur := totals[k]
			cur.quantity = satAdd(cur.quantity, c.Quantity)
			cur.stated = satAdd(cur.stated, c.Stated)
			totals[k] = cur
		}
	}
	applyCharges(negEvent)
	if posEvent != nil {
		applyCharges(*posEvent)
	}

	for k, p := range posted {
		cur := totals[k]
		if cur.quantity < p.quantity || cur.stated < p.stated {
			return apperr.New(http.StatusConflict, billing.CodeUsageAlreadyPosted,
				"the correction would reduce usage below the quantity or stated amount already posted to the billing ledger")
		}
	}
	return nil
}

func nonRateCounts(cs []admissionstate.Count) []admissionstate.Count {
	var out []admissionstate.Count
	for _, c := range cs {
		if c.Rate || c.Units == 0 {
			continue
		}
		c.ID = ""
		c.Capacity = 0
		out = append(out, c)
	}
	return out
}

func errUsageEventNotFound() error {
	return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound,
		"no stored usage event matches the id and source within raw event retention")
}

func errUsageEventVoided() error {
	return apperr.New(http.StatusConflict, billing.CodeUsageEventVoided,
		"the usage event was already voided and cannot be amended or voided again")
}

func errUsagePeriodClosed(msg string) error {
	return apperr.New(http.StatusConflict, billing.CodeUsagePeriodClosed, msg)
}

func normalizeEventProperties(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "{}" || p == "null" {
		return "{}"
	}
	return p
}

func sameClickHouseTime(a, b time.Time) bool {
	return a.UTC().Truncate(time.Microsecond).Equal(b.UTC().Truncate(time.Microsecond))
}

func usageEventContentEqual(a, b eventstore.UsageEvent) bool {
	if a.EventID != b.EventID ||
		a.CustomerID != b.CustomerID ||
		a.Currency != b.Currency ||
		a.EventType != b.EventType ||
		a.Invoker != b.Invoker ||
		a.Outcome != b.Outcome ||
		a.Sign != b.Sign ||
		a.Revision != b.Revision ||
		a.SupersedesEventID != b.SupersedesEventID ||
		a.Source != b.Source ||
		a.ID != b.ID ||
		!sameClickHouseTime(a.OccurredAt, b.OccurredAt) ||
		!sameClickHouseTime(a.PeriodStartsAt, b.PeriodStartsAt) ||
		normalizeEventProperties(a.Properties) != normalizeEventProperties(b.Properties) {
		return false
	}
	if (a.Stated == nil) != (b.Stated == nil) || (a.Stated != nil && *a.Stated != *b.Stated) {
		return false
	}
	if len(a.Charges) != len(b.Charges) {
		return false
	}
	for i := range a.Charges {
		if a.Charges[i] != b.Charges[i] {
			return false
		}
	}
	if len(a.Limits) != len(b.Limits) {
		return false
	}
	for i := range a.Limits {
		al, bl := a.Limits[i], b.Limits[i]
		if al.Key != bl.Key || !sameClickHouseTime(al.WindowStartsAt, bl.WindowStartsAt) || al.Units != bl.Units {
			return false
		}
		if (al.WindowEndsAt == nil) != (bl.WindowEndsAt == nil) || (al.WindowEndsAt != nil && !sameClickHouseTime(*al.WindowEndsAt, *bl.WindowEndsAt)) {
			return false
		}
	}
	return true
}
