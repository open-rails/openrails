package webhookendpoints

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

var (
	// ErrNotFound is returned when an endpoint does not exist or has been deleted.
	ErrNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "webhook endpoint not found").WithParam("webhook_endpoint")
	// ErrDeliveryNotFound is returned when a delivery does not exist for the endpoint.
	ErrDeliveryNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "webhook delivery not found").WithParam("webhook_delivery")
	// ErrInvalidID refuses a zero or malformed endpoint path id.
	ErrInvalidID = apperr.Invalidf("invalid webhook endpoint id").WithParam("id")
	// ErrInvalidDeliveryID refuses a zero or malformed delivery path id.
	ErrInvalidDeliveryID = apperr.Invalidf("invalid webhook delivery id").WithParam("delivery_id")
	// ErrEndpointDisabled refuses test pings or replays against a disabled endpoint.
	ErrEndpointDisabled = apperr.New(http.StatusConflict, billing.CodeResourceConflict, "webhook endpoint is disabled").WithParam("webhook_endpoint")
	// ErrLimitReached is returned when a merchant already has MaxWebhookEndpoints active endpoints.
	ErrLimitReached = apperr.New(http.StatusConflict, billing.CodeWebhookEndpointLimitReached,
		fmt.Sprintf("merchant has reached the maximum of %d active webhook endpoints", billing.MaxWebhookEndpoints))
	// ErrReadOnly refuses writes when Vault-backed secret storage is not configured.
	ErrReadOnly = apperr.New(http.StatusConflict, billing.CodeMerchantConfigReadOnly,
		"webhook endpoints require Vault-backed merchant configuration")
	// ErrSecretConflict is returned when a concurrent rotation updated the secret in Vault.
	ErrSecretConflict = apperr.New(http.StatusConflict, billing.CodeResourceConflict,
		"webhook endpoint secret changed concurrently; retry")
)

// Service manages outbound webhook endpoints and their Vault-backed signing secrets.
type Service struct {
	log     *slog.Logger
	db      *db.DB
	secrets SecretStore
	clock   clockwork.Clock
}

// NewService builds a webhook endpoints service. secrets may be nil on
// file-configured deployments; reads still work while writes refuse with ErrReadOnly.
func NewService(logger *slog.Logger, database *db.DB, secrets SecretStore, clock clockwork.Clock) *Service {
	return &Service{
		log:     logx.Or(logger),
		db:      database,
		secrets: secrets,
		clock:   clock,
	}
}

func (s *Service) now() time.Time { return timeutil.FirstClock(s.clock).Now().UTC() }

// Create validates and creates a new outbound webhook endpoint, initializes its
// cursor to the merchant's current eventlog_streams head so historical events
// are never backfilled, stores the generated whsec_ secret in SecretStore, and
// records the change in merchant_config_changes.
func (s *Service) Create(ctx context.Context, merchantID billing.MerchantID, params billing.CreateWebhookEndpointParams) (*billing.WebhookEndpointWithSecret, error) {
	if s.secrets == nil {
		return nil, ErrReadOnly
	}
	endpointURL, err := ValidateURL(params.URL)
	if err != nil {
		return nil, err
	}
	description, _, err := ValidateDescription(params.Description, false)
	if err != nil {
		return nil, err
	}
	eventTypes, err := ValidateEventTypes(params.EventTypes)
	if err != nil {
		return nil, err
	}

	rawID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("webhookendpoints: generate id: %w", err)
	}
	endpointID := billing.WebhookEndpointID(rawID)

	secret, hint, err := GenerateSecret()
	if err != nil {
		return nil, err
	}

	now := s.now()
	ctx = merchant.WithID(ctx, merchantID)
	var created gen.BillingWebhookEndpoint
	secretWritten := false

	txErr := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.LockConfigurationHistory(ctx, merchantID.UUID()); err != nil {
			return err
		}
		count, err := q.CountActiveWebhookEndpoints(ctx, merchantID.UUID())
		if err != nil {
			return err
		}
		if count >= billing.MaxWebhookEndpoints {
			return ErrLimitReached
		}

		var cursorPos int64
		stream, err := q.GetEventLogStream(ctx, merchantID.UUID())
		switch {
		case err == nil:
			cursorPos = stream.Position
		case errors.Is(err, pgx.ErrNoRows):
			cursorPos = 0
		default:
			return err
		}

		created, err = q.CreateWebhookEndpoint(ctx, gen.CreateWebhookEndpointParams{
			MerchantID:     merchantID.UUID(),
			ID:             endpointID.UUID(),
			Url:            endpointURL,
			Description:    description,
			Status:         string(billing.WebhookEndpointStatusEnabled),
			EventTypes:     eventTypes,
			SecretHint:     hint,
			CursorPosition: cursorPos,
			CreatedAt:      now,
			UpdatedAt:      now,
		})
		if err != nil {
			return err
		}

		fields := map[string]history.FieldChange{
			"url":            {After: mustJSON(endpointURL)},
			"status":         {After: mustJSON(billing.WebhookEndpointStatusEnabled)},
			"event_types":    {After: mustJSON(eventTypes)},
			"signing_secret": history.Changed(),
		}
		if description != nil {
			fields["description"] = history.FieldChange{After: mustJSON(*description)}
		}
		if err := history.Record(ctx, q, merchantID.UUID(), history.ProvenanceAt(ctx, now), history.Entry{
			ObjectType: billing.LogObjectWebhookEndpoint,
			ObjectID:   endpointID.String(),
			Action:     billing.LogActionCreate,
			Changes:    history.Fields{Version: history.Version, Fields: fields},
		}); err != nil {
			return err
		}

		if _, err := s.secrets.Put(ctx, merchantID, endpointID, SecretBundle{
			Active:  secret,
			Version: 1,
		}, 0); err != nil {
			if errors.Is(err, ErrSecretCASMismatch) {
				return ErrSecretConflict
			}
			return err
		}
		secretWritten = true
		return nil
	})
	if txErr != nil {
		if secretWritten {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if delErr := s.secrets.Delete(cleanupCtx, merchantID, endpointID); delErr != nil {
				s.log.WarnContext(ctx, "webhook endpoints: cleanup orphaned secret after commit failure failed",
					logx.Err(delErr), "merchant_id", merchantID.String(), "endpoint_id", endpointID.String())
			}
		}
		return nil, txErr
	}

	return &billing.WebhookEndpointWithSecret{
		WebhookEndpoint: toWireEndpoint(created),
		SigningSecret:   secret,
	}, nil
}

// Get returns a single active webhook endpoint without secret material.
func (s *Service) Get(ctx context.Context, merchantID billing.MerchantID, id billing.WebhookEndpointID) (*billing.WebhookEndpoint, error) {
	if id.IsZero() {
		return nil, ErrInvalidID
	}
	ctx = merchant.WithID(ctx, merchantID)
	var row gen.BillingWebhookEndpoint
	err := s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var err error
		row, err = s.db.Gen(ctx).GetWebhookEndpoint(ctx, gen.GetWebhookEndpointParams{
			MerchantID: merchantID.UUID(),
			ID:         id.UUID(),
		})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := toWireEndpoint(row)
	return &out, nil
}

// List returns a cursor-paginated page of active webhook endpoints, newest first.
func (s *Service) List(ctx context.Context, merchantID billing.MerchantID, params billing.WebhookEndpointListParams) (billing.ListPage[billing.WebhookEndpoint], error) {
	var statusFilter *string
	if params.Status != nil && *params.Status != "" {
		switch *params.Status {
		case billing.WebhookEndpointStatusEnabled, billing.WebhookEndpointStatusDisabled:
			statusFilter = new(string(*params.Status))
		default:
			return billing.ListPage[billing.WebhookEndpoint]{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, "status must be enabled or disabled").WithParam("status")
		}
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return billing.ListPage[billing.WebhookEndpoint]{}, err
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return billing.ListPage[billing.WebhookEndpoint]{}, err
	}

	ctx = merchant.WithID(ctx, merchantID)
	var rows []gen.BillingWebhookEndpoint
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var err error
		rows, err = s.db.Gen(ctx).ListWebhookEndpoints(ctx, gen.ListWebhookEndpointsParams{
			MerchantID: merchantID.UUID(),
			Status:     statusFilter,
			AfterAt:    afterAt,
			AfterID:    afterID,
			RowLimit:   pagination.Fetch(limit),
		})
		return err
	})
	if err != nil {
		return billing.ListPage[billing.WebhookEndpoint]{}, err
	}
	items := make([]billing.WebhookEndpoint, len(rows))
	for i, r := range rows {
		items[i] = toWireEndpoint(r)
	}
	return pagination.Cut(items, limit, func(ep billing.WebhookEndpoint) any {
		return pagination.TimeID{At: ep.CreatedAt, ID: ep.ID.UUID()}
	}), nil
}

// Update edits an endpoint's mutable fields (url, description, status,
// event_types) and records any changes in merchant_config_changes.
func (s *Service) Update(ctx context.Context, merchantID billing.MerchantID, id billing.WebhookEndpointID, params billing.UpdateWebhookEndpointParams) (*billing.WebhookEndpoint, error) {
	if s.secrets == nil {
		return nil, ErrReadOnly
	}
	if id.IsZero() {
		return nil, ErrInvalidID
	}

	var nextURL *string
	if params.URL != nil {
		validated, err := ValidateURL(*params.URL)
		if err != nil {
			return nil, err
		}
		nextURL = &validated
	}
	nextDesc, descSet, err := ValidateDescription(params.Description, true)
	if err != nil {
		return nil, err
	}
	if params.Status != nil {
		if err := ValidateStatus(*params.Status); err != nil {
			return nil, err
		}
	}
	var nextEventTypes []string
	if params.EventTypes != nil {
		validated, err := ValidateEventTypes(*params.EventTypes)
		if err != nil {
			return nil, err
		}
		nextEventTypes = validated
	}

	now := s.now()
	ctx = merchant.WithID(ctx, merchantID)
	var updated gen.BillingWebhookEndpoint

	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		current, err := q.LockWebhookEndpoint(ctx, gen.LockWebhookEndpointParams{
			MerchantID: merchantID.UUID(),
			ID:         id.UUID(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		urlVal := current.Url
		descVal := current.Description
		statusVal := current.Status
		eventTypesVal := current.EventTypes
		fields := map[string]history.FieldChange{}

		if nextURL != nil && *nextURL != current.Url {
			fields["url"] = history.FieldChange{Before: mustJSON(current.Url), After: mustJSON(*nextURL)}
			urlVal = *nextURL
		}
		if descSet && !equalOptString(current.Description, nextDesc) {
			fc := history.FieldChange{}
			if current.Description != nil {
				fc.Before = mustJSON(*current.Description)
			}
			if nextDesc != nil {
				fc.After = mustJSON(*nextDesc)
			}
			fields["description"] = fc
			descVal = nextDesc
		}
		if params.Status != nil && string(*params.Status) != current.Status {
			fields["status"] = history.FieldChange{Before: mustJSON(current.Status), After: mustJSON(*params.Status)}
			statusVal = string(*params.Status)
		}
		if nextEventTypes != nil && !slices.Equal(current.EventTypes, nextEventTypes) {
			fields["event_types"] = history.FieldChange{Before: mustJSON(current.EventTypes), After: mustJSON(nextEventTypes)}
			eventTypesVal = nextEventTypes
		}

		if len(fields) == 0 {
			updated = current
			return nil
		}

		updated, err = q.UpdateWebhookEndpoint(ctx, gen.UpdateWebhookEndpointParams{
			MerchantID:  merchantID.UUID(),
			ID:          id.UUID(),
			Url:         urlVal,
			Description: descVal,
			Status:      statusVal,
			EventTypes:  eventTypesVal,
			UpdatedAt:   now,
		})
		if err != nil {
			return err
		}

		// Re-enabling a disabled endpoint advances its cursor to the current
		// event log head so events from the disabled window are never backfilled.
		if current.Status == string(billing.WebhookEndpointStatusDisabled) &&
			statusVal == string(billing.WebhookEndpointStatusEnabled) {
			var cursorPos int64
			stream, err := q.GetEventLogStream(ctx, merchantID.UUID())
			switch {
			case err == nil:
				cursorPos = stream.Position
			case errors.Is(err, pgx.ErrNoRows):
				cursorPos = 0
			default:
				return err
			}
			if err := q.AdvanceWebhookEndpointCursor(ctx, gen.AdvanceWebhookEndpointCursorParams{
				MerchantID:     merchantID.UUID(),
				ID:             id.UUID(),
				CursorPosition: cursorPos,
			}); err != nil {
				return err
			}
		}

		return history.Record(ctx, q, merchantID.UUID(), history.ProvenanceAt(ctx, now), history.Entry{
			ObjectType: billing.LogObjectWebhookEndpoint,
			ObjectID:   id.String(),
			Action:     billing.LogActionUpdate,
			Changes:    history.Fields{Version: history.Version, Fields: fields},
		})
	})
	if err != nil {
		return nil, err
	}
	out := toWireEndpoint(updated)
	return &out, nil
}

// Delete soft-deletes the endpoint row and, once the database transaction
// commits, removes its signing secret from SecretStore. Deleting the secret
// post-commit guarantees a rolled-back DB transaction never destroys a live
// endpoint's signing secret.
func (s *Service) Delete(ctx context.Context, merchantID billing.MerchantID, id billing.WebhookEndpointID) (*billing.DeleteResult, error) {
	if s.secrets == nil {
		return nil, ErrReadOnly
	}
	if id.IsZero() {
		return nil, ErrInvalidID
	}

	now := s.now()
	ctx = merchant.WithID(ctx, merchantID)

	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		deleted, err := q.SoftDeleteWebhookEndpoint(ctx, gen.SoftDeleteWebhookEndpointParams{
			MerchantID: merchantID.UUID(),
			ID:         id.UUID(),
			DeletedAt:  now,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		return history.Record(ctx, q, merchantID.UUID(), history.ProvenanceAt(ctx, now), history.Entry{
			ObjectType: billing.LogObjectWebhookEndpoint,
			ObjectID:   id.String(),
			Action:     billing.LogActionDelete,
			Changes: history.Fields{
				Version: history.Version,
				Fields: map[string]history.FieldChange{
					"url":         {Before: mustJSON(deleted.Url)},
					"status":      {Before: mustJSON(deleted.Status)},
					"event_types": {Before: mustJSON(deleted.EventTypes)},
				},
			},
		})
	})
	if err != nil {
		return nil, err
	}

	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if delErr := s.secrets.Delete(deleteCtx, merchantID, id); delErr != nil {
		s.log.WarnContext(ctx, "webhook endpoints: failed to delete signing secret after soft-delete commit; secret remains unreachable until merchant purge",
			logx.Err(delErr), "merchant_id", merchantID.String(), "endpoint_id", id.String())
	}

	return &billing.DeleteResult{ID: id.String(), Deleted: true}, nil
}

// RotateSecret generates a new whsec_ signing secret, retains the previous
// secret in SecretStore until previous_secret_expires_at (or drops it
// immediately when grace_period_seconds == 0) using CAS, and returns the new
// secret once.
func (s *Service) RotateSecret(ctx context.Context, merchantID billing.MerchantID, id billing.WebhookEndpointID, params billing.RotateWebhookSecretParams) (*billing.WebhookEndpointWithSecret, error) {
	if s.secrets == nil {
		return nil, ErrReadOnly
	}
	if id.IsZero() {
		return nil, ErrInvalidID
	}
	graceSeconds, err := ValidateGracePeriod(params.GracePeriodSeconds)
	if err != nil {
		return nil, err
	}

	newSecret, newHint, err := GenerateSecret()
	if err != nil {
		return nil, err
	}

	now := s.now()
	ctx = merchant.WithID(ctx, merchantID)
	var updated gen.BillingWebhookEndpoint
	var prevBundle SecretBundle
	var prevCAS int64
	var writtenCAS int64
	var hadPrev bool
	secretWritten := false

	txErr := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		current, err := q.LockWebhookEndpoint(ctx, gen.LockWebhookEndpointParams{
			MerchantID: merchantID.UUID(),
			ID:         id.UUID(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		prevBundle, prevCAS, hadPrev, err = s.secrets.Get(ctx, merchantID, id)
		if err != nil {
			return err
		}

		nextBundle := SecretBundle{
			Active:  newSecret,
			Version: current.SecretVersion + 1,
		}
		var prevExpiresAt *time.Time
		if graceSeconds > 0 && hadPrev && prevBundle.Active != "" {
			exp := now.Add(time.Duration(graceSeconds) * time.Second)
			prevExpiresAt = &exp
			nextBundle.Previous = prevBundle.Active
			nextBundle.PreviousExpiresAt = prevExpiresAt
		}

		updated, err = q.RotateWebhookEndpointSecret(ctx, gen.RotateWebhookEndpointSecretParams{
			MerchantID:              merchantID.UUID(),
			ID:                      id.UUID(),
			SecretHint:              newHint,
			RotatedAt:               now,
			PreviousSecretExpiresAt: prevExpiresAt,
		})
		if err != nil {
			return err
		}

		fields := map[string]history.FieldChange{
			"signing_secret": history.Changed(),
			"secret_version": {Before: mustJSON(current.SecretVersion), After: mustJSON(updated.SecretVersion)},
		}
		if !equalOptTime(current.PreviousSecretExpiresAt, updated.PreviousSecretExpiresAt) {
			fc := history.FieldChange{}
			if current.PreviousSecretExpiresAt != nil {
				fc.Before = mustJSON(current.PreviousSecretExpiresAt.UTC())
			}
			if updated.PreviousSecretExpiresAt != nil {
				fc.After = mustJSON(updated.PreviousSecretExpiresAt.UTC())
			}
			fields["previous_secret_expires_at"] = fc
		}
		if err := history.Record(ctx, q, merchantID.UUID(), history.ProvenanceAt(ctx, now), history.Entry{
			ObjectType: billing.LogObjectWebhookEndpoint,
			ObjectID:   id.String(),
			Action:     billing.LogActionUpdate,
			Changes:    history.Fields{Version: history.Version, Fields: fields},
		}); err != nil {
			return err
		}

		writtenCAS, err = s.secrets.Put(ctx, merchantID, id, nextBundle, prevCAS)
		if err != nil {
			if errors.Is(err, ErrSecretCASMismatch) {
				return ErrSecretConflict
			}
			return err
		}
		secretWritten = true
		return nil
	})
	if txErr != nil {
		if secretWritten && hadPrev {
			restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			compensateSecretRotation(restoreCtx, s.log, s.secrets, merchantID, id, prevBundle, writtenCAS)
		}
		return nil, txErr
	}

	return &billing.WebhookEndpointWithSecret{
		WebhookEndpoint: toWireEndpoint(updated),
		SigningSecret:   newSecret,
	}, nil
}

// compensateSecretRotation restores prevBundle ONLY if the backing secret store
// is still at writtenCAS, preventing stale compensation from clobbering a
// concurrent committed rotation.
func compensateSecretRotation(ctx context.Context, logger *slog.Logger, store SecretStore, merchantID billing.MerchantID, id billing.WebhookEndpointID, prevBundle SecretBundle, writtenCAS int64) error {
	_, err := store.Put(ctx, merchantID, id, prevBundle, writtenCAS)
	if err != nil {
		if errors.Is(err, ErrSecretCASMismatch) {
			logger.InfoContext(ctx, "webhook endpoints: skipped secret rollback because a newer rotation already advanced the secret version",
				"merchant_id", merchantID.String(), "endpoint_id", id.String(), "expected_cas", writtenCAS)
			return err
		}
		logger.WarnContext(ctx, "webhook endpoints: restore previous secret after commit failure failed",
			logx.Err(err), "merchant_id", merchantID.String(), "endpoint_id", id.String())
		return err
	}
	return nil
}

// ActiveSecrets reads the currently valid signing secrets for an endpoint from
// SecretStore at now.
func (s *Service) ActiveSecrets(ctx context.Context, merchantID billing.MerchantID, id billing.WebhookEndpointID, now time.Time) ([]string, error) {
	if s.secrets == nil {
		return nil, ErrReadOnly
	}
	bundle, _, found, err := s.secrets.Get(ctx, merchantID, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	return bundle.ActiveSecrets(now), nil
}

// Test creates a pending single-attempt test ping delivery for an enabled
// endpoint and enqueues its delivery job in the same transaction.
func (s *Service) Test(ctx context.Context, merchantID billing.MerchantID, id billing.WebhookEndpointID) (*billing.WebhookDelivery, error) {
	if s.secrets == nil {
		return nil, ErrReadOnly
	}
	if id.IsZero() {
		return nil, ErrInvalidID
	}

	deliveryID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("webhookendpoints: generate delivery id: %w", err)
	}
	eventUUID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("webhookendpoints: generate test event id: %w", err)
	}
	eventID := "evt_test_" + eventUUID.String()

	now := s.now()
	ctx = merchant.WithID(ctx, merchantID)
	var created gen.BillingWebhookDelivery

	if err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		ep, err := q.LockWebhookEndpoint(ctx, gen.LockWebhookEndpointParams{
			MerchantID: merchantID.UUID(),
			ID:         id.UUID(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if ep.Status != string(billing.WebhookEndpointStatusEnabled) {
			return ErrEndpointDisabled
		}

		created, err = q.CreateWebhookDelivery(ctx, gen.CreateWebhookDeliveryParams{
			MerchantID: merchantID.UUID(),
			ID:         deliveryID,
			EndpointID: ep.ID,
			EventID:    eventID,
			EventType:  "webhook.test",
			IsTest:     true,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}

		_, err = s.db.InsertRiverJobTx(ctx, tx, jobargs.WebhookDeliverArgs{
			MerchantID: merchantID.UUID(),
			DeliveryID: created.ID,
		}, nil)
		if errors.Is(err, db.ErrNoRiverProducer) {
			return nil
		}
		return err
	}); err != nil {
		return nil, err
	}

	out := toWireDelivery(created)
	return &out, nil
}

// ListDeliveries lists deliveries for an active webhook endpoint, newest first,
// optionally filtered by status and event_type.
func (s *Service) ListDeliveries(ctx context.Context, merchantID billing.MerchantID, id billing.WebhookEndpointID, params billing.WebhookDeliveryListParams) (billing.ListPage[billing.WebhookDelivery], error) {
	if id.IsZero() {
		return billing.ListPage[billing.WebhookDelivery]{}, ErrInvalidID
	}

	var statusFilter *string
	if params.Status != nil && *params.Status != "" {
		switch *params.Status {
		case billing.WebhookDeliveryStatusPending, billing.WebhookDeliveryStatusSucceeded, billing.WebhookDeliveryStatusFailed:
			statusFilter = new(string(*params.Status))
		default:
			return billing.ListPage[billing.WebhookDelivery]{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, "status must be pending, succeeded, or failed").WithParam("status")
		}
	}

	var eventTypeFilter *string
	if params.EventType != nil {
		et := strings.TrimSpace(*params.EventType)
		if et != "" {
			if utf8.RuneCountInString(et) > 128 {
				return billing.ListPage[billing.WebhookDelivery]{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, "event_type must be at most 128 characters").WithParam("event_type")
			}
			eventTypeFilter = &et
		}
	}

	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return billing.ListPage[billing.WebhookDelivery]{}, err
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return billing.ListPage[billing.WebhookDelivery]{}, err
	}

	ctx = merchant.WithID(ctx, merchantID)
	var rows []gen.BillingWebhookDelivery
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := s.db.Gen(ctx)
		if _, err := q.GetWebhookEndpoint(ctx, gen.GetWebhookEndpointParams{
			MerchantID: merchantID.UUID(),
			ID:         id.UUID(),
		}); err != nil {
			return err
		}
		var listErr error
		rows, listErr = q.ListWebhookDeliveries(ctx, gen.ListWebhookDeliveriesParams{
			MerchantID: merchantID.UUID(),
			EndpointID: id.UUID(),
			Status:     statusFilter,
			EventType:  eventTypeFilter,
			AfterAt:    afterAt,
			AfterID:    afterID,
			RowLimit:   pagination.Fetch(limit),
		})
		return listErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.ListPage[billing.WebhookDelivery]{}, ErrNotFound
	}
	if err != nil {
		return billing.ListPage[billing.WebhookDelivery]{}, err
	}

	items := make([]billing.WebhookDelivery, len(rows))
	for i, r := range rows {
		items[i] = toWireDelivery(r)
	}
	return pagination.Cut(items, limit, func(d billing.WebhookDelivery) any {
		return pagination.TimeID{At: d.CreatedAt, ID: d.ID.UUID()}
	}), nil
}

// ReplayDelivery inserts a new pending delivery for the same event as
// deliveryID on an enabled endpoint and enqueues its delivery job in the same
// transaction.
func (s *Service) ReplayDelivery(ctx context.Context, merchantID billing.MerchantID, id billing.WebhookEndpointID, deliveryID billing.WebhookDeliveryID) (*billing.WebhookDelivery, error) {
	if s.secrets == nil {
		return nil, ErrReadOnly
	}
	if id.IsZero() {
		return nil, ErrInvalidID
	}
	if deliveryID.IsZero() {
		return nil, ErrInvalidDeliveryID
	}

	newDeliveryID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("webhookendpoints: generate replay delivery id: %w", err)
	}

	now := s.now()
	ctx = merchant.WithID(ctx, merchantID)
	var created gen.BillingWebhookDelivery

	if err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		ep, err := q.LockWebhookEndpoint(ctx, gen.LockWebhookEndpointParams{
			MerchantID: merchantID.UUID(),
			ID:         id.UUID(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if ep.Status != string(billing.WebhookEndpointStatusEnabled) {
			return ErrEndpointDisabled
		}

		orig, err := q.GetWebhookDeliveryForEndpoint(ctx, gen.GetWebhookDeliveryForEndpointParams{
			MerchantID: merchantID.UUID(),
			EndpointID: ep.ID,
			ID:         deliveryID.UUID(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrDeliveryNotFound
		}
		if err != nil {
			return err
		}

		created, err = q.CreateWebhookDelivery(ctx, gen.CreateWebhookDeliveryParams{
			MerchantID: merchantID.UUID(),
			ID:         newDeliveryID,
			EndpointID: ep.ID,
			EventID:    orig.EventID,
			EventType:  orig.EventType,
			IsTest:     orig.IsTest,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}

		_, err = s.db.InsertRiverJobTx(ctx, tx, jobargs.WebhookDeliverArgs{
			MerchantID: merchantID.UUID(),
			DeliveryID: created.ID,
		}, nil)
		if errors.Is(err, db.ErrNoRiverProducer) {
			return nil
		}
		return err
	}); err != nil {
		return nil, err
	}

	out := toWireDelivery(created)
	return &out, nil
}

func toWireDelivery(row gen.BillingWebhookDelivery) billing.WebhookDelivery {
	return billing.WebhookDelivery{
		ID:                  billing.WebhookDeliveryID(row.ID),
		EndpointID:          billing.WebhookEndpointID(row.EndpointID),
		EventID:             row.EventID,
		EventType:           row.EventType,
		IsTest:              row.IsTest,
		Status:              billing.WebhookDeliveryStatus(row.Status),
		Attempts:            row.Attempts,
		LastStatusCode:      row.LastStatusCode,
		LastErrorDetail:     row.LastErrorDetail,
		LastResponseExcerpt: row.LastResponseExcerpt,
		LastAttemptAt:       row.LastAttemptAt,
		NextRetryAt:         row.NextRetryAt,
		DeliveredAt:         row.DeliveredAt,
		CreatedAt:           row.CreatedAt,
	}
}

func toWireEndpoint(row gen.BillingWebhookEndpoint) billing.WebhookEndpoint {
	eventTypes := slices.Clone(row.EventTypes)
	if eventTypes == nil {
		eventTypes = []string{}
	}
	return billing.WebhookEndpoint{
		ID:                      billing.WebhookEndpointID(row.ID),
		URL:                     row.Url,
		Description:             row.Description,
		Status:                  billing.WebhookEndpointStatus(row.Status),
		EventTypes:              eventTypes,
		SecretHint:              row.SecretHint,
		SecretVersion:           row.SecretVersion,
		SecretRotatedAt:         row.SecretRotatedAt,
		PreviousSecretExpiresAt: row.PreviousSecretExpiresAt,
		ConsecutiveFailures:     row.ConsecutiveFailures,
		LastDeliveryAt:          row.LastDeliveryAt,
		LastFailureAt:           row.LastFailureAt,
		CreatedAt:               row.CreatedAt,
		UpdatedAt:               row.UpdatedAt,
	}
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic("webhookendpoints: marshal history field: " + err.Error())
	}
	return raw
}

func equalOptString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalOptTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}
