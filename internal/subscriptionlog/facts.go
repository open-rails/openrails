package subscriptionlog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// Fact type constants matching billing.subscription_facts.fact_type CHECK.
const (
	FactOpeningAgreement           = "opening_agreement"
	FactImportDeclared             = "import_declared"
	FactProviderReadSettled        = "provider_read_settled"
	FactProviderTermsObserved      = "provider_terms_observed"
	FactPlanChanged                = "plan_changed"
	FactScheduledChangeSet         = "scheduled_change_set"
	FactScheduledChangeCanceled    = "scheduled_change_canceled"
	FactScheduledChangeApplied     = "scheduled_change_applied"
	FactCancelRequested            = "cancel_requested"
	FactResumeRequested            = "resume_requested"
	FactReinstateRequested         = "reinstate_requested"
	FactPaymentMethodUpdated       = "payment_method_updated"
	FactRecurringAgreementRestored = "recurring_agreement_restored"
	FactCardAdviceObserved         = "card_advice_observed"
	FactRenewalSkipped             = "renewal_skipped"
	FactCollectionResumed          = "collection_resumed"
	FactRenewalReanchored          = "renewal_reanchored"
	FactRenewalMissed              = "renewal_missed"
	FactNMIPassOver                = "nmi_pass_over"
	FactTakeoverCompleted          = "takeover_completed"
	FactTerminalHoldRecorded       = "terminal_hold_recorded"
	FactNoticeDisputed             = "notice_disputed"
	FactScheduleBound              = "schedule_bound"
	FactPruned                     = "pruned"
)

const (
	factDedupeMaxBytes = 512
	// digestTimeLayout matches PostgreSQL to_char(ts AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"').
	digestTimeLayout = "2006-01-02T15:04:05.000000Z"
)

var obsCurrencyRe = regexp.MustCompile(`^[A-Z0-9]{3,12}$`)

// FactParams describes one immutable row to append to billing.subscription_facts.
type FactParams struct {
	MerchantID         uuid.UUID
	SubscriptionID     uuid.UUID
	FactType           string
	EffectiveAt        time.Time
	ObservedAt         time.Time
	DedupeKey          string
	Source             string
	Actor              string
	Executor           string
	OperationID        *uuid.UUID
	EndReason          *string
	Immediate          *bool
	CertaintyLeg       *string
	Reason             string
	PriceID            *uuid.UUID
	ProductID          *uuid.UUID
	SubscriptionItemID *uuid.UUID
	PaymentMethodID    *uuid.UUID
	InvoiceID          *uuid.UUID
	PaymentID          *uuid.UUID
	ActionID           *uuid.UUID
	ImportID           *uuid.UUID
	Payload            any
}

// AppendFact validates, normalizes, and idempotently appends a fact to
// billing.subscription_facts (ON CONFLICT DO NOTHING).
func AppendFact(ctx context.Context, q *gen.Queries, p FactParams) error {
	if q == nil {
		return nil
	}
	arg, err := buildAppendFactParams(p)
	if err != nil {
		return err
	}
	return q.AppendSubscriptionFact(ctx, arg)
}

func buildAppendFactParams(p FactParams) (gen.AppendSubscriptionFactParams, error) {
	if p.MerchantID == uuid.Nil {
		return gen.AppendSubscriptionFactParams{}, errors.New("subscription fact: merchant_id is required")
	}
	if p.SubscriptionID == uuid.Nil {
		return gen.AppendSubscriptionFactParams{}, errors.New("subscription fact: subscription_id is required")
	}
	if !isValidFactType(p.FactType) {
		return gen.AppendSubscriptionFactParams{}, fmt.Errorf("subscription fact: invalid fact_type %q", p.FactType)
	}
	dedupeKey := clampDedupeKey(strings.TrimSpace(p.DedupeKey))
	if dedupeKey == "" {
		return gen.AppendSubscriptionFactParams{}, errors.New("subscription fact: dedupe_key is required")
	}
	effectiveAt := p.EffectiveAt.UTC()
	observedAt := p.ObservedAt.UTC()
	if effectiveAt.IsZero() && !observedAt.IsZero() {
		effectiveAt = observedAt
	}
	if observedAt.IsZero() && !effectiveAt.IsZero() {
		observedAt = effectiveAt
	}
	if effectiveAt.IsZero() {
		now := time.Now().UTC()
		effectiveAt = now
		observedAt = now
	}

	source := NormalizeFactSource(p.Source, "system")
	endReason := validFactEndReason(p.EndReason)
	immediate := p.Immediate
	if p.FactType == FactCancelRequested {
		if endReason == nil {
			unk := string(models.EndReasonUnknown)
			endReason = &unk
		}
		if immediate == nil {
			f := false
			immediate = &f
		}
	}

	payload, err := marshalFactPayload(p.Payload)
	if err != nil {
		return gen.AppendSubscriptionFactParams{}, fmt.Errorf("subscription fact payload: %w", err)
	}

	return gen.AppendSubscriptionFactParams{
		MerchantID:         p.MerchantID,
		SubscriptionID:     p.SubscriptionID,
		FactType:           p.FactType,
		EffectiveAt:        effectiveAt,
		ObservedAt:         observedAt,
		DedupeKey:          dedupeKey,
		Source:             source,
		Actor:              text(strings.TrimSpace(p.Actor)),
		Executor:           text(strings.TrimSpace(p.Executor)),
		OperationID:        nonNilUUIDPtr(p.OperationID),
		EndReason:          endReason,
		Immediate:          immediate,
		CertaintyLeg:       validCertaintyLeg(p.CertaintyLeg),
		Reason:             text(strings.TrimSpace(p.Reason)),
		PriceID:            nonNilUUIDPtr(p.PriceID),
		ProductID:          nonNilUUIDPtr(p.ProductID),
		SubscriptionItemID: nonNilUUIDPtr(p.SubscriptionItemID),
		PaymentMethodID:    nonNilUUIDPtr(p.PaymentMethodID),
		InvoiceID:          nonNilUUIDPtr(p.InvoiceID),
		PaymentID:          nonNilUUIDPtr(p.PaymentID),
		ActionID:           nonNilUUIDPtr(p.ActionID),
		ImportID:           nonNilUUIDPtr(p.ImportID),
		Payload:            payload,
	}, nil
}

// ScheduleObservationParams describes one external schedule observation for
// billing.provider_schedule_observations.
type ScheduleObservationParams struct {
	MerchantID         uuid.UUID
	PspID              uuid.UUID
	Rail               string
	RailSubscriptionID string
	Status             string
	RawStatus          *string
	RemoteCustomerRef  *string
	RemotePlanID       *string
	RemoteItemCount    *int32
	Amount             *int64
	RawAmount          *string
	Currency           *string
	IntervalDays       *int32
	IntervalMonths     *int32
	PeriodStartsAt     *time.Time
	NextBillingAt      *time.Time
	LastBilledAt       *time.Time
	StartedAt          *time.Time
	CanceledAt         *time.Time
	EndReason          *string
	ObservedAt         time.Time
	ObservationSource  string
	ExhaustiveRoster   bool
}

// NormalizeScheduleObservation canonicalizes obs so every CHECK constraint on
// billing.provider_schedule_observations holds. Returns false when the
// observation cannot be recorded (unsupported rail, empty id, or invalid status).
func NormalizeScheduleObservation(obs ScheduleObservationParams) (ScheduleObservationParams, bool) {
	if obs.MerchantID == uuid.Nil || obs.PspID == uuid.Nil {
		return ScheduleObservationParams{}, false
	}
	rail := strings.ToLower(strings.TrimSpace(obs.Rail))
	switch rail {
	case "nmi", "stripe", "ccbill":
	default:
		return ScheduleObservationParams{}, false
	}
	id := strings.TrimSpace(obs.RailSubscriptionID)
	if id == "" {
		return ScheduleObservationParams{}, false
	}
	status := strings.ToLower(strings.TrimSpace(obs.Status))
	switch status {
	case "active", "past_due", "paused", "canceled", "absent":
	default:
		return ScheduleObservationParams{}, false
	}
	source := strings.ToLower(strings.TrimSpace(obs.ObservationSource))
	switch source {
	case "roster", "probe", "webhook", "history", "action", "migration":
	default:
		source = "probe"
	}
	exhaustive := obs.ExhaustiveRoster && source == "roster"

	out := ScheduleObservationParams{
		MerchantID:         obs.MerchantID,
		PspID:              obs.PspID,
		Rail:               rail,
		RailSubscriptionID: id,
		Status:             status,
		RawStatus:          trimPtr(obs.RawStatus),
		RemoteCustomerRef:  trimPtr(obs.RemoteCustomerRef),
		RemotePlanID:       trimPtr(obs.RemotePlanID),
		RawAmount:          trimPtr(obs.RawAmount),
		PeriodStartsAt:     utcPtr(obs.PeriodStartsAt),
		NextBillingAt:      utcPtr(obs.NextBillingAt),
		LastBilledAt:       utcPtr(obs.LastBilledAt),
		StartedAt:          utcPtr(obs.StartedAt),
		CanceledAt:         utcPtr(obs.CanceledAt),
		EndReason:          validFactEndReason(obs.EndReason),
		ObservedAt:         obs.ObservedAt.UTC(),
		ObservationSource:  source,
		ExhaustiveRoster:   exhaustive,
	}
	if out.ObservedAt.IsZero() {
		out.ObservedAt = time.Now().UTC()
	}
	if obs.RemoteItemCount != nil && *obs.RemoteItemCount >= 0 {
		v := *obs.RemoteItemCount
		out.RemoteItemCount = &v
	}
	if obs.Currency != nil {
		c := strings.ToUpper(strings.TrimSpace(*obs.Currency))
		if obsCurrencyRe.MatchString(c) {
			out.Currency = &c
			if obs.Amount != nil && *obs.Amount >= 0 {
				v := *obs.Amount
				out.Amount = &v
			}
		}
	}
	daysOK := obs.IntervalDays != nil && *obs.IntervalDays > 0
	monthsOK := obs.IntervalMonths != nil && *obs.IntervalMonths > 0 && *obs.IntervalMonths <= 1200
	if daysOK && !monthsOK {
		v := *obs.IntervalDays
		out.IntervalDays = &v
	} else if monthsOK && !daysOK {
		v := *obs.IntervalMonths
		out.IntervalMonths = &v
	}
	return out, true
}

// ScheduleStateDigest returns the deterministic 32-byte SHA-256 digest of the
// canonical schedule state fields, matching the backfill digest in migration 0009.
func ScheduleStateDigest(obs ScheduleObservationParams) []byte {
	canonical := strings.Join([]string{
		obs.Status,
		derefStr(obs.RawStatus),
		derefStr(obs.RemoteCustomerRef),
		derefStr(obs.RemotePlanID),
		formatInt32Ptr(obs.RemoteItemCount),
		formatInt64Ptr(obs.Amount),
		derefStr(obs.RawAmount),
		derefStr(obs.Currency),
		formatInt32Ptr(obs.IntervalDays),
		formatInt32Ptr(obs.IntervalMonths),
		formatDigestTime(obs.PeriodStartsAt),
		formatDigestTime(obs.NextBillingAt),
		formatDigestTime(obs.LastBilledAt),
		formatDigestTime(obs.StartedAt),
		formatDigestTime(obs.CanceledAt),
		derefStr(obs.EndReason),
	}, "|")
	sum := sha256.Sum256([]byte(canonical))
	return sum[:]
}

// RecordScheduleObservation appends an immutable provider schedule observation
// with state-change deduplication so unchanged roster polls add zero rows.
func RecordScheduleObservation(ctx context.Context, q *gen.Queries, obs ScheduleObservationParams) error {
	_, err := AppendScheduleObservation(ctx, q, obs)
	return err
}

// AppendScheduleObservation returns the identity of the newly recorded observation.
// An unchanged or duplicate observation has no new identity.
func AppendScheduleObservation(ctx context.Context, q *gen.Queries, obs ScheduleObservationParams) (uuid.UUID, error) {
	if q == nil {
		return uuid.Nil, nil
	}
	norm, ok := NormalizeScheduleObservation(obs)
	if !ok {
		return uuid.Nil, nil
	}
	digest := ScheduleStateDigest(norm)
	latest, err := q.GetLatestProviderScheduleObservationDigest(ctx, gen.GetLatestProviderScheduleObservationDigestParams{
		MerchantID:         norm.MerchantID,
		PspID:              norm.PspID,
		Rail:               norm.Rail,
		RailSubscriptionID: norm.RailSubscriptionID,
	})
	if err == nil {
		if bytes.Equal(latest.StateDigest, digest) && (latest.ExhaustiveRoster == norm.ExhaustiveRoster || !norm.ExhaustiveRoster) {
			return uuid.Nil, nil
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("read latest schedule observation digest: %w", err)
	}
	id, err := q.AppendProviderScheduleObservation(ctx, gen.AppendProviderScheduleObservationParams{
		MerchantID:         norm.MerchantID,
		PspID:              norm.PspID,
		Rail:               norm.Rail,
		RailSubscriptionID: norm.RailSubscriptionID,
		Status:             norm.Status,
		RawStatus:          norm.RawStatus,
		RemoteCustomerRef:  norm.RemoteCustomerRef,
		RemotePlanID:       norm.RemotePlanID,
		RemoteItemCount:    norm.RemoteItemCount,
		Amount:             norm.Amount,
		RawAmount:          norm.RawAmount,
		Currency:           norm.Currency,
		IntervalDays:       norm.IntervalDays,
		IntervalMonths:     norm.IntervalMonths,
		PeriodStartsAt:     norm.PeriodStartsAt,
		NextBillingAt:      norm.NextBillingAt,
		LastBilledAt:       norm.LastBilledAt,
		StartedAt:          norm.StartedAt,
		CanceledAt:         norm.CanceledAt,
		EndReason:          norm.EndReason,
		ObservedAt:         norm.ObservedAt,
		ObservationSource:  norm.ObservationSource,
		ExhaustiveRoster:   norm.ExhaustiveRoster,
		StateDigest:        digest,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	return id, err
}

// NormalizeFactSource maps an arbitrary attribution origin to a CHECK-valid
// billing.subscription_facts.source value.
func NormalizeFactSource(origin, fallback string) string {
	s := strings.ToLower(strings.TrimSpace(origin))
	if isValidFactSource(s) {
		return s
	}
	switch s {
	case "operator", "merchant":
		return "admin"
	case "customer", "member":
		return "user"
	case "reconcile", "reconciliation":
		return "provider"
	}
	f := strings.ToLower(strings.TrimSpace(fallback))
	if isValidFactSource(f) {
		return f
	}
	return "system"
}

func isValidFactSource(s string) bool {
	switch s {
	case "checkout", "api", "user", "admin", "staff", "system", "import", "provider", "webhook", "roster", "probe", "history", "action":
		return true
	default:
		return false
	}
}

func isValidFactType(t string) bool {
	switch t {
	case FactOpeningAgreement,
		FactImportDeclared,
		FactProviderReadSettled,
		FactProviderTermsObserved,
		FactPlanChanged,
		FactScheduledChangeSet,
		FactScheduledChangeCanceled,
		FactScheduledChangeApplied,
		FactCancelRequested,
		FactResumeRequested,
		FactReinstateRequested,
		FactPaymentMethodUpdated,
		FactRecurringAgreementRestored,
		FactCardAdviceObserved,
		FactRenewalSkipped,
		FactCollectionResumed,
		FactRenewalReanchored,
		FactRenewalMissed,
		FactNMIPassOver,
		FactTakeoverCompleted,
		FactTerminalHoldRecorded,
		FactNoticeDisputed,
		FactScheduleBound,
		FactPruned:
		return true
	default:
		return false
	}
}

func validFactEndReason(r *string) *string {
	if r == nil {
		return nil
	}
	s := strings.ToLower(strings.TrimSpace(*r))
	switch models.EndReason(s) {
	case models.EndReasonUser,
		models.EndReasonMerchant,
		models.EndReasonDunningExhausted,
		models.EndReasonUnpaidCutoff,
		models.EndReasonProviderEnded,
		models.EndReasonChargeback,
		models.EndReasonRefund,
		models.EndReasonUpgrade,
		models.EndReasonAbandoned,
		models.EndReasonUnknown:
		return &s
	default:
		return nil
	}
}

func validCertaintyLeg(leg *string) *string {
	if leg == nil {
		return nil
	}
	s := strings.ToLower(strings.TrimSpace(*leg))
	switch s {
	case "provider_confirmed_dead",
		"non_retryable_decline",
		"dunning_exhausted",
		"resume_cutoff",
		"provider_paused":
		return &s
	default:
		return nil
	}
}

func clampDedupeKey(k string) string {
	if len(k) <= factDedupeMaxBytes {
		return k
	}
	sum := sha256.Sum256([]byte(k))
	suffix := ":" + hex.EncodeToString(sum[:16])
	prefixLen := factDedupeMaxBytes - len(suffix)
	return k[:prefixLen] + suffix
}

func marshalFactPayload(v any) ([]byte, error) {
	if v == nil {
		return []byte("{}"), nil
	}
	if raw, ok := v.([]byte); ok {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return []byte("{}"), nil
		}
		if trimmed[0] != '{' {
			return nil, errors.New("payload JSON must be an object")
		}
		return trimmed, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []byte("{}"), nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("payload JSON must be an object")
	}
	return trimmed, nil
}

type skipFactDualEmitKey struct{}

// withSkipFactDualEmit marks ctx so shadow-row projection writes skip
// redundant dual-emit fact insertion into billing.subscription_facts.
func withSkipFactDualEmit(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipFactDualEmitKey{}, true)
}

func shouldSkipFactDualEmit(ctx context.Context) bool {
	v, _ := ctx.Value(skipFactDualEmitKey{}).(bool)
	return v
}

// emitOpeningFacts appends the immutable opening facts for a newly inserted
// subscription row (used by Create and Materialize when the caller did not
// opt out via WithSkipFactDualEmit).
func emitOpeningFacts(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription, by Attribution, defaultOrigin string) error {
	if s == nil || shouldSkipFactDualEmit(ctx) {
		return nil
	}
	openSource := NormalizeFactSource(by.Origin, defaultOrigin)
	eff := firstTime(s.StartedAt, &s.CreatedAt)
	if err := AppendFact(ctx, q, FactParams{
		MerchantID:      s.MerchantID,
		SubscriptionID:  s.ID,
		FactType:        FactOpeningAgreement,
		EffectiveAt:     eff,
		ObservedAt:      s.CreatedAt,
		DedupeKey:       "create:" + s.ID.String(),
		Source:          openSource,
		Actor:           by.Actor,
		Executor:        by.Executor,
		OperationID:     by.OperationID,
		PriceID:         s.PriceID,
		ProductID:       &s.ProductID,
		PaymentMethodID: s.PaymentMethodID,
		Payload:         openingAgreementPayload(s),
	}); err != nil {
		return fmt.Errorf("append opening_agreement fact for %s: %w", s.ID, err)
	}
	if s.ProviderReadAt != nil {
		readAt := s.ProviderReadAt.UTC()
		if err := AppendFact(ctx, q, FactParams{
			MerchantID:     s.MerchantID,
			SubscriptionID: s.ID,
			FactType:       FactProviderReadSettled,
			EffectiveAt:    readAt,
			ObservedAt:     s.UpdatedAt,
			DedupeKey:      "provider_read:" + readAt.Format(time.RFC3339Nano),
			Source:         NormalizeFactSource(by.Origin, "provider"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			Payload: map[string]any{
				"read_at":    readAt,
				"started_at": utcPtr(s.StartedAt),
			},
		}); err != nil {
			return fmt.Errorf("append provider_read_settled fact for %s: %w", s.ID, err)
		}
	}
	if s.Status == string(models.StatusEnded) || s.CancelAtPeriodEnd {
		imm := isImmediateCancel(s)
		er := cancelEndReasonOrUnknown(s.EndReason)
		if err := AppendFact(ctx, q, FactParams{
			MerchantID:     s.MerchantID,
			SubscriptionID: s.ID,
			FactType:       FactCancelRequested,
			EffectiveAt:    firstTime(s.CanceledAt, s.EndedAt, &s.CreatedAt),
			ObservedAt:     s.CreatedAt,
			DedupeKey:      "create_cancel:" + s.ID.String(),
			Source:         openSource,
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			EndReason:      &er,
			Immediate:      &imm,
			Reason:         by.CancelReason,
			Payload:        cancelRequestPayload(s, er, imm, by.CancelReason),
		}); err != nil {
			return fmt.Errorf("append initial cancel_requested fact for %s: %w", s.ID, err)
		}
	}
	return nil
}

func emitImportDeclaredFact(ctx context.Context, q *gen.Queries, _, s *gen.BillingSubscription, _ time.Time, by Attribution) error {
	if s == nil {
		return nil
	}
	eff := firstTime(s.StartedAt, &s.CreatedAt)
	if err := AppendFact(ctx, q, FactParams{
		MerchantID:      s.MerchantID,
		SubscriptionID:  s.ID,
		FactType:        FactImportDeclared,
		EffectiveAt:     eff,
		ObservedAt:      s.UpdatedAt,
		DedupeKey:       "import:land:" + s.ID.String(),
		Source:          "import",
		Actor:           by.Actor,
		Executor:        by.Executor,
		OperationID:     by.OperationID,
		EndReason:       s.EndReason,
		PriceID:         s.PriceID,
		ProductID:       &s.ProductID,
		PaymentMethodID: s.PaymentMethodID,
		Payload:         importDeclaredPayload(s),
	}); err != nil {
		return fmt.Errorf("append import_declared fact for %s: %w", s.ID, err)
	}
	return nil
}

func emitMaterializedOpeningFacts(ctx context.Context, q *gen.Queries, _, s *gen.BillingSubscription, _ time.Time, by Attribution) error {
	return emitOpeningFacts(ctx, q, s, by, "provider")
}

func emitPrunedFact(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, occurredAt time.Time, by Attribution) error {
	if s == nil || s.DeletedAt == nil || (old != nil && old.DeletedAt != nil) {
		return nil
	}
	delAt := s.DeletedAt.UTC()
	if err := AppendFact(ctx, q, FactParams{
		MerchantID:     s.MerchantID,
		SubscriptionID: s.ID,
		FactType:       FactPruned,
		EffectiveAt:    delAt,
		ObservedAt:     occurredAt,
		DedupeKey:      fmt.Sprintf("pruned:%d", s.RowVersion),
		Source:         NormalizeFactSource(by.Origin, "system"),
		Actor:          by.Actor,
		Executor:       by.Executor,
		OperationID:    by.OperationID,
		Reason:         by.Decision,
		Payload: map[string]any{
			"deleted_at": delAt,
			"decision":   by.Decision,
		},
	}); err != nil {
		return fmt.Errorf("append pruned fact for %s: %w", s.ID, err)
	}
	return nil
}

func emitScheduleBoundFact(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, occurredAt time.Time, by Attribution) error {
	if s == nil {
		return nil
	}
	newRailSub := derefStr(s.RailSubscriptionID)
	if newRailSub == "" || (old != nil && derefStr(old.RailSubscriptionID) == newRailSub) {
		return nil
	}
	if err := AppendFact(ctx, q, FactParams{
		MerchantID:     s.MerchantID,
		SubscriptionID: s.ID,
		FactType:       FactScheduleBound,
		EffectiveAt:    occurredAt,
		ObservedAt:     occurredAt,
		DedupeKey:      fmt.Sprintf("schedule_bound:%s:%d", newRailSub, s.RowVersion),
		Source:         NormalizeFactSource(by.Origin, "provider"),
		Actor:          by.Actor,
		Executor:       by.Executor,
		OperationID:    by.OperationID,
		Payload: map[string]any{
			"rail_subscription_id": newRailSub,
			"psp_id":               s.PspID,
		},
	}); err != nil {
		return fmt.Errorf("append schedule_bound fact for %s: %w", s.ID, err)
	}
	return nil
}

func emitStartedAtFact(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, occurredAt time.Time, by Attribution) error {
	if s == nil || s.StartedAt == nil || (old != nil && sameTime(old.StartedAt, s.StartedAt)) {
		return nil
	}
	startedAt := s.StartedAt.UTC()
	if err := AppendFact(ctx, q, FactParams{
		MerchantID:     s.MerchantID,
		SubscriptionID: s.ID,
		FactType:       FactProviderReadSettled,
		EffectiveAt:    startedAt,
		ObservedAt:     occurredAt,
		DedupeKey:      fmt.Sprintf("started_at:%s:%d", startedAt.Format(time.RFC3339Nano), s.RowVersion),
		Source:         NormalizeFactSource(by.Origin, "provider"),
		Actor:          by.Actor,
		Executor:       by.Executor,
		OperationID:    by.OperationID,
		Payload: map[string]any{
			"started_at": startedAt,
			"start_only": true,
		},
	}); err != nil {
		return fmt.Errorf("append started_at provider_read_settled fact for %s: %w", s.ID, err)
	}
	return nil
}

func emitPriceBackfillFact(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, occurredAt time.Time, by Attribution) error {
	if s == nil || s.PriceID == nil {
		return nil
	}
	if old != nil && sameID(old.PriceID, s.PriceID) && sameInt(old.Quantity, s.Quantity) && old.ProductID == s.ProductID {
		return nil
	}
	if err := AppendFact(ctx, q, FactParams{
		MerchantID:     s.MerchantID,
		SubscriptionID: s.ID,
		FactType:       FactPlanChanged,
		EffectiveAt:    occurredAt,
		ObservedAt:     occurredAt,
		DedupeKey:      fmt.Sprintf("plan_change:%d", s.RowVersion),
		Source:         NormalizeFactSource(by.Origin, "system"),
		Actor:          by.Actor,
		Executor:       by.Executor,
		OperationID:    by.OperationID,
		PriceID:        s.PriceID,
		ProductID:      &s.ProductID,
		Payload: map[string]any{
			"price_id":                         s.PriceID,
			"product_id":                       s.ProductID,
			"quantity":                         s.Quantity,
			"calendar_anchor_at":               utcPtr(s.CalendarAnchorAt),
			"access_duration_hours_snapshot":   s.AccessDurationHoursSnapshot,
			"provider_access_default_snapshot": s.ProviderAccessDefaultSnapshot,
			"period_start":                     utcPtr(s.CurrentPeriodStartsAt),
			"period_end":                       utcPtr(s.CurrentPeriodEndsAt),
		},
	}); err != nil {
		return fmt.Errorf("append plan_changed fact for %s: %w", s.ID, err)
	}
	return nil
}

func emitPaymentMethodUpdatedFact(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, occurredAt time.Time, by Attribution) error {
	if s == nil {
		return nil
	}
	if old != nil && sameID(old.PaymentMethodID, s.PaymentMethodID) {
		return nil
	}
	payload := map[string]any{
		"payment_method_id": s.PaymentMethodID,
		"replaced":          false,
	}
	if s.PaymentMethodID == nil {
		payload["clear"] = true
	}
	if err := AppendFact(ctx, q, FactParams{
		MerchantID:      s.MerchantID,
		SubscriptionID:  s.ID,
		FactType:        FactPaymentMethodUpdated,
		EffectiveAt:     occurredAt,
		ObservedAt:      occurredAt,
		DedupeKey:       fmt.Sprintf("pm:%d:%s", s.RowVersion, by.Decision),
		Source:          NormalizeFactSource(by.Origin, "system"),
		Actor:           by.Actor,
		Executor:        by.Executor,
		OperationID:     by.OperationID,
		PaymentMethodID: s.PaymentMethodID,
		Payload:         payload,
	}); err != nil {
		return fmt.Errorf("append payment_method_updated fact for %s: %w", s.ID, err)
	}
	return nil
}

func openingAgreementPayload(s *gen.BillingSubscription) map[string]any {
	return map[string]any{
		"collection_policy":                s.CollectionPolicy,
		"rail":                             s.Rail,
		"rail_subscription_id":             s.RailSubscriptionID,
		"price_id":                         s.PriceID,
		"product_id":                       s.ProductID,
		"quantity":                         s.Quantity,
		"started_at":                       utcPtr(s.StartedAt),
		"current_period_starts_at":         utcPtr(s.CurrentPeriodStartsAt),
		"current_period_ends_at":           utcPtr(s.CurrentPeriodEndsAt),
		"calendar_anchor_at":               utcPtr(s.CalendarAnchorAt),
		"access_duration_hours_snapshot":   s.AccessDurationHoursSnapshot,
		"provider_access_default_snapshot": s.ProviderAccessDefaultSnapshot,
		"payment_method_id":                s.PaymentMethodID,
		"provider_read_at":                 utcPtr(s.ProviderReadAt),
		"awaiting_method":                  s.Status == string(models.StatusPastDue),
	}
}

func importDeclaredPayload(s *gen.BillingSubscription) map[string]any {
	return map[string]any{
		"collection_policy":                s.CollectionPolicy,
		"rail":                             s.Rail,
		"rail_subscription_id":             s.RailSubscriptionID,
		"price_id":                         s.PriceID,
		"product_id":                       s.ProductID,
		"access_duration_hours_snapshot":   s.AccessDurationHoursSnapshot,
		"provider_access_default_snapshot": s.ProviderAccessDefaultSnapshot,
		"status":                           s.Status,
		"started_at":                       utcPtr(s.StartedAt),
		"current_period_starts_at":         utcPtr(s.CurrentPeriodStartsAt),
		"current_period_ends_at":           utcPtr(s.CurrentPeriodEndsAt),
		"canceled_at":                      utcPtr(s.CanceledAt),
		"ended_at":                         utcPtr(s.EndedAt),
		"end_reason":                       s.EndReason,
		"cancel_at_period_end":             s.CancelAtPeriodEnd,
	}
}

func cancelRequestPayload(s *gen.BillingSubscription, endReason string, immediate bool, cancelReason string) map[string]any {
	m := map[string]any{
		"reason":               endReason,
		"immediate":            immediate,
		"ended_at":             utcPtr(s.EndedAt),
		"canceled_at":          utcPtr(s.CanceledAt),
		"cancel_at_period_end": s.CancelAtPeriodEnd,
	}
	if cancelReason != "" {
		m["cancel_reason"] = cancelReason
	}
	if s.CurrentPeriodEndsAt != nil {
		m["provider_paid_through"] = s.CurrentPeriodEndsAt.UTC()
	}
	return m
}

func cancelEndReasonOrUnknown(r *string) string {
	if v := validFactEndReason(r); v != nil {
		return *v
	}
	return string(models.EndReasonUnknown)
}

func isImmediateCancel(s *gen.BillingSubscription) bool {
	if s.CancelAtPeriodEnd {
		return false
	}
	if s.EndReason != nil && *s.EndReason == string(models.EndReasonChargeback) {
		return true
	}
	if s.Status != string(models.StatusEnded) {
		return false
	}
	if s.EndedAt != nil && s.CurrentPeriodEndsAt != nil && s.EndedAt.Before(*s.CurrentPeriodEndsAt) {
		return true
	}
	return false
}

func firstTime(ts ...*time.Time) time.Time {
	for _, t := range ts {
		if t != nil && !t.IsZero() {
			return t.UTC()
		}
	}
	return time.Now().UTC()
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func trimPtr(s *string) *string {
	if s == nil {
		return nil
	}
	v := strings.TrimSpace(*s)
	if v == "" {
		return nil
	}
	return &v
}

func nonNilUUIDPtr(id *uuid.UUID) *uuid.UUID {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	v := *id
	return &v
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func formatInt32Ptr(v *int32) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(int64(*v), 10)
}

func formatInt64Ptr(v *int64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(*v, 10)
}

func formatDigestTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Truncate(time.Microsecond).Format(digestTimeLayout)
}
