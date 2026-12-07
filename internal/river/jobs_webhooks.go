package riverjobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/webhookendpoints"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/httpx"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	webhookDispatchBatchSize    = 200
	webhookDeliverHTTPTimeout   = 15 * time.Second
	webhookDeliverMaxBodyRead   = 64 << 10
	webhookDeliverMaxExcerptLen = 1024
	webhookDeliverMaxErrorLen   = 500
)

// webhookDeliverBackoff schedules exponential retries for non-test deliveries
// across jobargs.WebhookDeliverMaxAttempts (8) total attempts (~17.5h span).
var webhookDeliverBackoff = []time.Duration{
	15 * time.Second,
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	1 * time.Hour,
	4 * time.Hour,
	12 * time.Hour,
}

func webhookDeliverRetryDelay(attempt int) time.Duration {
	if attempt <= 0 {
		return webhookDeliverBackoff[0]
	}
	idx := attempt - 1
	if idx >= len(webhookDeliverBackoff) {
		idx = len(webhookDeliverBackoff) - 1
	}
	return webhookDeliverBackoff[idx]
}

// NewWebhookHTTPClient builds the outbound webhook HTTP client: a 15-second
// timeout, SSRF-guarded post-DNS by config.EndpointPolicy (no proxy), and no
// redirects.
func NewWebhookHTTPClient() *http.Client {
	c := config.EndpointPolicy.Client(webhookDeliverHTTPTimeout)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// WebhookSecretReader reads the currently valid Standard Webhooks signing
// secrets (active plus non-expired previous secret during rotation) for an
// endpoint.
type WebhookSecretReader interface {
	ActiveSecrets(ctx context.Context, merchantID billing.MerchantID, id billing.WebhookEndpointID, now time.Time) ([]string, error)
}

// WebhookDispatchWorker reads committed host events past each enabled webhook
// endpoint's cursor, creates durable webhook_deliveries rows, enqueues
// openrails.webhook_deliver jobs in the same transaction, and advances each
// endpoint's cursor.
type WebhookDispatchWorker struct {
	WorkerDefaults[jobargs.WebhookDispatchArgs]
	DB    *db.DB
	Clock clockwork.Clock
	Log   *slog.Logger
}

func (w *WebhookDispatchWorker) Work(ctx context.Context, job *river.Job[jobargs.WebhookDispatchArgs]) error {
	if w.DB == nil {
		return river.JobCancel(errors.New("webhook dispatch worker is not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil {
		return river.JobCancel(errors.New("webhook dispatch: merchant_id is required"))
	}

	mid := billing.MerchantID(job.Args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	now := timeutil.FirstClock(w.Clock).Now().UTC()

	var endpointIDs []uuid.UUID
	var hasStream bool
	err := w.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := w.DB.Gen(ctx)
		stream, err := q.GetEventLogStream(ctx, mid.UUID())
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		hasStream = true
		endpointIDs, err = q.ListPendingWebhookDispatchEndpoints(ctx, gen.ListPendingWebhookDispatchEndpointsParams{
			MerchantID:     mid.UUID(),
			StreamPosition: stream.Position,
		})
		return err
	})
	if err != nil {
		return err
	}
	if !hasStream {
		return nil
	}

	moreRemain := false
	for _, epID := range endpointIDs {
		more, err := w.dispatchEndpoint(ctx, mid, epID, now)
		if err != nil {
			return err
		}
		if more {
			moreRemain = true
		}
	}

	// Complete the job under the event log stream lock so any host event
	// committed while this dispatch ran triggers a coalesced follow-up job.
	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.LockEventLogStream(ctx, mid.UUID()); err != nil {
			return err
		}
		stream, err := q.GetEventLogStream(ctx, mid.UUID())
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		needFollowUp := moreRemain
		if !needFollowUp && err == nil {
			needFollowUp, err = q.HasPendingWebhookDispatchEndpoints(ctx, gen.HasPendingWebhookDispatchEndpointsParams{
				MerchantID:     mid.UUID(),
				StreamPosition: stream.Position,
			})
			if err != nil {
				return err
			}
		}
		if job.JobRow != nil && job.ID != 0 {
			if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, db.RiverTx(tx), job); err != nil {
				return err
			}
		}
		if !needFollowUp {
			return nil
		}
		_, err = w.DB.InsertRiverJobTx(ctx, tx, jobargs.WebhookDispatchArgs{MerchantID: mid.UUID()}, nil)
		if errors.Is(err, db.ErrNoRiverProducer) {
			return nil
		}
		return err
	})
}

func (w *WebhookDispatchWorker) dispatchEndpoint(ctx context.Context, mid billing.MerchantID, endpointID uuid.UUID, now time.Time) (bool, error) {
	moreRemain := false
	err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		ep, err := q.LockWebhookEndpoint(ctx, gen.LockWebhookEndpointParams{
			MerchantID: mid.UUID(),
			ID:         endpointID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if ep.Status != string(billing.WebhookEndpointStatusEnabled) {
			return nil
		}

		stream, err := q.GetEventLogStream(ctx, mid.UUID())
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if ep.CursorPosition >= stream.Position {
			return nil
		}

		rows, err := q.ListHostEventsForWebhookDispatch(ctx, gen.ListHostEventsForWebhookDispatchParams{
			MerchantID:      mid.UUID(),
			AfterPosition:   ep.CursorPosition,
			ThroughPosition: stream.Position,
			RowLimit:        webhookDispatchBatchSize,
		})
		if err != nil {
			return err
		}

		for _, ev := range rows {
			if !matchesWebhookEventType(ep.EventTypes, ev.EventType) {
				continue
			}
			deliveryID, err := uuid.NewV7()
			if err != nil {
				return fmt.Errorf("webhook dispatch: generate delivery id: %w", err)
			}
			inserted, err := q.InsertWebhookDeliveryIfAbsent(ctx, gen.InsertWebhookDeliveryIfAbsentParams{
				MerchantID: mid.UUID(),
				ID:         deliveryID,
				EndpointID: ep.ID,
				EventID:    ev.ID,
				EventType:  ev.EventType,
				CreatedAt:  now,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			_, err = w.DB.InsertRiverJobTx(ctx, tx, jobargs.WebhookDeliverArgs{
				MerchantID: mid.UUID(),
				DeliveryID: inserted.ID,
			}, nil)
			if err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
				return err
			}
		}

		newCursor := stream.Position
		if len(rows) == webhookDispatchBatchSize {
			newCursor = rows[len(rows)-1].Position
			moreRemain = true
		}
		if newCursor > ep.CursorPosition {
			if err := q.AdvanceWebhookEndpointCursor(ctx, gen.AdvanceWebhookEndpointCursorParams{
				MerchantID:     mid.UUID(),
				ID:             ep.ID,
				CursorPosition: newCursor,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return moreRemain, err
}

func matchesWebhookEventType(subscribed []string, eventType string) bool {
	for _, s := range subscribed {
		if s == "*" || s == eventType {
			return true
		}
	}
	return false
}

// WebhookDeliverWorker performs durable Standard Webhooks HTTP delivery for a
// single billing.webhook_deliveries record.
type WebhookDeliverWorker struct {
	WorkerDefaults[jobargs.WebhookDeliverArgs]
	DB        *db.DB
	Endpoints WebhookSecretReader
	Client    *http.Client
	Clock     clockwork.Clock
	Log       *slog.Logger
}

func (WebhookDeliverWorker) NextRetry(job *river.Job[jobargs.WebhookDeliverArgs]) time.Time {
	return time.Now().Add(webhookDeliverRetryDelay(job.Attempt)) //openrails:clock River schedules on its own wall clock
}

type webhookTestPayload struct {
	ID        string                 `json:"id"`
	Type      string                 `json:"type"`
	CreatedAt string                 `json:"created_at"`
	Data      webhookTestPayloadData `json:"data"`
}

type webhookTestPayloadData struct {
	EndpointID string `json:"endpoint_id"`
}

func (w *WebhookDeliverWorker) Work(ctx context.Context, job *river.Job[jobargs.WebhookDeliverArgs]) error {
	if w.DB == nil || w.Endpoints == nil {
		return river.JobCancel(errors.New("webhook deliver worker is not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.DeliveryID == uuid.Nil {
		return river.JobCancel(errors.New("webhook deliver: merchant_id and delivery_id are required"))
	}

	mid := billing.MerchantID(job.Args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	now := timeutil.FirstClock(w.Clock).Now().UTC()
	logger := logx.Or(w.Log)

	var delivery gen.BillingWebhookDelivery
	var endpoint gen.BillingWebhookEndpoint
	var deliveryFound, endpointFound, readOnly bool
	if err := w.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := w.DB.Gen(ctx)
		var err error
		delivery, err = q.GetWebhookDelivery(ctx, gen.GetWebhookDeliveryParams{
			MerchantID: mid.UUID(),
			ID:         job.Args.DeliveryID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		deliveryFound = true

		endpoint, err = q.GetWebhookEndpointAny(ctx, gen.GetWebhookEndpointAnyParams{
			MerchantID: mid.UUID(),
			ID:         delivery.EndpointID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		endpointFound = true

		readOnly, err = readOnlyWrites(ctx, q, mid.UUID())
		return err
	}); err != nil {
		return err
	}

	if !deliveryFound || delivery.Status != string(billing.WebhookDeliveryStatusPending) {
		return nil
	}
	if !endpointFound || endpoint.DeletedAt != nil {
		return w.markSkipped(ctx, mid, delivery.ID, "endpoint_deleted")
	}
	if endpoint.Status != string(billing.WebhookEndpointStatusEnabled) {
		return w.markSkipped(ctx, mid, delivery.ID, "endpoint_disabled")
	}
	if readOnly {
		return river.JobSnooze(eventnotice.Hold)
	}

	body, skipReason, err := w.buildPayload(ctx, mid, delivery, endpoint)
	if err != nil {
		return w.handlePreHTTPError(ctx, mid, delivery.ID, job, err, "payload_unavailable")
	}
	if skipReason != "" {
		return w.markSkipped(ctx, mid, delivery.ID, skipReason)
	}

	secrets, err := w.Endpoints.ActiveSecrets(ctx, mid, billing.WebhookEndpointID(endpoint.ID), now)
	if errors.Is(err, webhookendpoints.ErrNotFound) {
		return w.markSkipped(ctx, mid, delivery.ID, "endpoint_deleted")
	}
	if errors.Is(err, webhookendpoints.ErrReadOnly) {
		if markErr := w.markSkipped(ctx, mid, delivery.ID, "signing_secret_unavailable"); markErr != nil {
			return markErr
		}
		return river.JobCancel(err)
	}
	if err != nil {
		return w.handlePreHTTPError(ctx, mid, delivery.ID, job, err, "signing_secret_unavailable")
	}
	if len(secrets) == 0 {
		return w.markSkipped(ctx, mid, delivery.ID, "signing_secret_missing")
	}

	targetURL, urlErr := webhookendpoints.ValidateURL(endpoint.Url)
	if urlErr != nil {
		detail := "destination address is not allowed"
		var ae *apperr.Error
		if errors.As(urlErr, &ae) && ae.Message != "" {
			detail = ae.Message
		}
		return w.recordFailure(ctx, mid, delivery, endpoint.ID, now, job, nil, detail, nil, true, fmt.Errorf("webhook deliver: %s", detail))
	}

	msgID := delivery.EventID
	sig := billing.SignStandardWebhook(msgID, now, body, secrets...)
	if sig == "" {
		return w.markSkipped(ctx, mid, delivery.ID, "signing_secret_invalid")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		detail := httpx.FailureDetail(err)
		return w.recordFailure(ctx, mid, delivery, endpoint.ID, now, job, nil, detail, nil, true, fmt.Errorf("webhook deliver: %s", detail))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", msgID)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
	req.Header.Set("webhook-signature", sig)

	client := w.Client
	if client == nil {
		client = NewWebhookHTTPClient()
	}

	res, doErr := client.Do(req)
	if doErr != nil {
		detail := httpx.FailureDetail(doErr)
		ssrfBlocked := errors.Is(doErr, httpx.ErrBlockedAddress) || errors.Is(doErr, httpx.ErrUnsupportedScheme)
		logger.WarnContext(ctx, "webhook deliver: outbound HTTP request failed",
			logx.Err(doErr),
			"merchant_id", mid.String(),
			"endpoint_id", billing.WebhookEndpointID(endpoint.ID).String(),
			"delivery_id", billing.WebhookDeliveryID(delivery.ID).String(),
		)
		return w.recordFailure(ctx, mid, delivery, endpoint.ID, now, job, nil, detail, nil, ssrfBlocked, fmt.Errorf("webhook deliver: %s", detail))
	}
	defer res.Body.Close()

	rawBody, _ := io.ReadAll(io.LimitReader(res.Body, webhookDeliverMaxBodyRead))
	excerpt := sanitizeResponseExcerpt(rawBody, webhookDeliverMaxExcerptLen)

	var statusCodePtr *int32
	if res.StatusCode >= 100 && res.StatusCode <= 599 {
		sc := int32(res.StatusCode)
		statusCodePtr = &sc
	}

	if res.StatusCode >= 200 && res.StatusCode <= 299 && statusCodePtr != nil {
		statusCode := *statusCodePtr
		return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			rows, err := q.MarkWebhookDeliverySucceeded(ctx, gen.MarkWebhookDeliverySucceededParams{
				MerchantID:          mid.UUID(),
				ID:                  delivery.ID,
				LastStatusCode:      statusCode,
				LastResponseExcerpt: excerpt,
				AttemptedAt:         now,
			})
			if err != nil || rows == 0 {
				return err
			}
			return q.RecordWebhookEndpointDeliverySuccess(ctx, gen.RecordWebhookEndpointDeliverySuccessParams{
				MerchantID:  mid.UUID(),
				ID:          endpoint.ID,
				DeliveredAt: now,
			})
		})
	}

	detail := fmt.Sprintf("HTTP %d", res.StatusCode)
	terminal := webhookStatusTerminal(res.StatusCode)
	return w.recordFailure(ctx, mid, delivery, endpoint.ID, now, job, statusCodePtr, detail, excerpt, terminal, fmt.Errorf("webhook deliver: destination answered HTTP %d", res.StatusCode))
}

// webhookStatusTerminal reports HTTP response codes that permanently reject a
// webhook delivery without retrying (410 Gone). Other 4xx statuses retain
// documented retry behavior.
func webhookStatusTerminal(statusCode int) bool {
	return statusCode == http.StatusGone
}

func (w *WebhookDeliverWorker) buildPayload(
	ctx context.Context,
	mid billing.MerchantID,
	delivery gen.BillingWebhookDelivery,
	endpoint gen.BillingWebhookEndpoint,
) (body []byte, skipReason string, err error) {
	if delivery.IsTest {
		raw, err := json.Marshal(webhookTestPayload{
			ID:        delivery.EventID,
			Type:      "webhook.test",
			CreatedAt: delivery.CreatedAt.UTC().Format(time.RFC3339),
			Data: webhookTestPayloadData{
				EndpointID: billing.WebhookEndpointID(endpoint.ID).String(),
			},
		})
		if err != nil {
			return nil, "", fmt.Errorf("webhook deliver: marshal test payload: %w", err)
		}
		return raw, "", nil
	}

	var ev gen.GetHostEventForWebhookDeliveryRow
	var found bool
	if err := w.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var err error
		ev, err = w.DB.Gen(ctx).GetHostEventForWebhookDelivery(ctx, gen.GetHostEventForWebhookDeliveryParams{
			MerchantID: mid.UUID(),
			ID:         delivery.EventID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	}); err != nil {
		return nil, "", err
	}

	if !found {
		return nil, "event_not_found", nil
	}
	if ev.ErasedAt != nil {
		return nil, "event_erased", nil
	}

	reg, err := merchantconfig.NewStore(w.DB).Registry(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("webhook deliver: merchant currency registry: %w", err)
	}
	wireData, err := eventlog.WireData(reg, ev.Data)
	if err != nil {
		return nil, "", fmt.Errorf("webhook deliver: format event %s: %w", ev.ID, err)
	}

	raw, err := json.Marshal(billing.Event{
		ID:         ev.ID,
		MerchantID: mid,
		Source:     ev.Source,
		Type:       ev.EventType,
		Version:    int(ev.Version),
		OccurredAt: ev.OccurredAt,
		RecordedAt: ev.RecordedAt,
		Subject:    billing.EventSubject{Type: ev.SubjectType, ID: ev.SubjectID},
		Data:       wireData,
	})
	if err != nil {
		return nil, "", fmt.Errorf("webhook deliver: marshal event %s: %w", ev.ID, err)
	}
	return raw, "", nil
}

func (w *WebhookDeliverWorker) markSkipped(ctx context.Context, mid billing.MerchantID, deliveryID uuid.UUID, reason string) error {
	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return gen.New(tx).MarkWebhookDeliverySkipped(ctx, gen.MarkWebhookDeliverySkippedParams{
			MerchantID:      mid.UUID(),
			ID:              deliveryID,
			LastErrorDetail: truncateUTF8Bytes(reason, webhookDeliverMaxErrorLen),
		})
	})
}

func isFinalWebhookDeliverAttempt(job *river.Job[jobargs.WebhookDeliverArgs]) bool {
	if job == nil || job.JobRow == nil || job.Attempt <= 0 {
		return false
	}
	maxAttempts := jobargs.WebhookDeliverMaxAttempts
	if job.MaxAttempts > 0 {
		maxAttempts = job.MaxAttempts
	}
	return job.Attempt >= maxAttempts
}

func (w *WebhookDeliverWorker) handlePreHTTPError(
	ctx context.Context,
	mid billing.MerchantID,
	deliveryID uuid.UUID,
	job *river.Job[jobargs.WebhookDeliverArgs],
	err error,
	sanitizedDetail string,
) error {
	if isFinalWebhookDeliverAttempt(job) {
		if markErr := w.markSkipped(ctx, mid, deliveryID, sanitizedDetail); markErr != nil {
			return errors.Join(err, markErr)
		}
	}
	return err
}

func (w *WebhookDeliverWorker) recordFailure(
	ctx context.Context,
	mid billing.MerchantID,
	delivery gen.BillingWebhookDelivery,
	endpointID uuid.UUID,
	now time.Time,
	job *river.Job[jobargs.WebhookDeliverArgs],
	statusCode *int32,
	errorDetail string,
	responseExcerpt *string,
	terminal bool,
	cause error,
) error {
	maxAttempts := jobargs.WebhookDeliverMaxAttempts
	if job != nil && job.JobRow != nil && job.MaxAttempts > 0 {
		maxAttempts = job.MaxAttempts
	}
	nextAttempts := int(delivery.Attempts) + 1
	jobAttempt := 0
	if job != nil && job.JobRow != nil {
		jobAttempt = job.Attempt
	}
	final := terminal || delivery.IsTest || nextAttempts >= maxAttempts || jobAttempt >= maxAttempts

	status := string(billing.WebhookDeliveryStatusPending)
	var nextRetryAt *time.Time
	if final {
		status = string(billing.WebhookDeliveryStatusFailed)
	} else {
		retryAttempt := max(nextAttempts, jobAttempt)
		t := now.Add(webhookDeliverRetryDelay(retryAttempt))
		nextRetryAt = &t
	}

	detail := truncateUTF8Bytes(errorDetail, webhookDeliverMaxErrorLen)
	var detailPtr *string
	if detail != "" {
		detailPtr = &detail
	}

	var updated int64
	if err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		var err error
		updated, err = q.RecordWebhookDeliveryFailure(ctx, gen.RecordWebhookDeliveryFailureParams{
			MerchantID:          mid.UUID(),
			ID:                  delivery.ID,
			Status:              status,
			LastStatusCode:      statusCode,
			LastErrorDetail:     detailPtr,
			LastResponseExcerpt: responseExcerpt,
			AttemptedAt:         now,
			NextRetryAt:         nextRetryAt,
		})
		if err != nil || updated == 0 {
			return err
		}
		return q.RecordWebhookEndpointDeliveryFailure(ctx, gen.RecordWebhookEndpointDeliveryFailureParams{
			MerchantID: mid.UUID(),
			ID:         endpointID,
			FailedAt:   now,
		})
	}); err != nil {
		return err
	}

	if updated == 0 {
		return nil
	}
	if final {
		return river.JobCancel(cause)
	}
	return cause
}

// sanitizeResponseExcerpt strips NUL bytes, replaces invalid UTF-8 sequences,
// and truncates on a UTF-8 rune boundary to at most maxBytes bytes.
func sanitizeResponseExcerpt(raw []byte, maxBytes int) *string {
	if len(raw) == 0 || maxBytes <= 0 {
		return nil
	}
	cleaned := strings.ReplaceAll(string(raw), "\x00", "")
	cleaned = strings.ToValidUTF8(cleaned, "\uFFFD")
	cleaned = truncateUTF8Bytes(cleaned, maxBytes)
	if cleaned == "" {
		return nil
	}
	return &cleaned
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
