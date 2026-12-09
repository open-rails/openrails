package merchants

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestDeletePSPPreconditions(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	merchantID := billing.MerchantID(uuid.New())

	t.Run("refuses read-only file configuration", func(t *testing.T) {
		cache := merchantdocs.NewCache(logger, merchantdocs.NewFileSource())
		t.Cleanup(cache.Close)
		svc := &Service{config: cache}
		err := svc.DeletePSP(t.Context(), merchantID, billing.PSPID(uuid.New()))
		require.ErrorIs(t, err, ErrConfigReadOnly)
	})

	t.Run("refuses zero PSP id", func(t *testing.T) {
		cache := merchantdocs.NewCache(logger, newMemWritableSource())
		t.Cleanup(cache.Close)
		svc := &Service{config: cache}
		err := svc.DeletePSP(t.Context(), merchantID, billing.PSPID{})
		require.ErrorIs(t, err, ErrPSPNotFound)
	})
}

func TestMapDeletePSPFKConflict(t *testing.T) {
	for _, code := range []string{"23503", "23001"} {
		err := mapDeletePSPFKConflict(&pgconn.PgError{Code: code, ConstraintName: "subscriptions_psp_id_rail_fkey"})
		require.ErrorIs(t, err, ErrPSPNotDeletable)
		var appErr *apperr.Error
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, http.StatusConflict, appErr.Status)
		require.Equal(t, billing.CodeResourceConflict, appErr.Code)
	}

	other := errors.New("connection reset")
	require.Same(t, other, mapDeletePSPFKConflict(other))
}

func TestOwnsPSPVaultDoc(t *testing.T) {
	doc := merchantdocs.Doc[merchantdocs.PSP]{
		Revision: 3,
		Value:    merchantdocs.PSP{Rail: "stripe", Environment: "test", AccountID: "acct_owned"},
	}
	docs := map[string]merchantdocs.Doc[merchantdocs.PSP]{"stripe-main": doc}

	owned := PSPScope{
		ID:       uuid.New(),
		Key:      "stripe-main",
		Declared: true,
		Revision: 3,
	}
	got, ok := ownsPSPVaultDoc(owned, docs)
	require.True(t, ok)
	require.Equal(t, int64(3), got.Revision)

	superseded := owned
	superseded.Superseded = true
	_, ok = ownsPSPVaultDoc(superseded, docs)
	require.False(t, ok, "superseded row sharing key must not claim active Vault doc")

	undeclared := owned
	undeclared.Declared = false
	_, ok = ownsPSPVaultDoc(undeclared, docs)
	require.False(t, ok)

	revZero := owned
	revZero.Revision = 0
	_, ok = ownsPSPVaultDoc(revZero, docs)
	require.False(t, ok)

	staleRev := owned
	staleRev.Revision = 2
	_, ok = ownsPSPVaultDoc(staleRev, docs)
	require.False(t, ok)
}
