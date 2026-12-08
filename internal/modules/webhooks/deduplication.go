package webhooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/idempotency"
)

const (
	// WebhookClaimLease is how long a silent delivery keeps its claim; the
	// owner renews it while the handler runs. WebhookClaimTTL bounds the
	// claim row; webhook_events keeps the applied fact for WebhookEventRetention.
	WebhookClaimLease     = 2 * time.Minute
	WebhookClaimTTL       = 24 * time.Hour
	WebhookEventRetention = 90 * 24 * time.Hour

	webhookDuplicateWait    = 10 * time.Second
	webhookDuplicatePoll    = 500 * time.Millisecond
	webhookDuplicatePollMax = 2 * time.Second
)

// DeduplicationService dedups webhook deliveries across replicas. A delivery
// is claimed in billing.idempotency_keys, so exactly one replica processes an
// event at a time. The applied fact is billing.webhook_events, written with
// the handler's effects where it can be.
type DeduplicationService struct {
	claims *idempotency.Store
	db     *db.DB
	Log    *slog.Logger
}

// NonRetryableWebhookError marks a processing failure as terminal.
// ProcessWebhook will mark idempotency as success and stop retries for this error.
type NonRetryableWebhookError struct {
	Err error
}

func (e *NonRetryableWebhookError) Error() string {
	if e == nil || e.Err == nil {
		return "non-retryable webhook error"
	}
	return e.Err.Error()
}

func (e *NonRetryableWebhookError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// MarkWebhookErrorNonRetryable wraps err so ProcessWebhook treats it as terminal.
func MarkWebhookErrorNonRetryable(err error) error {
	if err == nil {
		return nil
	}
	var existing *NonRetryableWebhookError
	if errors.As(err, &existing) {
		return err
	}
	return &NonRetryableWebhookError{Err: err}
}

func IsWebhookErrorNonRetryable(err error) bool {
	var nonRetryable *NonRetryableWebhookError
	return errors.As(err, &nonRetryable)
}

// WebhookRefusal is a deliberate, permanent refusal of a well-formed event.
// Ingress acknowledges it (redelivery cannot change the answer) and reports
// Code, so the refusal is never mistaken for acceptance.
type WebhookRefusal struct {
	Code string
	Err  error
}

func (e *WebhookRefusal) Error() string { return e.Code + ": " + e.Err.Error() }

func (e *WebhookRefusal) Unwrap() error { return e.Err }

// WebhookRefusalCode returns the refusal code carried by err, or "".
func WebhookRefusalCode(err error) string {
	var refusal *WebhookRefusal
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return ""
}

// NewDeduplicationService requires the claim store and the database holding
// webhook_events.
func NewDeduplicationService(logger *slog.Logger, claims *idempotency.Store, database *db.DB) (*DeduplicationService, error) {
	if claims == nil || database == nil {
		return nil, fmt.Errorf("webhook dedup requires the idempotency store and the database")
	}
	return &DeduplicationService{claims: claims, db: database, Log: logger}, nil
}

// dedupMarkCtxKey carries the in-flight event's truth-row identity so handlers
// can commit the mark atomically with their effects (MarkWebhookProcessedInTx).
type dedupMarkCtxKey struct{}

// dedupMark identifies the Postgres truth row for an in-flight webhook: the
// event of one source, a PSP or a custodian.
type dedupMark struct {
	merchantID  billing.MerchantID
	pspID       *uuid.UUID
	custodianID *uuid.UUID
	op          string
	eventID     string
}

func (m *dedupMark) params() gen.MarkWebhookEventCompletedParams {
	return gen.MarkWebhookEventCompletedParams{
		MerchantID:  m.merchantID.UUID(),
		PspID:       m.pspID,
		CardVaultID: m.custodianID,
		Op:          m.op,
		EventID:     m.eventID,
	}
}

// ErrWebhookSourceUnresolved refuses an event whose PSP or custodian the
// webhook plane did not pin: its event id has no namespace to dedupe in.
var ErrWebhookSourceUnresolved = errors.New("webhook event source unresolved")

// newDedupMark resolves the truth-row identity, or nil when no merchant is on
// ctx: the truth row is per merchant and source.
func (s *DeduplicationService) newDedupMark(ctx context.Context, op, eventID string) (*dedupMark, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, nil
	}
	m := &dedupMark{merchantID: mid, op: op, eventID: eventID}
	if id := db.PSPIDFromContext(ctx); id != uuid.Nil {
		m.pspID = &id
	} else if id := db.CustodianIDFromContext(ctx); id != uuid.Nil {
		m.custodianID = &id
	} else {
		return nil, ErrWebhookSourceUnresolved
	}
	return m, nil
}

// markCompleted reports whether the truth row exists (merchant-scoped via MerchantTx).
func (s *DeduplicationService) markCompleted(ctx context.Context, m *dedupMark) (bool, error) {
	var done bool
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var qerr error
		done, qerr = gen.New(tx).WebhookEventCompleted(ctx, gen.WebhookEventCompletedParams{
			MerchantID:  m.merchantID.UUID(),
			PspID:       m.pspID,
			CardVaultID: m.custodianID,
			Op:          m.op,
			EventID:     m.eventID,
		})
		return qerr
	})
	return done, err
}

// writeMark records the truth row. Idempotent (ON CONFLICT DO NOTHING): the
// write-after path and the verify-after-in-tx path are the same statement.
func (s *DeduplicationService) writeMark(ctx context.Context, m *dedupMark) error {
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := gen.New(tx).MarkWebhookEventCompleted(ctx, m.params())
		return err
	})
}

// ErrWebhookAlreadyApplied rolls back a handler transaction whose event is
// already marked applied: that delivery's effects committed elsewhere.
var ErrWebhookAlreadyApplied = errors.New("webhook event already applied")

// MarkWebhookProcessedInTx writes the applied mark in the handler's own effect
// tx, so mark and effects commit (or roll back) together. When the mark
// already exists the tx must roll back (ErrWebhookAlreadyApplied). No-op
// without a dedup mark in flight; ProcessWebhook still writes the mark after
// the handler, so this is an atomicity upgrade, never a requirement.
func MarkWebhookProcessedInTx(ctx context.Context, tx pgx.Tx) error {
	m, _ := ctx.Value(dedupMarkCtxKey{}).(*dedupMark)
	if m == nil {
		return nil
	}
	inserted, err := gen.New(tx).MarkWebhookEventCompleted(ctx, m.params())
	if err != nil {
		return fmt.Errorf("mark webhook processed in tx: %w", err)
	}
	if inserted == 0 {
		return ErrWebhookAlreadyApplied
	}
	return nil
}

// ProcessWebhook handles webhook deduplication and processing coordination.
// source is who sent the event (a rail, or a custodian emitting its own
// instrument events); the dedup namespace is per source.
func (s *DeduplicationService) ProcessWebhook(ctx context.Context, eventID, eventType string, source models.EventSource, processingFunc func(ctx context.Context) error) error {
	trimmedEventID := strings.TrimSpace(eventID)
	op := fmt.Sprintf("webhook.%s.%s", source, eventType)
	// Provider event IDs are account-local, including retries after archive:
	// the claim key carries the authenticated source; the truth row has it as
	// columns.
	claimOp := op
	if pspID := db.PSPIDFromContext(ctx); pspID != uuid.Nil {
		claimOp += ".psp." + pspID.String()
	} else if custodianID := db.CustodianIDFromContext(ctx); custodianID != uuid.Nil {
		claimOp += ".custodian." + custodianID.String()
	}

	if trimmedEventID == "" {
		return s.run(ctx, nil, nil, processingFunc)
	}
	fields := []any{"eventID", trimmedEventID, "eventType", eventType, "source", source}
	mark, err := s.newDedupMark(ctx, op, trimmedEventID)
	if err != nil {
		return err
	}
	if mark == nil {
		s.Log.With(fields...).WarnContext(ctx, "no merchant on context: processing webhook without dedupe protection")
		return s.run(ctx, nil, nil, processingFunc)
	}
	claim, rec, err := s.claim(ctx, claimOp, trimmedEventID)
	if err != nil {
		return err
	}
	if claim == nil {
		if rec.Status == idempotency.StatusSucceeded {
			s.Log.With(fields...).InfoContext(ctx, "Webhook already processed successfully, skipping")
			return nil
		}
		s.Log.With(fields...).InfoContext(ctx, "Webhook already in progress, skipping concurrent duplicate")
		return fmt.Errorf("webhook already in progress")
	}
	if claim.Reclaimed {
		s.Log.With(fields...).WarnContext(ctx, "Reclaimed webhook after a failed or abandoned delivery")
	}
	// The claim says who processes; webhook_events says whether it was applied
	// (a crash after the effects committed, or an earlier claim collected).
	done, err := s.markCompleted(ctx, mark)
	if err != nil {
		s.release(ctx, claim, fields, err)
		return fmt.Errorf("failed to check webhook dedup truth: %w", err)
	}
	if done {
		s.complete(ctx, claim, fields)
		s.Log.With(fields...).InfoContext(ctx, "Webhook already processed (postgres truth), skipping")
		return nil
	}
	return s.run(ctx, claim, mark, processingFunc)
}

// claim claims the delivery. A duplicate that arrives while another replica
// processes the event waits for that outcome, briefly: the provider treats
// any 2xx as delivered, so answering before the owner succeeds could lose the
// event, and answering 5xx would only schedule a needless redelivery. While it
// waits it holds no connection and polls on short-lived ones with backoff,
// never the lease-renewal pool; it
// claims again only once the owner's claim is settled or lapsed.
func (s *DeduplicationService) claim(ctx context.Context, op, eventID string) (*idempotency.Claim, *idempotency.Record, error) {
	deadline := time.NewTimer(webhookDuplicateWait)
	defer deadline.Stop()
	poll := webhookDuplicatePoll
	for {
		claim, rec, err := s.claims.Begin(ctx, op, eventID)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to claim webhook: %w", err)
		}
		if claim != nil || rec.Status != idempotency.StatusProcessing {
			return claim, rec, nil
		}
		for rec != nil && rec.Status == idempotency.StatusProcessing && rec.Leased {
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-deadline.C:
				return nil, rec, nil
			case <-time.After(poll):
			}
			poll = min(2*poll, webhookDuplicatePollMax)
			if rec, err = s.claims.Watch(ctx, op, eventID); err != nil {
				return nil, nil, fmt.Errorf("failed to watch webhook claim: %w", err)
			}
		}
	}
}

// run executes the handler under an owned claim (nil = no dedupe) and records
// the outcome: applied or non-retryable -> truth mark + completed claim;
// retryable -> released claim, so the provider's redelivery runs it again.
// Every transaction the handler commits first proves the claim is still held
// (a commit guard), so an owner whose claim lapsed can never commit effects.
func (s *DeduplicationService) run(ctx context.Context, claim *idempotency.Claim, mark *dedupMark, processingFunc func(ctx context.Context) error) error {
	fields := []any{}
	if mark != nil {
		fields = []any{"op", mark.op, "eventID", mark.eventID}
		ctx = context.WithValue(ctx, dedupMarkCtxKey{}, mark)
	}
	work, stop := ctx, func() {}
	if claim != nil {
		work, stop = claim.Hold(ctx)
		work = db.WithCommitGuard(work, claim.InTx)
	}
	defer stop()
	lost := func(err error) bool {
		return errors.Is(err, idempotency.ErrClaimLost) || errors.Is(context.Cause(work), idempotency.ErrClaimLost)
	}
	processingErr := processingFunc(work)
	switch {
	case processingErr != nil && errors.Is(processingErr, ErrWebhookAlreadyApplied):
		stop()
		if claim != nil {
			s.complete(ctx, claim, fields)
		}
		s.Log.With(fields...).InfoContext(ctx, "Webhook already applied by another delivery")
		return nil
	case processingErr != nil && lost(processingErr):
		s.Log.With(fields...).WarnContext(ctx, "Webhook claim lost mid-processing; the new owner applies it", logx.Err(processingErr))
		return fmt.Errorf("webhook processing abandoned: %w", idempotency.ErrClaimLost)
	case processingErr != nil && !IsWebhookErrorNonRetryable(processingErr):
		stop()
		s.Log.With(fields...).ErrorContext(ctx, "Webhook processing failed", logx.Err(processingErr))
		if claim != nil {
			s.release(ctx, claim, fields, processingErr)
		}
		return fmt.Errorf("webhook processing failed: %w", processingErr)
	}
	// TRUTH: verify-or-write the mark, still under the claim. A no-op when the
	// handler committed it with its effects. Failure is retryable: replay-safe
	// handlers make the redelivered effects converge.
	if mark != nil {
		if err := s.writeMark(work, mark); err != nil {
			stop()
			if lost(err) {
				return fmt.Errorf("webhook processing abandoned: %w", idempotency.ErrClaimLost)
			}
			if claim != nil {
				s.release(ctx, claim, fields, err)
			}
			return fmt.Errorf("failed to record webhook dedup mark: %w", err)
		}
	}
	stop()
	if claim != nil {
		s.complete(ctx, claim, fields)
	}
	if processingErr != nil {
		s.Log.With(fields...).WarnContext(ctx, "Webhook failed with non-retryable error; marked complete to avoid futile retries", logx.Err(processingErr))
		// A refusal is done too, and answered with its code.
		if WebhookRefusalCode(processingErr) != "" {
			return processingErr
		}
		return nil
	}
	s.Log.With(fields...).DebugContext(ctx, "Webhook processed successfully")
	return nil
}

func (s *DeduplicationService) complete(ctx context.Context, claim *idempotency.Claim, fields []any) {
	if err := claim.Complete(ctx, nil); err != nil {
		s.Log.With(fields...).WarnContext(ctx, "webhook claim not completed (webhook_events holds the applied fact)", logx.Err(err))
	}
}

func (s *DeduplicationService) release(ctx context.Context, claim *idempotency.Claim, fields []any, cause error) {
	if err := claim.Fail(ctx, cause); err != nil {
		s.Log.With(fields...).WarnContext(ctx, "webhook claim not released; it lapses with its lease", logx.Err(err))
	}
}
