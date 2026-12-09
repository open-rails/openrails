//go:build integration

package merchants

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

type spyRiverInserter struct {
	mu   sync.Mutex
	jobs []river.JobArgs
}

func (s *spyRiverInserter) InsertTx(_ context.Context, _ pgx.Tx, args river.JobArgs, _ *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = append(s.jobs, args)
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: int64(len(s.jobs))}}, nil
}

func (s *spyRiverInserter) InsertManyTx(_ context.Context, _ pgx.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*rivertype.JobInsertResult, 0, len(params))
	for _, p := range params {
		s.jobs = append(s.jobs, p.Args)
		out = append(out, &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: int64(len(s.jobs))}})
	}
	return out, nil
}

func (s *spyRiverInserter) JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func (s *spyRiverInserter) JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error) {
	return &river.JobListResult{}, nil
}

func (s *spyRiverInserter) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func (s *spyRiverInserter) snapshot() []river.JobArgs {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]river.JobArgs, len(s.jobs))
	copy(out, s.jobs)
	return out
}

func boolPtr(v bool) *bool { return &v }

// Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads and
// writes immediately and can be re-enabled (unarchived) with automatic catch-up.
func TestUpdatePSPArchiveAndRestoreLifecycle(t *testing.T) {
	svc, database, src, alpha, _ := testSolanaPostgres(t)
	spyJobs := &spyRiverInserter{}
	database.SetRiverJobInserter(spyJobs)
	svc.jobs = database
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	created, err := svc.CreatePSP(ctx, alpha, billing.CreatePSPParams{
		Key:         "solana",
		Rail:        billing.RailSolana,
		Environment: billing.EnvironmentDevnet,
		PSPAccount:  billing.PSPAccount{Treasury: testSolanaTreasuryA},
	})
	require.NoError(t, err)
	require.False(t, created.Archived)
	require.False(t, created.TakesNewPayments)

	active, err := svc.UpdatePSP(ctx, alpha, created.ID, billing.UpdatePSPParams{
		ExpectedRevision: &created.Revision,
		TakesNewPayments: boolPtr(true),
	})
	require.NoError(t, err)
	require.True(t, active.TakesNewPayments)

	// Archiving the last active PSP on the rail requires AllowLast.
	_, err = svc.UpdatePSP(ctx, alpha, active.ID, billing.UpdatePSPParams{
		ExpectedRevision: &active.Revision,
		Archived:         boolPtr(true),
	})
	var lastErr *LastActivePSPError
	require.ErrorAs(t, err, &lastErr)

	// Archive with AllowLast succeeds and stamps stale_since in psp_sync_state.
	archived, err := svc.UpdatePSP(ctx, alpha, active.ID, billing.UpdatePSPParams{
		ExpectedRevision: &active.Revision,
		Archived:         boolPtr(true),
		AllowLast:        true,
	})
	require.NoError(t, err)
	require.True(t, archived.Archived)
	require.False(t, archived.TakesNewPayments)
	require.Equal(t, active.ID, archived.ID)

	readStaleSince := func(pspID uuid.UUID) *time.Time {
		var stale *time.Time
		err := database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
			return database.Pool().QueryRow(ctx,
				`SELECT stale_since FROM `+database.DataPool().Schema()+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
				alpha.UUID(), pspID).Scan(&stale)
		})
		require.NoError(t, err)
		return stale
	}
	staleAt := readStaleSince(archived.ID.UUID())
	require.NotNil(t, staleAt, "archiving must stamp stale_since so unarchiving catches up from when observation stopped")

	// PullPSPScope must never fall back to an archived PSP.
	_, pullFound, err := svc.PullPSPScope(ctx, alpha, "solana")
	require.NoError(t, err)
	require.False(t, pullFound, "archived PSP must not be returned by PullPSPScope")

	// Seed a due psp_reads row for this PSP so unarchive proves both psp_catch_up and psp_reads wake.
	subID := uuid.New()
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		custID := uuid.New()
		prodID := uuid.New()
		schema := database.DataPool().Schema()
		if _, err := database.Pool().Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, alpha.UUID(), custID); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'p1', 'P1', 0, false)`, alpha.UUID(), prodID); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
			 VALUES ($1, $2, $3, 'active', 'solana', 'engine', false, 'sub_arch_1', $4, $5)`,
			alpha.UUID(), subID, prodID, custID, archived.ID.UUID()); err != nil {
			return err
		}
		_, err := database.Pool().Exec(ctx, `INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at) VALUES ($1, $2, $3, ARRAY['unverified'], now() - interval '1 minute')`, alpha.UUID(), subID, archived.ID.UUID())
		return err
	})
	require.NoError(t, err)

	// Idempotent archive with matching revision does not fail or bump revision; stale revision refuses.
	_, err = svc.UpdatePSP(ctx, alpha, archived.ID, billing.UpdatePSPParams{
		ExpectedRevision: &active.Revision,
		Archived:         boolPtr(true),
	})
	require.ErrorIs(t, err, ErrRevisionMismatch)

	archivedAgain, err := svc.UpdatePSP(ctx, alpha, archived.ID, billing.UpdatePSPParams{
		ExpectedRevision: &archived.Revision,
		Archived:         boolPtr(true),
	})
	require.NoError(t, err)
	require.True(t, archivedAgain.Archived)
	require.Equal(t, archived.Revision, archivedAgain.Revision)

	// Editing an archived PSP without restoring it first is refused.
	_, err = svc.UpdatePSP(ctx, alpha, archived.ID, billing.UpdatePSPParams{
		ExpectedRevision: &archived.Revision,
		TakesNewPayments: boolPtr(true),
	})
	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, billing.CodeInvalidParam, ae.Code)
	require.Contains(t, ae.Error(), "restore it first")

	// Combining archived=false with other fields is refused ("archived goes alone").
	_, err = svc.UpdatePSP(ctx, alpha, archived.ID, billing.UpdatePSPParams{
		Archived:         boolPtr(false),
		TakesNewPayments: boolPtr(true),
	})
	ae = nil
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, billing.CodeInvalidParam, ae.Code)
	require.Equal(t, "archived", ae.Param)

	// Restoring with a stale revision is refused.
	_, err = svc.UpdatePSP(ctx, alpha, archived.ID, billing.UpdatePSPParams{
		ExpectedRevision: &active.Revision,
		Archived:         boolPtr(false),
	})
	require.ErrorIs(t, err, ErrRevisionMismatch)

	// Restoring reactivates the PSP with TakesNewPayments off and enqueues catch-up + due psp_reads wake.
	restored, err := svc.UpdatePSP(ctx, alpha, archived.ID, billing.UpdatePSPParams{
		ExpectedRevision: &archived.Revision,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)
	require.False(t, restored.Archived)
	require.False(t, restored.TakesNewPayments, "restored PSP must start with takes_new_payments off")
	require.Equal(t, archived.ID, restored.ID)
	require.Greater(t, restored.Revision, archived.Revision)

	// Verify catch-up and due psp_reads wake were enqueued on unarchive.
	enqueued := spyJobs.snapshot()
	var sawCatchUp, sawReadsWake bool
	for _, j := range enqueued {
		switch a := j.(type) {
		case jobargs.PSPCatchUpArgs:
			if a.MerchantID == alpha.UUID() && a.PSPID == restored.ID.UUID() {
				sawCatchUp = true
			}
		case jobargs.PSPReadsArgs:
			if a.MerchantID == alpha.UUID() && a.PSPID == restored.ID.UUID() {
				sawReadsWake = true
			}
		}
	}
	require.True(t, sawCatchUp, "unarchiving must enqueue openrails.psp_catch_up")
	require.True(t, sawReadsWake, "unarchiving with due psp_reads must wake openrails.psp_reads")

	// PullPSPScope returns the PSP again once unarchived.
	pulledScope, pullFound, err := svc.PullPSPScope(ctx, alpha, "solana")
	require.NoError(t, err)
	require.True(t, pullFound)
	require.Equal(t, restored.ID.UUID(), pulledScope.ID)

	// Verify configuration history recorded unarchive.
	var actions []string
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		rows, err := database.Gen(ctx).ListConfigurationChangeLog(ctx, alpha.UUID())
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.ObjectType == string(billing.LogObjectPSP) && r.ObjectID == "solana" {
				actions = append(actions, r.Action)
			}
		}
		return nil
	})
	require.NoError(t, err)
	require.Contains(t, actions, string(billing.LogActionArchive))
	require.Contains(t, actions, string(billing.LogActionUnarchive))

	// Re-enable takes_new_payments after restore.
	reenabled, err := svc.UpdatePSP(ctx, alpha, restored.ID, billing.UpdatePSPParams{
		ExpectedRevision: &restored.Revision,
		TakesNewPayments: boolPtr(true),
	})
	require.NoError(t, err)
	require.False(t, reenabled.Archived)
	require.True(t, reenabled.TakesNewPayments)

	// Idempotent restore when already live preserves TakesNewPayments and revision; stale revision refuses.
	_, err = svc.UpdatePSP(ctx, alpha, reenabled.ID, billing.UpdatePSPParams{
		ExpectedRevision: &restored.Revision,
		Archived:         boolPtr(false),
	})
	require.ErrorIs(t, err, ErrRevisionMismatch)

	noopRestore, err := svc.UpdatePSP(ctx, alpha, reenabled.ID, billing.UpdatePSPParams{
		ExpectedRevision: &reenabled.Revision,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)
	require.False(t, noopRestore.Archived)
	require.True(t, noopRestore.TakesNewPayments, "idempotent restore on live PSP must not turn off takes_new_payments")
	require.Equal(t, reenabled.Revision, noopRestore.Revision)

	// Superseded PSP cannot be restored.
	rotated, err := svc.UpdatePSP(ctx, alpha, reenabled.ID, billing.UpdatePSPParams{
		ExpectedRevision: &reenabled.Revision,
		Treasury:         strPtr(testSolanaTreasuryB),
	})
	require.NoError(t, err)
	require.NotEqual(t, reenabled.ID, rotated.ID)

	_, err = svc.UpdatePSP(ctx, alpha, reenabled.ID, billing.UpdatePSPParams{
		Archived: boolPtr(false),
	})
	require.ErrorIs(t, err, ErrPSPNotFound)

	// Verify Vault document is still pointing at the live rotated PSP.
	set, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.False(t, set.PSPs["solana"].Value.Archived)
	require.Equal(t, testSolanaTreasuryB, set.PSPs["solana"].Value.AccountID)
}

func TestUpdatePSPRestoreRefusesConflictingActiveAccounts(t *testing.T) {
	t.Run("ccbill account claimed by another merchant while archived", func(t *testing.T) {
		svc, _, src, alpha, beta := testSolanaPostgres(t)
		ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

		// Seed alpha with an archived CCBill sandbox PSP on client_accnum 900100.
		_, err := src.PutPSP(ctx, alpha, "ccbill-a", merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "900100",
			Archived:    true,
			Settings:    map[string]any{"subaccounts": []string{"0001"}, "default_subaccount": "0001"},
			Secrets:     map[string]string{"salt.0001": "alpha-salt"},
		}, 0)
		require.NoError(t, err)
		_, err = svc.config.Reload(ctx, alpha)
		require.NoError(t, err)

		alphaPSP, err := svc.pspByKey(ctx, alpha, "ccbill-a")
		require.NoError(t, err)
		require.True(t, alphaPSP.Archived)

		// Beta claims the same CCBill client_accnum in sandbox (allowed while alpha is archived).
		_, err = src.PutPSP(ctx, beta, "ccbill-b", merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "900100",
			Archived:    false,
			Settings:    map[string]any{"subaccounts": []string{"0002"}, "default_subaccount": "0002"},
			Secrets:     map[string]string{"salt.0002": "beta-salt"},
		}, 0)
		require.NoError(t, err)
		_, err = svc.config.Reload(ctx, beta)
		require.NoError(t, err)

		// Alpha cannot restore while beta holds client_accnum 900100 in sandbox.
		_, err = svc.UpdatePSP(ctx, alpha, alphaPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &alphaPSP.Revision,
			Archived:         boolPtr(false),
		})
		require.ErrorIs(t, err, ErrPSPExists)

		afterRefusal, err := src.Load(ctx, alpha)
		require.NoError(t, err)
		require.True(t, afterRefusal.PSPs["ccbill-a"].Value.Archived)
		require.Equal(t, alphaPSP.Revision, afterRefusal.PSPs["ccbill-a"].Revision)

		// Once beta archives its CCBill PSP, alpha can restore cleanly.
		betaPSP, err := svc.pspByKey(ctx, beta, "ccbill-b")
		require.NoError(t, err)
		_, err = svc.UpdatePSP(ctx, beta, betaPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &betaPSP.Revision,
			Archived:         boolPtr(true),
			AllowLast:        true,
		})
		require.NoError(t, err)

		restored, err := svc.UpdatePSP(ctx, alpha, alphaPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &alphaPSP.Revision,
			Archived:         boolPtr(false),
		})
		require.NoError(t, err)
		require.False(t, restored.Archived)
		require.False(t, restored.TakesNewPayments)
	})

	t.Run("cross-merchant other-money-class conflict", func(t *testing.T) {
		svc, database, src, alpha, beta := testSolanaPostgres(t)
		ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")
		_, err := database.DataPool().Exec(ctx, `UPDATE billing.merchants SET environment = 'live' WHERE id = $1`, beta.UUID())
		require.NoError(t, err)

		// Alpha has an archived Stripe test PSP on acct_cross_class.
		_, err = src.PutPSP(ctx, alpha, "stripe-test", merchantdocs.PSP{
			Rail:        "stripe",
			Environment: "test",
			AccountID:   "acct_cross_class",
			Archived:    true,
			Secrets:     map[string]string{"secret_key": "sk_test_alpha_cross"},
		}, 0)
		require.NoError(t, err)
		_, err = svc.config.Reload(ctx, alpha)
		require.NoError(t, err)
		alphaPSP, err := svc.pspByKey(ctx, alpha, "stripe-test")
		require.NoError(t, err)

		// Beta claims acct_cross_class in live while alpha's test PSP is archived.
		_, err = src.PutPSP(ctx, beta, "stripe-live", merchantdocs.PSP{
			Rail:        "stripe",
			Environment: "live",
			AccountID:   "acct_cross_class",
			Archived:    false,
			Secrets:     map[string]string{"secret_key": "sk_live_beta_cross"},
		}, 0)
		require.NoError(t, err)
		_, err = svc.config.Reload(ctx, beta)
		require.NoError(t, err)

		// Restoring alpha's test PSP must be refused with ErrPSPExists.
		_, err = svc.UpdatePSP(ctx, alpha, alphaPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &alphaPSP.Revision,
			Archived:         boolPtr(false),
		})
		require.ErrorIs(t, err, ErrPSPExists)

		afterRefusal, err := src.Load(ctx, alpha)
		require.NoError(t, err)
		require.True(t, afterRefusal.PSPs["stripe-test"].Value.Archived)
	})

	t.Run("same-merchant active PSP sharing account credential", func(t *testing.T) {
		svc, _, src, alpha, _ := testSolanaPostgres(t)
		ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

		_, err := src.PutPSP(ctx, alpha, "stripe-archived", merchantdocs.PSP{
			Rail:        "stripe",
			Environment: "test",
			AccountID:   "acct_old_dup",
			Archived:    true,
			Secrets:     map[string]string{"secret_key": "sk_test_shared_cred"},
		}, 0)
		require.NoError(t, err)
		_, err = src.PutPSP(ctx, alpha, "stripe-live", merchantdocs.PSP{
			Rail:        "stripe",
			Environment: "test",
			AccountID:   "acct_new_dup",
			Archived:    false,
			Secrets:     map[string]string{"secret_key": "sk_test_shared_cred"},
		}, 0)
		require.NoError(t, err)
		_, err = svc.config.Reload(ctx, alpha)
		require.NoError(t, err)

		archivedPSP, err := svc.pspByKey(ctx, alpha, "stripe-archived")
		require.NoError(t, err)
		_, err = svc.UpdatePSP(ctx, alpha, archivedPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &archivedPSP.Revision,
			Archived:         boolPtr(false),
		})
		require.ErrorIs(t, err, ErrPSPExists)
	})

	t.Run("credential fingerprint cleared on archive and restored on unarchive", func(t *testing.T) {
		svc, database, src, alpha, _ := testSolanaPostgres(t)
		fpKey := make([]byte, 32)
		for i := range fpKey {
			fpKey[i] = byte(i + 10)
		}
		fp, err := NewCredentialFingerprinter(fpKey)
		require.NoError(t, err)
		svc.WithCredentialFingerprinter(fp)
		ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

		_, err = src.PutPSP(ctx, alpha, "stripe-fp", merchantdocs.PSP{
			Rail:        "stripe",
			Environment: "test",
			AccountID:   "acct_fp_roundtrip",
			Archived:    false,
			Secrets:     map[string]string{"secret_key": "sk_test_fp_roundtrip"},
		}, 0)
		require.NoError(t, err)
		_, err = svc.config.Reload(ctx, alpha)
		require.NoError(t, err)

		psp, err := svc.pspByKey(ctx, alpha, "stripe-fp")
		require.NoError(t, err)
		wantFP := fp.Fingerprint("stripe", "test", "sk_test_fp_roundtrip")

		readFP := func(id uuid.UUID) *string {
			var row gen.BillingPsp
			err := database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
				var err error
				row, err = database.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: id})
				return err
			})
			require.NoError(t, err)
			return row.CredentialFingerprint
		}
		require.NotNil(t, readFP(psp.ID.UUID()))
		require.Equal(t, wantFP, *readFP(psp.ID.UUID()))

		archived, err := svc.UpdatePSP(ctx, alpha, psp.ID, billing.UpdatePSPParams{
			ExpectedRevision: &psp.Revision,
			Archived:         boolPtr(true),
			AllowLast:        true,
		})
		require.NoError(t, err)
		require.Nil(t, readFP(psp.ID.UUID()), "archiving must clear credential_fingerprint")

		restored, err := svc.UpdatePSP(ctx, alpha, archived.ID, billing.UpdatePSPParams{
			ExpectedRevision: &archived.Revision,
			Archived:         boolPtr(false),
		})
		require.NoError(t, err)
		require.False(t, restored.Archived)
		gotFP := readFP(psp.ID.UUID())
		require.NotNil(t, gotFP, "restoring must re-record credential_fingerprint")
		require.Equal(t, wantFP, *gotFP)
	})

	t.Run("platform vault mixed class and fake provider environment refusal", func(t *testing.T) {
		svc, database, src, alpha, beta := testSolanaPostgres(t)
		svc.platformVault = &billing.CardVaultConfig{TenantID: "tenant-1"}
		ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

		// Alpha (test) has an archived test NMI PSP on platform vault; flipping
		// the merchant row to live (simulating a pre-firewall mixed book) refuses
		// restoring the test PSP.
		_, err := src.PutPSP(ctx, alpha, "nmi-test-archived", merchantdocs.PSP{
			Rail:        "nmi",
			Environment: "test",
			AccountID:   "gw_test_1",
			Custodian:   billing.PlatformCardVault,
			Archived:    true,
			Secrets:     map[string]string{"security_key": "nmi_sec_test"},
		}, 0)
		require.NoError(t, err)
		_, err = svc.config.Reload(ctx, alpha)
		require.NoError(t, err)
		testPSP, err := svc.pspByKey(ctx, alpha, "nmi-test-archived")
		require.NoError(t, err)

		_, err = database.DataPool().Exec(ctx, `UPDATE billing.merchants SET environment = 'live' WHERE id = $1`, alpha.UUID())
		require.NoError(t, err)
		_, err = svc.UpdatePSP(ctx, alpha, testPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &testPSP.Revision,
			Archived:         boolPtr(false),
		})
		require.ErrorIs(t, err, ErrPSPEnvironmentRefused)

		// Fake provider deployment refuses restoring a live PSP on a live merchant.
		_, err = database.DataPool().Exec(ctx, `UPDATE billing.merchants SET environment = 'live' WHERE id = $1`, beta.UUID())
		require.NoError(t, err)
		_, err = src.PutPSP(ctx, beta, "stripe-live-archived", merchantdocs.PSP{
			Rail:        "stripe",
			Environment: "live",
			AccountID:   "acct_live_fake_refuse",
			Archived:    true,
			Secrets:     map[string]string{"secret_key": "sk_live_fake_refuse"},
		}, 0)
		require.NoError(t, err)
		_, err = svc.config.Reload(ctx, beta)
		require.NoError(t, err)
		livePSP, err := svc.pspByKey(ctx, beta, "stripe-live-archived")
		require.NoError(t, err)

		svc.WithFakeProviders("fake-stripe")
		_, err = svc.UpdatePSP(ctx, beta, livePSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &livePSP.Revision,
			Archived:         boolPtr(false),
		})
		require.ErrorIs(t, err, ErrPSPEnvironmentRefused)
	})
}

type failingRiverInserter struct {
	spyRiverInserter
	failErr error
}

func (f *failingRiverInserter) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if f.failErr != nil {
		return nil, f.failErr
	}
	return f.spyRiverInserter.InsertTx(ctx, tx, args, opts)
}

func TestUpdatePSPArchiveClearsTakesNewPaymentsAndUnarchiveEnqueuesFollowUpJobs(t *testing.T) {
	svc, database, src, alpha, _ := testSolanaPostgres(t)
	spyJobs := &spyRiverInserter{}
	database.SetRiverJobInserter(spyJobs)
	svc.jobs = database
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	// 1. Archiving clears TakesNewPayments in the persisted Vault doc as well.
	_, err := src.PutPSP(ctx, alpha, "nmi-follow", merchantdocs.PSP{
		Rail:             "nmi",
		Environment:      "test",
		AccountID:        "gw_follow_1",
		TakesNewPayments: true,
		Secrets:          map[string]string{"security_key": "nmi_sec_follow_1"},
	}, 0)
	require.NoError(t, err)
	_, err = src.PutPSP(ctx, alpha, "ccbill-follow", merchantdocs.PSP{
		Rail:        "ccbill",
		Environment: "sandbox",
		AccountID:   "945280",
		Settings:    map[string]any{"subaccounts": []string{"0099"}, "default_subaccount": "0099"},
		Secrets:     map[string]string{"salt.0099": "cc_salt_follow", "datalink_username": "dl_u", "datalink_password": "dl_p"},
	}, 0)
	require.NoError(t, err)
	_, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)

	nmiPSP, err := svc.pspByKey(ctx, alpha, "nmi-follow")
	require.NoError(t, err)
	ccbillPSP, err := svc.pspByKey(ctx, alpha, "ccbill-follow")
	require.NoError(t, err)

	// Seed incomplete history marks for both NMI and CCBill PSPs.
	markAt := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		q := database.Gen(ctx)
		for _, pid := range []uuid.UUID{nmiPSP.ID.UUID(), ccbillPSP.ID.UUID()} {
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: alpha.UUID(), PspID: pid, EventDomain: "history", WatermarkAt: markAt,
			}); err != nil {
				return err
			}
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: alpha.UUID(), PspID: pid, EventDomain: "history_rows", WatermarkAt: markAt,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	archivedNMI, err := svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &nmiPSP.Revision,
		Archived:         boolPtr(true),
		AllowLast:        true,
	})
	require.NoError(t, err)
	require.True(t, archivedNMI.Archived)
	require.False(t, archivedNMI.TakesNewPayments)
	// Verify Vault doc itself recorded TakesNewPayments = false (L11).
	set, err := svc.config.Reload(ctx, alpha)
	require.NoError(t, err)
	require.False(t, set.PSPs["nmi-follow"].Value.TakesNewPayments)

	archivedCCBill, err := svc.UpdatePSP(ctx, alpha, ccbillPSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &ccbillPSP.Revision,
		Archived:         boolPtr(true),
		AllowLast:        true,
	})
	require.NoError(t, err)

	// Unarchive NMI: must enqueue PSPCatchUpArgs, PSPTransactionsArgs, and PSPHistoryArgs.
	_, err = svc.UpdatePSP(ctx, alpha, archivedNMI.ID, billing.UpdatePSPParams{
		ExpectedRevision: &archivedNMI.Revision,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)

	// Unarchive CCBill: must enqueue PSPCatchUpArgs and CCBillHistoryArgs.
	_, err = svc.UpdatePSP(ctx, alpha, archivedCCBill.ID, billing.UpdatePSPParams{
		ExpectedRevision: &archivedCCBill.Revision,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)

	jobs := spyJobs.snapshot()
	var sawNMICatchUp, sawNMITxns, sawNMIHist, sawCCBillCatchUp, sawCCBillHist bool
	for _, j := range jobs {
		switch a := j.(type) {
		case jobargs.PSPCatchUpArgs:
			if a.PSPID == nmiPSP.ID.UUID() {
				sawNMICatchUp = true
			}
			if a.PSPID == ccbillPSP.ID.UUID() {
				sawCCBillCatchUp = true
			}
		case jobargs.PSPTransactionsArgs:
			if a.PSPID == nmiPSP.ID.UUID() {
				sawNMITxns = true
			}
		case jobargs.PSPHistoryArgs:
			if a.PSPID == nmiPSP.ID.UUID() {
				sawNMIHist = true
			}
		case jobargs.CCBillHistoryArgs:
			if a.PSPID == ccbillPSP.ID.UUID() {
				sawCCBillHist = true
			}
		}
	}
	require.True(t, sawNMICatchUp, "unarchiving NMI must enqueue PSPCatchUpArgs")
	require.True(t, sawNMITxns, "unarchiving NMI must enqueue PSPTransactionsArgs")
	require.True(t, sawNMIHist, "unarchiving NMI with incomplete history mark must enqueue PSPHistoryArgs")
	require.True(t, sawCCBillCatchUp, "unarchiving CCBill must enqueue PSPCatchUpArgs")
	require.True(t, sawCCBillHist, "unarchiving CCBill with incomplete history mark must enqueue CCBillHistoryArgs")

	// Transient River enqueue error after Vault commit must log-and-continue,
	// not fail the already-committed unarchive response.
	reArchived, err := svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
		Archived:  boolPtr(true),
		AllowLast: true,
	})
	require.NoError(t, err)
	database.SetRiverJobInserter(&failingRiverInserter{failErr: context.DeadlineExceeded})
	restoredOnErr, err := svc.UpdatePSP(ctx, alpha, reArchived.ID, billing.UpdatePSPParams{
		ExpectedRevision: &reArchived.Revision,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err, "transient job enqueue failure after Vault commit must not fail UpdatePSP")
	require.False(t, restoredOnErr.Archived)
}

func TestUpdatePSPUnarchiveResumesIncompleteVaultHydration(t *testing.T) {
	svc, database, src, alpha, _ := testSolanaPostgres(t)
	spyJobs := &spyRiverInserter{}
	database.SetRiverJobInserter(spyJobs)
	svc.jobs = database
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	_, err := src.PutPSP(ctx, alpha, "nmi-hydr-queued", merchantdocs.PSP{
		Rail:        "nmi",
		Environment: "test",
		AccountID:   "gw_hydr_queued",
		Secrets:     map[string]string{"security_key": "nmi_sec_hq"},
	}, 0)
	require.NoError(t, err)
	_, err = src.PutPSP(ctx, alpha, "nmi-hydr-done", merchantdocs.PSP{
		Rail:        "nmi",
		Environment: "test",
		AccountID:   "gw_hydr_done",
		Secrets:     map[string]string{"security_key": "nmi_sec_hd"},
	}, 0)
	require.NoError(t, err)
	_, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)

	queuedPSP, err := svc.pspByKey(ctx, alpha, "nmi-hydr-queued")
	require.NoError(t, err)
	donePSP, err := svc.pspByKey(ctx, alpha, "nmi-hydr-done")
	require.NoError(t, err)

	markAt := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		q := database.Gen(ctx)
		for _, tc := range []struct {
			pid   uuid.UUID
			state string
		}{
			{queuedPSP.ID.UUID(), jobargs.VaultHydrationQueued},
			{donePSP.ID.UUID(), jobargs.VaultHydrationDone},
		} {
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: alpha.UUID(), PspID: tc.pid, EventDomain: "history", WatermarkAt: markAt,
			}); err != nil {
				return err
			}
			if _, err := q.SetPSPVaultHydrationState(ctx, gen.SetPSPVaultHydrationStateParams{
				MerchantID: alpha.UUID(), PspID: tc.pid, State: tc.state,
			}); err != nil {
				return err
			}
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: alpha.UUID(), PspID: tc.pid, EventDomain: "history_rows", WatermarkAt: markAt,
			}); err != nil {
				return err
			}
			if _, err := q.SetPSPResidualSweepState(ctx, gen.SetPSPResidualSweepStateParams{
				MerchantID: alpha.UUID(), PspID: tc.pid, State: tc.state,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	archQueued, err := svc.UpdatePSP(ctx, alpha, queuedPSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &queuedPSP.Revision,
		Archived:         boolPtr(true),
		AllowLast:        true,
	})
	require.NoError(t, err)
	archDone, err := svc.UpdatePSP(ctx, alpha, donePSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &donePSP.Revision,
		Archived:         boolPtr(true),
		AllowLast:        true,
	})
	require.NoError(t, err)

	_, err = svc.UpdatePSP(ctx, alpha, archQueued.ID, billing.UpdatePSPParams{
		ExpectedRevision: &archQueued.Revision,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)
	_, err = svc.UpdatePSP(ctx, alpha, archDone.ID, billing.UpdatePSPParams{
		ExpectedRevision: &archDone.Revision,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)

	var resumedQueued, resumedDone bool
	var resumedResidualQueued, resumedResidualDone bool
	for _, j := range spyJobs.snapshot() {
		switch a := j.(type) {
		case jobargs.PSPVaultHydrationArgs:
			if a.PSPID == queuedPSP.ID.UUID() {
				resumedQueued = true
			}
			if a.PSPID == donePSP.ID.UUID() {
				resumedDone = true
			}
		case jobargs.PSPResidualSweepArgs:
			if a.PSPID == queuedPSP.ID.UUID() {
				resumedResidualQueued = true
			}
			if a.PSPID == donePSP.ID.UUID() {
				resumedResidualDone = true
			}
		}
	}
	require.True(t, resumedQueued, "unarchiving NMI PSP with incomplete vault hydration must enqueue PSPVaultHydrationArgs")
	require.False(t, resumedDone, "unarchiving NMI PSP with completed vault hydration must NOT re-enqueue PSPVaultHydrationArgs")
	require.True(t, resumedResidualQueued, "unarchiving NMI PSP with incomplete residual sweep must enqueue PSPResidualSweepArgs")
	require.False(t, resumedResidualDone, "unarchiving NMI PSP with completed residual sweep must NOT re-enqueue PSPResidualSweepArgs")
}

func TestUpdatePSPUnarchiveMissingVaultDocument(t *testing.T) {
	svc, database, src, alpha, _ := testSolanaPostgres(t)
	spyJobs := &spyRiverInserter{}
	database.SetRiverJobInserter(spyJobs)
	svc.jobs = database
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	// Seed a test NMI PSP in Vault and Postgres, then wipe Vault (simulating an
	// ephemeral dev Vault restart or an imported DB row without a Vault doc).
	_, err := src.PutPSP(ctx, alpha, "nmi-wiped", merchantdocs.PSP{
		Rail:        "nmi",
		Environment: "test",
		AccountID:   "gw_wiped_1",
		Secrets:     map[string]string{"security_key": "nmi_sec_before_wipe"},
	}, 0)
	require.NoError(t, err)
	_, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)

	original, err := svc.pspByKey(ctx, alpha, "nmi-wiped")
	require.NoError(t, err)

	// Record a pre-wipe credentials_validated_at so we verify missing-doc
	// unarchive clears stale validation state in Postgres.
	_, err = database.DataPool().Exec(ctx,
		`UPDATE billing.psps SET credentials_validated_at = now() WHERE merchant_id = $1 AND id = $2`,
		alpha.UUID(), original.ID.UUID())
	require.NoError(t, err)

	src.mu.Lock()
	delete(src.sets, alpha)
	src.mu.Unlock()
	_, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)

	missing, err := svc.GetPSP(ctx, alpha, original.ID)
	require.NoError(t, err)
	require.True(t, missing.Archived)
	require.Equal(t, int64(0), missing.Revision)

	// Non-unarchive edits and stale revisions are still refused.
	_, err = svc.UpdatePSP(ctx, alpha, missing.ID, billing.UpdatePSPParams{
		TakesNewPayments: boolPtr(true),
	})
	require.ErrorIs(t, err, ErrPSPNotFound)

	_, err = svc.UpdatePSP(ctx, alpha, missing.ID, billing.UpdatePSPParams{
		Archived: boolPtr(true),
	})
	require.ErrorIs(t, err, ErrPSPNotFound)

	staleRev := int64(3)
	_, err = svc.UpdatePSP(ctx, alpha, missing.ID, billing.UpdatePSPParams{
		ExpectedRevision: &staleRev,
		Archived:         boolPtr(false),
	})
	require.ErrorIs(t, err, ErrRevisionMismatch)

	// Restore invariants are enforced before recreating the Vault doc: flipping
	// alpha to live refuses restoring a test PSP without writing to Vault.
	_, err = database.DataPool().Exec(ctx, `UPDATE billing.merchants SET environment = 'live' WHERE id = $1`, alpha.UUID())
	require.NoError(t, err)
	zeroRev := int64(0)
	_, err = svc.UpdatePSP(ctx, alpha, missing.ID, billing.UpdatePSPParams{
		ExpectedRevision: &zeroRev,
		Archived:         boolPtr(false),
	})
	require.ErrorIs(t, err, ErrPSPEnvironmentRefused)
	loadedAfterRefusal, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.Empty(t, loadedAfterRefusal.PSPs, "refused missing-doc unarchive must not write a Vault doc")

	// Flip alpha back to test and unarchive at expected_revision=0.
	_, err = database.DataPool().Exec(ctx, `UPDATE billing.merchants SET environment = 'test' WHERE id = $1`, alpha.UUID())
	require.NoError(t, err)
	restored, err := svc.UpdatePSP(ctx, alpha, missing.ID, billing.UpdatePSPParams{
		ExpectedRevision: &zeroRev,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)
	require.Equal(t, original.ID, restored.ID)
	require.False(t, restored.Archived)
	require.False(t, restored.TakesNewPayments)
	require.Equal(t, int64(1), restored.Revision)
	require.False(t, restored.Credentials["security_key"].Configured)

	// Pre-wipe credentials_validated_at must be cleared since no secrets were restored.
	var validatedAt *time.Time
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		row, err := database.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: original.ID.UUID()})
		if err != nil {
			return err
		}
		validatedAt = row.CredentialsValidatedAt
		return nil
	}))
	require.Nil(t, validatedAt, "unarchiving a missing-doc PSP must clear stale credentials_validated_at")

	// Verify Vault now holds revision 1 and catch-up was enqueued.
	loadedAfterRestore, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	doc, ok := loadedAfterRestore.PSPs["nmi-wiped"]
	require.True(t, ok)
	require.Equal(t, int64(1), doc.Revision)
	require.False(t, doc.Value.Archived)
	require.False(t, doc.Value.TakesNewPayments)
	require.Equal(t, "gw_wiped_1", doc.Value.AccountID)

	var sawCatchUp bool
	for _, j := range spyJobs.snapshot() {
		if a, ok := j.(jobargs.PSPCatchUpArgs); ok && a.PSPID == original.ID.UUID() {
			sawCatchUp = true
		}
	}
	require.True(t, sawCatchUp, "unarchiving a missing-doc PSP must enqueue catch-up")

	// A superseded row with revision 0 still cannot be unarchived.
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		n, err := database.Gen(ctx).SupersedePSP(ctx, gen.SupersedePSPParams{MerchantID: alpha.UUID(), ID: original.ID.UUID()})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		return nil
	}))
	src.mu.Lock()
	delete(src.sets, alpha)
	src.mu.Unlock()
	_, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)

	_, err = svc.UpdatePSP(ctx, alpha, original.ID, billing.UpdatePSPParams{
		ExpectedRevision: &zeroRev,
		Archived:         boolPtr(false),
	})
	require.ErrorIs(t, err, ErrPSPNotFound)
}

func TestUpdatePSPUnarchiveMissingCCBillVaultDoc(t *testing.T) {
	svc, database, src, alpha, _ := testSolanaPostgres(t)
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	// Flip alpha to live since CCBill is live-only.
	_, err := database.DataPool().Exec(ctx, `UPDATE billing.merchants SET environment = 'live' WHERE id = $1`, alpha.UUID())
	require.NoError(t, err)

	customerID := uuid.New()
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, alpha.UUID(), customerID)
	require.NoError(t, err)
	productID := uuid.New()
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived, revision) VALUES ($1, $2, 'pro', 'Pro', 1, false, 1)`, productID, alpha.UUID())
	require.NoError(t, err)

	// 1. CCBill row with revision == 0 and recorded subscription subaccounts in rail_state.
	pspWithSubs := uuid.New()
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id)
		 VALUES ($1, $2, 'ccbill-subs', 'ccbill', 'live', '945281')`,
		pspWithSubs, alpha.UUID())
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.subscriptions (id, merchant_id, customer_id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id, rail_state)
		 VALUES ($1, $3, $4, $5, 'active', 'ccbill', 'provider', false, 'sub-a', $6, '{"client_subacc":"0002"}'::jsonb),
		        ($2, $3, $4, $5, 'active', 'ccbill', 'provider', false, 'sub-b', $6, '{"client_subacc":"0001"}'::jsonb)`,
		uuid.New(), uuid.New(), alpha.UUID(), customerID, productID, pspWithSubs)
	require.NoError(t, err)

	zeroRev := int64(0)
	restoredWithSubs, err := svc.UpdatePSP(ctx, alpha, billing.PSPID(pspWithSubs), billing.UpdatePSPParams{
		ExpectedRevision: &zeroRev,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)
	require.False(t, restoredWithSubs.Archived)
	require.False(t, restoredWithSubs.TakesNewPayments)
	require.Equal(t, int64(1), restoredWithSubs.Revision)
	require.Equal(t, []billing.CCBillSubaccount{
		{Subaccount: "0001", Default: true, SaltConfigured: false},
		{Subaccount: "0002", Default: false, SaltConfigured: false},
	}, restoredWithSubs.Subaccounts)
	require.True(t, restoredWithSubs.Credentials["webhook_token"].Configured)
	require.NotNil(t, restoredWithSubs.WebhookSecretRing)
	require.NotNil(t, restoredWithSubs.WebhookSecretRing.Current)
	require.Len(t, restoredWithSubs.WebhookSecretRing.Current.Value, 40)
	require.NoError(t, validateCredentialValue("ccbill", "webhook_token", restoredWithSubs.WebhookSecretRing.Current.Value))

	// 2. CCBill row with revision == 0 and no recorded subscriptions defaults to ["0000"].
	pspNoSubs := uuid.New()
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id)
		 VALUES ($1, $2, 'ccbill-empty', 'ccbill', 'live', '945282')`,
		pspNoSubs, alpha.UUID())
	require.NoError(t, err)

	restoredDefault, err := svc.UpdatePSP(ctx, alpha, billing.PSPID(pspNoSubs), billing.UpdatePSPParams{
		ExpectedRevision: &zeroRev,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)
	require.False(t, restoredDefault.Archived)
	require.False(t, restoredDefault.TakesNewPayments)
	require.Equal(t, int64(1), restoredDefault.Revision)
	require.Equal(t, []billing.CCBillSubaccount{
		{Subaccount: "0000", Default: true, SaltConfigured: false},
	}, restoredDefault.Subaccounts)
	require.True(t, restoredDefault.Credentials["webhook_token"].Configured)
	require.NotNil(t, restoredDefault.WebhookSecretRing)
	require.NotNil(t, restoredDefault.WebhookSecretRing.Current)
	require.Len(t, restoredDefault.WebhookSecretRing.Current.Value, 40)
	require.NoError(t, validateCredentialValue("ccbill", "webhook_token", restoredDefault.WebhookSecretRing.Current.Value))
	require.NotEqual(t, restoredWithSubs.WebhookSecretRing.Current.Value, restoredDefault.WebhookSecretRing.Current.Value)

	loaded, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.Contains(t, loaded.PSPs, "ccbill-subs")
	require.Contains(t, loaded.PSPs, "ccbill-empty")
	require.Equal(t, restoredWithSubs.WebhookSecretRing.Current.Value, loaded.PSPs["ccbill-subs"].Value.Secrets["webhook_token"])
	require.Equal(t, restoredDefault.WebhookSecretRing.Current.Value, loaded.PSPs["ccbill-empty"].Value.Secrets["webhook_token"])
}

func TestCCBillAutoWebhookTokenCreateAndUpdate(t *testing.T) {
	svc, _, src, alpha, _ := testSolanaPostgres(t)
	prober := &recordingCCBillProber{StaticRail: rails.StaticRailFor(models.RailCCBill)}
	svc.WithRails(rails.NewRegistry(prober))
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	// 1. CreatePSP for CCBill without webhook_token auto-generates a valid 40-char token
	//    and seeds both Secrets["webhook_token"] and WebhookSecretRing.Current.
	salt := "salt-auto-0000"
	createdAuto, err := svc.CreatePSP(ctx, alpha, billing.CreatePSPParams{
		Key:         "ccbill-auto",
		Rail:        billing.RailCCBill,
		Environment: billing.EnvironmentSandbox,
		PSPAccount:  billing.PSPAccount{ClientAccnum: "945300"},
		Subaccounts: []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true, Salt: &salt}},
		Credentials: map[string]string{
			"datalink_username": "dl_user",
			"datalink_password": "dl_pass",
		},
	})
	require.NoError(t, err)
	require.True(t, createdAuto.Credentials["webhook_token"].Configured)
	require.NotNil(t, createdAuto.WebhookSecretRing)
	require.NotNil(t, createdAuto.WebhookSecretRing.Current)
	autoToken := createdAuto.WebhookSecretRing.Current.Value
	require.Len(t, autoToken, 40)
	require.NoError(t, validateCredentialValue("ccbill", "webhook_token", autoToken))

	// Webhook verification immediately accepts the auto-generated token.
	tokens, err := svc.LoadCCBillWebhookTokens(ctx, alpha, createdAuto.ID.UUID())
	require.NoError(t, err)
	require.True(t, tokens.HasCurrent())
	_, ok := tokens.Ring.Verify(autoToken, tokens.Now)
	require.True(t, ok)

	// Repeating the same CreatePSP without webhook_token is idempotent and preserves the token.
	repeatedAuto, err := svc.CreatePSP(ctx, alpha, billing.CreatePSPParams{
		Key:         "ccbill-auto",
		Rail:        billing.RailCCBill,
		Environment: billing.EnvironmentSandbox,
		PSPAccount:  billing.PSPAccount{ClientAccnum: "945300"},
		Subaccounts: []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true, Salt: &salt}},
		Credentials: map[string]string{
			"datalink_username": "dl_user",
			"datalink_password": "dl_pass",
		},
	})
	require.NoError(t, err)
	require.Equal(t, createdAuto.ID, repeatedAuto.ID)
	require.Equal(t, autoToken, repeatedAuto.WebhookSecretRing.Current.Value)

	// 2. CreatePSP for CCBill WITH an explicit webhook_token preserves the caller's token.
	const explicitToken = "explicit-caller-ccbill-webhook-token-01234"
	createdExplicit, err := svc.CreatePSP(ctx, alpha, billing.CreatePSPParams{
		Key:         "ccbill-explicit",
		Rail:        billing.RailCCBill,
		Environment: billing.EnvironmentSandbox,
		PSPAccount:  billing.PSPAccount{ClientAccnum: "945301"},
		Subaccounts: []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true, Salt: &salt}},
		Credentials: map[string]string{
			"datalink_username": "dl_user",
			"datalink_password": "dl_pass",
			"webhook_token":     explicitToken,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, createdExplicit.WebhookSecretRing)
	require.NotNil(t, createdExplicit.WebhookSecretRing.Current)
	require.Equal(t, explicitToken, createdExplicit.WebhookSecretRing.Current.Value)

	// 3. Explicit ClearCredentials: ["webhook_token"] clears it without re-generating.
	cleared, err := svc.UpdatePSP(ctx, alpha, createdAuto.ID, billing.UpdatePSPParams{
		ExpectedRevision: &createdAuto.Revision,
		ClearCredentials: []string{"webhook_token"},
	})
	require.NoError(t, err)
	require.False(t, cleared.Credentials["webhook_token"].Configured)
	require.Nil(t, cleared.WebhookSecretRing)

	// 4. Archiving a tokenless CCBill PSP must NOT auto-generate a webhook_token.
	archivedTokenless, err := svc.UpdatePSP(ctx, alpha, cleared.ID, billing.UpdatePSPParams{
		ExpectedRevision: &cleared.Revision,
		Archived:         boolPtr(true),
	})
	require.NoError(t, err)
	require.True(t, archivedTokenless.Archived)
	require.False(t, archivedTokenless.Credentials["webhook_token"].Configured)
	require.Nil(t, archivedTokenless.WebhookSecretRing)

	// 5. Unarchiving that tokenless CCBill PSP auto-generates a new webhook_token.
	restoredToken, err := svc.UpdatePSP(ctx, alpha, archivedTokenless.ID, billing.UpdatePSPParams{
		ExpectedRevision: &archivedTokenless.Revision,
		Archived:         boolPtr(false),
	})
	require.NoError(t, err)
	require.False(t, restoredToken.Archived)
	require.True(t, restoredToken.Credentials["webhook_token"].Configured)
	require.NotNil(t, restoredToken.WebhookSecretRing)
	require.NotNil(t, restoredToken.WebhookSecretRing.Current)
	require.Len(t, restoredToken.WebhookSecretRing.Current.Value, 40)
	require.NotEqual(t, autoToken, restoredToken.WebhookSecretRing.Current.Value)

	// 6. Clearing webhook_token again and then saving an unrelated edit on the unarchived PSP
	//    auto-generates a webhook_token and persists it to Vault.
	clearedAgain, err := svc.UpdatePSP(ctx, alpha, restoredToken.ID, billing.UpdatePSPParams{
		ExpectedRevision: &restoredToken.Revision,
		ClearCredentials: []string{"webhook_token"},
	})
	require.NoError(t, err)
	require.False(t, clearedAgain.Credentials["webhook_token"].Configured)
	require.Nil(t, clearedAgain.WebhookSecretRing)

	savedEdit, err := svc.UpdatePSP(ctx, alpha, clearedAgain.ID, billing.UpdatePSPParams{
		ExpectedRevision: &clearedAgain.Revision,
		TakesNewPayments: boolPtr(true),
	})
	require.NoError(t, err)
	require.True(t, savedEdit.TakesNewPayments)
	require.True(t, savedEdit.Credentials["webhook_token"].Configured)
	require.NotNil(t, savedEdit.WebhookSecretRing)
	require.NotNil(t, savedEdit.WebhookSecretRing.Current)
	require.Len(t, savedEdit.WebhookSecretRing.Current.Value, 40)
	require.NoError(t, validateCredentialValue("ccbill", "webhook_token", savedEdit.WebhookSecretRing.Current.Value))

	loaded, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.Equal(t, savedEdit.WebhookSecretRing.Current.Value, loaded.PSPs["ccbill-auto"].Value.Secrets["webhook_token"])
}
