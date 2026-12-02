package payment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
)

type CollectionAttemptRepo struct {
	db *db.DB
}

func NewCollectionAttemptRepo(d *db.DB) *CollectionAttemptRepo {
	return &CollectionAttemptRepo{db: d}
}

func (r *CollectionAttemptRepo) GetByID(ctx context.Context, id uuid.UUID) (*models.CollectionAttempt, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	row, err := r.db.Gen(ctx).GetCollectionAttemptByID(ctx, gen.GetCollectionAttemptByIDParams{MerchantID: queryMerchant.UUID(), ID: id})
	if err != nil {
		return nil, err
	}
	return models.CollectionAttemptFromGen(row)
}

func (r *CollectionAttemptRepo) SaveSolanaSubscriptionPDA(ctx context.Context, id uuid.UUID, reference, wallet, pda string, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	n, err := r.db.Gen(ctx).SaveSolanaSubscriptionPDA(ctx, gen.SaveSolanaSubscriptionPDAParams{
		MerchantID: mid.UUID(), ID: id, Reference: reference, Wallet: wallet, SubscriptionPda: pda, UpdatedAt: now,
	})
	if err == nil && n != 1 {
		return ErrCollectionAttemptConflict
	}
	return err
}

func (r *CollectionAttemptRepo) BindSolanaTransactionRequest(ctx context.Context, session *models.CollectionAttempt, payer string, now time.Time) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	if session == nil {
		return errors.New("collection attempt is nil")
	}
	if session.Reference == nil || strings.TrimSpace(*session.Reference) == "" {
		return errors.New("collection attempt reference is required")
	}
	if session.RailState == nil {
		return errors.New("collection attempt rail state is required")
	}
	ref := strings.TrimSpace(*session.Reference)
	payer = strings.TrimSpace(payer)
	if payer == "" {
		return errors.New("solana payer is required")
	}
	if now.IsZero() {
		now = time.Now()
	}
	session.UpdatedAt = now
	state, err := models.ToJSONB(session.RailState)
	if err != nil {
		return err
	}
	rows, err := r.db.Gen(ctx).BindSolanaCollectionAttempt(ctx, gen.BindSolanaCollectionAttemptParams{MerchantID: queryMerchant.UUID(),
		ID:        session.ID,
		Reference: &ref,
		RailState: state,
		UpdatedAt: now,
		Payer:     payer,
	})
	if err != nil {
		return err
	}
	if rows < 1 {
		return fmt.Errorf("solana collection attempt binding conflict")
	}
	return nil
}
