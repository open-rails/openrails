//go:build integration

package riverjobs

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

type spyCatchUpInserter struct {
	mu   sync.Mutex
	jobs []river.JobArgs
}

func (s *spyCatchUpInserter) InsertTx(_ context.Context, _ pgx.Tx, args river.JobArgs, _ *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = append(s.jobs, args)
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: int64(len(s.jobs))}}, nil
}

func (s *spyCatchUpInserter) InsertManyTx(_ context.Context, _ pgx.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*rivertype.JobInsertResult, 0, len(params))
	for _, p := range params {
		s.jobs = append(s.jobs, p.Args)
		out = append(out, &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: int64(len(s.jobs))}})
	}
	return out, nil
}

func (s *spyCatchUpInserter) JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func (s *spyCatchUpInserter) JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error) {
	return &river.JobListResult{}, nil
}

func (s *spyCatchUpInserter) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func TestQueueCatchUpsSkipsArchivedPSPs(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "qcu_arch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	spy := &spyCatchUpInserter{}
	database.SetRiverJobInserter(spy)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')`, mid.UUID(), "qcu-arch-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "QCU Arch"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi-archived": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_qcu_archived",
					Archived:    true,
					Secrets:     map[string]string{"security_key": "sec_arch"},
				},
			},
			"nmi-live": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_qcu_live",
					Archived:    false,
					Secrets:     map[string]string{"security_key": "sec_live"},
				},
			},
		},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)

	svc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	svc.WithRails(rails.DefaultStatic())
	database.SetMerchantConfig(svc)
	cache.SetSync(svc.SyncConfig)
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	archivedID := merchants.PspID("nmi", "test", "gw_qcu_archived")
	liveID := merchants.PspID("nmi", "test", "gw_qcu_live")
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	staleAt := now.Add(-2 * time.Hour)

	// Mark both PSPs stale with no recent failed read.
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		if _, err := database.Pool().Exec(ctx,
			`UPDATE `+schema+`.psp_sync_state SET stale_since = $3, failed_at = NULL WHERE merchant_id = $1 AND psp_id = $2`,
			mid.UUID(), archivedID, staleAt); err != nil {
			return err
		}
		_, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, updated_at)
			 VALUES ($1, $2, $3, $3)`,
			mid.UUID(), liveID, staleAt)
		return err
	}))

	require.NoError(t, queueCatchUps(ctx, database, now))

	require.Len(t, spy.jobs, 1, "queueCatchUps must enqueue only live stale PSPs, skipping archived ones")
	got, ok := spy.jobs[0].(reconcile.CatchUpArgs)
	require.True(t, ok)
	require.Equal(t, mid.UUID(), got.MerchantID)
	require.Equal(t, liveID, got.PSPID)
}
