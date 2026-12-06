// Package customersessions manages the lifecycle of short-lived opaque browser
// customer sessions (csess_), stored only as SHA-256 digests in PostgreSQL.
package customersessions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/customersession"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

var (
	// ErrNotFound is returned when a customer session does not exist, belongs
	// to another merchant, or has already been revoked.
	ErrNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "customer session not found").WithParam("customer_session")
	// ErrCustomerNotFound is returned when creating a session for a customer
	// that does not exist in the bound merchant.
	ErrCustomerNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "customer not found").WithParam("customer")
	// ErrInvalidID refuses a zero or malformed customer session path id.
	ErrInvalidID = apperr.Invalidf("invalid customer session id").WithParam("id")
	// ErrInvalidCustomerID refuses a zero customer_id on create.
	ErrInvalidCustomerID = apperr.Invalidf("customer_id is required").WithParam("customer_id")
)

// Service creates and revokes short-lived browser customer sessions.
type Service struct {
	log   *slog.Logger
	db    *db.DB
	clock clockwork.Clock
}

// NewService builds a customer sessions service backed by PostgreSQL.
func NewService(logger *slog.Logger, database *db.DB, clock clockwork.Clock) *Service {
	return &Service{
		log:   logx.Or(logger),
		db:    database,
		clock: clock,
	}
}

func (s *Service) now() time.Time { return timeutil.FirstClock(s.clock).Now().UTC() }

// Create validates params, verifies customer exists in merchantID, mints a
// csess_ secret, stores only its SHA-256 hash, and returns the created session
// with ClientSecret populated once.
func (s *Service) Create(ctx context.Context, merchantID billing.MerchantID, params billing.CreateCustomerSessionParams) (*billing.CustomerSession, error) {
	if params.CustomerID.IsZero() {
		return nil, ErrInvalidCustomerID
	}
	scopes, err := customersession.ValidateScopes(params.Scopes)
	if err != nil {
		return nil, err
	}
	ttlSeconds, err := customersession.ValidateTTL(params.ExpiresInSeconds)
	if err != nil {
		return nil, err
	}
	if s == nil || s.db == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "customer sessions unavailable")
	}

	rawID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("customersessions: generate id: %w", err)
	}
	secret, hash, err := customersession.NewSecret()
	if err != nil {
		return nil, fmt.Errorf("customersessions: generate secret: %w", err)
	}

	now := s.now()
	expiresAt := now.Add(time.Duration(ttlSeconds) * time.Second)
	createdBy := customersession.FormatCreatedBy(history.FromContext(ctx).Actor)

	ctx = merchant.WithID(ctx, merchantID)
	var row gen.BillingCustomerSession
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.GetCustomer(ctx, gen.GetCustomerParams{
			MerchantID: merchantID.UUID(),
			ID:         params.CustomerID.UUID(),
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCustomerNotFound
			}
			return err
		}
		var createErr error
		row, createErr = q.CreateCustomerSession(ctx, gen.CreateCustomerSessionParams{
			MerchantID: merchantID.UUID(),
			ID:         rawID,
			CustomerID: params.CustomerID.UUID(),
			SecretHash: hash[:],
			Scopes:     scopes,
			CreatedBy:  createdBy,
			ExpiresAt:  expiresAt,
			CreatedAt:  now,
		})
		return createErr
	})
	if err != nil {
		return nil, err
	}

	return &billing.CustomerSession{
		ID:           billing.CustomerSessionID(row.ID),
		CustomerID:   billing.CustomerID(row.CustomerID),
		ClientSecret: secret,
		Scopes:       customersession.ToWireScopes(row.Scopes),
		ExpiresAt:    row.ExpiresAt.UTC(),
		CreatedAt:    row.CreatedAt.UTC(),
	}, nil
}

// Revoke sets revoked_at on an active session belonging to merchantID. Missing,
// cross-merchant, or already-revoked sessions answer ErrNotFound.
func (s *Service) Revoke(ctx context.Context, merchantID billing.MerchantID, id billing.CustomerSessionID) (*billing.DeleteResult, error) {
	if id.IsZero() {
		return nil, ErrInvalidID
	}
	if s == nil || s.db == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "customer sessions unavailable")
	}

	now := s.now()
	ctx = merchant.WithID(ctx, merchantID)
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := gen.New(tx).RevokeCustomerSession(ctx, gen.RevokeCustomerSessionParams{
			RevokedAt:  now,
			MerchantID: merchantID.UUID(),
			ID:         id.UUID(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &billing.DeleteResult{ID: id.String(), Deleted: true}, nil
}
