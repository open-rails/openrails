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

type CollectionRepo struct {
	db *db.DB
}

func NewCollectionRepo(d *db.DB) *CollectionRepo {
	return &CollectionRepo{db: d}
}

func (r *CollectionRepo) GetByID(ctx context.Context, id uuid.UUID) (*models.Collection, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	row, err := r.db.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: queryMerchant.UUID(), ID: id})
	if err != nil {
		return nil, err
	}
	return models.CollectionFromGen(row)
}

func (r *CollectionRepo) SaveSolanaSubscriptionPDA(ctx context.Context, id uuid.UUID, reference, wallet, pda string, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	n, err := r.db.Gen(ctx).SaveSolanaSubscriptionPDA(ctx, gen.SaveSolanaSubscriptionPDAParams{
		MerchantID: mid.UUID(), ID: id, Reference: reference, Wallet: wallet, SubscriptionPda: pda, UpdatedAt: now,
	})
	if err == nil && n != 1 {
		return ErrCollectionConflict
	}
	return err
}

func (r *CollectionRepo) BindSolanaTransactionRequest(ctx context.Context, session *models.Collection, payer string, now time.Time) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	if session == nil {
		return errors.New("collection is nil")
	}
	if session.Reference == nil || strings.TrimSpace(*session.Reference) == "" {
		return errors.New("collection reference is required")
	}
	if session.RailState == nil {
		return errors.New("collection rail state is required")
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
	rows, err := r.db.Gen(ctx).BindSolanaCollection(ctx, gen.BindSolanaCollectionParams{MerchantID: queryMerchant.UUID(),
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
		return fmt.Errorf("solana collection binding conflict")
	}
	return nil
}
