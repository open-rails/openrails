//go:build integration

package merchants

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func testSolanaPostgres(t *testing.T) (*Service, *db.DB, *memWritableSource, billing.MerchantID, billing.MerchantID) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "merchants_sol_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	pool := database.DataPool()

	src := newMemWritableSource()
	cache := merchantdocs.NewCache(logger, src)
	t.Cleanup(cache.Close)

	admissions := destructive.NewAdmissions(database, clockwork.NewRealClock(), destructive.ProviderOperations{})
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	require.NoError(t, cache.SetDestructiveAdmissions(admissions, key))

	svc, err := NewService(logger, pool, cache, &billing.Config{})
	require.NoError(t, err)
	svc.WithRails(rails.DefaultStatic())
	cache.SetRecord(svc.RecordConfigWrite)
	cache.SetSync(svc.SyncConfig)

	alphaID := billing.MerchantID(uuid.New())
	betaID := billing.MerchantID(uuid.New())
	for _, m := range []struct {
		id   billing.MerchantID
		slug string
	}{
		{alphaID, "alpha-" + uuid.NewString()[:8]},
		{betaID, "beta-" + uuid.NewString()[:8]},
	} {
		_, err := pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, environment, status) VALUES ($1, $2, 'test', 'active')`, m.id.UUID(), m.slug)
		require.NoError(t, err)
		_, err = src.PutMerchant(ctx, m.id, merchantdocs.Merchant{DisplayName: m.slug}, 0)
		require.NoError(t, err)
	}
	return svc, database, src, alphaID, betaID
}

func countIncidentsByType(t *testing.T, ctx context.Context, database *db.DB, mid billing.MerchantID, incidentType string) int {
	t.Helper()
	var n int
	err := database.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		return database.Pool().QueryRow(ctx,
			`SELECT count(*) FROM `+database.DataPool().Schema()+`.incidents WHERE merchant_id = $1 AND type = $2`,
			mid.UUID(), incidentType).Scan(&n)
	})
	require.NoError(t, err)
	return n
}

func TestUpdatePSPSolanaTreasuryEndToEnd(t *testing.T) {
	svc, database, src, alpha, beta := testSolanaPostgres(t)
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	// Seed Solana PSP on alpha with TakesNewPayments=true.
	created, err := svc.CreatePSP(ctx, alpha, billing.CreatePSPParams{
		Key:         "solana",
		Rail:        billing.RailSolana,
		Environment: billing.EnvironmentDevnet,
		PSPAccount:  billing.PSPAccount{Treasury: testSolanaTreasuryA},
	})
	require.NoError(t, err)
	require.Equal(t, testSolanaTreasuryA, created.Treasury)
	require.False(t, created.TakesNewPayments)

	takesOn := true
	active, err := svc.UpdatePSP(ctx, alpha, created.ID, billing.UpdatePSPParams{
		ExpectedRevision: &created.Revision,
		TakesNewPayments: &takesOn,
	})
	require.NoError(t, err)
	require.True(t, active.TakesNewPayments)
	require.Equal(t, created.ID, active.ID)

	// Record BOTH a historical payment AND an active Solana subscription bound
	// to the original Solana PSP row.
	histCustomerID := uuid.New()
	histProductID := uuid.New()
	histInvoiceID := uuid.New()
	histPaymentID := uuid.New()
	activeSubID := uuid.New()
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		schema := database.DataPool().Schema()
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.customers (id, merchant_id, issuer, key) VALUES ($1, $2, 'test', 'cust_hist_1')`,
			histCustomerID, alpha.UUID()); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.products (id, merchant_id, key, display_name, tier_rank, archived)
			 VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
			histProductID, alpha.UUID()); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (id, merchant_id, customer_id, product_id, psp_id, status, rail, collection_policy, card_subscription, rail_subscription_id)
			 VALUES ($1, $2, $3, $4, $5, 'active', 'solana', 'engine', false, 'sol-sub-1')`,
			activeSubID, alpha.UUID(), histCustomerID, histProductID, active.ID.UUID()); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.invoices (id, merchant_id, customer_id, origin, status, currency, subtotal, total, number, finalized_at, payment_status, collection_method)
			 VALUES ($1, $2, $3, 'checkout', 'open', 'USD', 1000, 1000, 1, now(), 'requires_payment_method', 'charge_automatically')`,
			histInvoiceID, alpha.UUID(), histCustomerID); err != nil {
			return err
		}
		_, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.payments (id, merchant_id, customer_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at)
			 VALUES ($1, $2, $3, $4, $5, 'rail', 'solana', 'sig-hist-1', 1000, 'USD', now())`,
			histPaymentID, alpha.UUID(), histCustomerID, histInvoiceID, active.ID.UUID())
		return err
	})
	require.NoError(t, err)

	// 1. Rotate Solana treasury to a new valid base58 pubkey.
	rotated, err := svc.UpdatePSP(ctx, alpha, active.ID, billing.UpdatePSPParams{
		ExpectedRevision: &active.Revision,
		Treasury:         strPtr(testSolanaTreasuryB),
	})
	require.NoError(t, err)
	require.Equal(t, "solana", rotated.Key)
	require.Equal(t, billing.RailSolana, rotated.Rail)
	require.Equal(t, billing.EnvironmentDevnet, rotated.Environment)
	require.Equal(t, testSolanaTreasuryB, rotated.Treasury)
	require.NotEqual(t, active.ID, rotated.ID, "rotating treasury produces a new PSP identity")
	require.True(t, rotated.TakesNewPayments, "takes_new_payments is preserved across treasury edit")
	require.False(t, rotated.Archived)
	require.Equal(t, active.Revision+1, rotated.Revision)

	// Verify old PSP row is superseded (archived/takes_new_payments=false) and historical payment remains bound to it.
	oldAfter, err := svc.GetPSP(ctx, alpha, active.ID)
	require.NoError(t, err)
	require.Equal(t, testSolanaTreasuryA, oldAfter.Treasury)
	require.True(t, oldAfter.Archived)
	require.False(t, oldAfter.TakesNewPayments)

	var boundPSPID uuid.UUID
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		return database.Pool().QueryRow(ctx,
			`SELECT psp_id FROM `+database.DataPool().Schema()+`.payments WHERE merchant_id = $1 AND id = $2`,
			alpha.UUID(), histPaymentID).Scan(&boundPSPID)
	})
	require.NoError(t, err)
	require.Equal(t, active.ID.UUID(), boundPSPID, "historical payment remains tied to superseded PSP")

	// Verify NO config.psp_key_moved incident AND NO config.invalid / undeclared_account
	// warnings even though an active Solana subscription is still bound to treasury A.
	require.Equal(t, 0, countIncidentsByType(t, ctx, database, alpha, incidents.ConfigPSPKeyMoved),
		"intentional UpdatePSP treasury edit must not raise config.psp_key_moved")
	require.Equal(t, 0, countIncidentsByType(t, ctx, database, alpha, incidents.ConfigInvalid),
		"active Solana subscription on superseded treasury must not raise config.invalid")
	servedAfterRotate, err := svc.config.Get(ctx, alpha)
	require.NoError(t, err)
	require.Empty(t, servedAfterRotate.Undeclared,
		"Solana superseded PSP with active subscriptions must not be flagged undeclared")

	// 2. Same treasury value is a clean no-op (no Vault revision bump, same ID).
	noop, err := svc.UpdatePSP(ctx, alpha, rotated.ID, billing.UpdatePSPParams{
		ExpectedRevision: &rotated.Revision,
		Treasury:         strPtr("  " + testSolanaTreasuryB + "  "),
	})
	require.NoError(t, err)
	require.Equal(t, rotated.ID, noop.ID)
	require.Equal(t, rotated.Revision, noop.Revision)
	require.Equal(t, testSolanaTreasuryB, noop.Treasury)

	// 3. Invalid base58 address rejected (400) without mutating Vault.
	_, err = svc.UpdatePSP(ctx, alpha, rotated.ID, billing.UpdatePSPParams{
		ExpectedRevision: &rotated.Revision,
		Treasury:         strPtr("not-valid-base58"),
	})
	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, billing.CodeInvalidParam, ae.Code)
	require.Equal(t, "treasury", ae.Param)
	setAfterInvalid, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.Equal(t, rotated.Revision, setAfterInvalid.PSPs["solana"].Revision)
	require.Equal(t, testSolanaTreasuryB, setAfterInvalid.PSPs["solana"].Value.AccountID)

	// 4. Stale ExpectedRevision rejected (409) without mutating Vault.
	staleRev := rotated.Revision - 1
	_, err = svc.UpdatePSP(ctx, alpha, rotated.ID, billing.UpdatePSPParams{
		ExpectedRevision: &staleRev,
		Treasury:         strPtr(testSolanaTreasuryC),
	})
	require.ErrorIs(t, err, ErrRevisionMismatch)
	setAfterStale, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.Equal(t, rotated.Revision, setAfterStale.PSPs["solana"].Revision)
	require.Equal(t, testSolanaTreasuryB, setAfterStale.PSPs["solana"].Value.AccountID)

	// 5. Cross-merchant collision rejected (409) without mutating Vault.
	_, err = svc.CreatePSP(ctx, beta, billing.CreatePSPParams{
		Key:         "solana",
		Rail:        billing.RailSolana,
		Environment: billing.EnvironmentDevnet,
		PSPAccount:  billing.PSPAccount{Treasury: testSolanaTreasuryC},
	})
	require.NoError(t, err)

	_, err = svc.UpdatePSP(ctx, alpha, rotated.ID, billing.UpdatePSPParams{
		ExpectedRevision: &rotated.Revision,
		Treasury:         strPtr(testSolanaTreasuryC),
	})
	require.ErrorIs(t, err, ErrPSPExists)
	setAfterCross, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.Equal(t, rotated.Revision, setAfterCross.PSPs["solana"].Revision)
	require.Equal(t, testSolanaTreasuryB, setAfterCross.PSPs["solana"].Value.AccountID)

	// 6. Duplicate-label collision on same merchant rejected (409) without mutating Vault.
	const testSolanaTreasuryD = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"
	_, err = svc.CreatePSP(ctx, alpha, billing.CreatePSPParams{
		Key:         "solana-backup",
		Rail:        billing.RailSolana,
		Environment: billing.EnvironmentDevnet,
		PSPAccount:  billing.PSPAccount{Treasury: testSolanaTreasuryD},
	})
	require.NoError(t, err)

	_, err = svc.UpdatePSP(ctx, alpha, rotated.ID, billing.UpdatePSPParams{
		ExpectedRevision: &rotated.Revision,
		Treasury:         strPtr(testSolanaTreasuryD),
	})
	require.ErrorIs(t, err, ErrPSPExists)
	setAfterDup, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.Equal(t, rotated.Revision, setAfterDup.PSPs["solana"].Revision)

	// 7. Passing treasury on non-Solana PSPs (NMI, Stripe, CCBill) rejected (400) without mutating Vault.
	for _, nonSolana := range []struct {
		key string
		doc merchantdocs.PSP
	}{
		{key: "nmi", doc: merchantdocs.PSP{Rail: "nmi", Environment: "test", AccountID: "579145", Secrets: map[string]string{"security_key": "nmi-test-key"}}},
		{key: "stripe", doc: merchantdocs.PSP{Rail: "stripe", Environment: "test", AccountID: "acct_test123", Secrets: map[string]string{"secret_key": "sk_test_123"}}},
		{key: "ccbill", doc: merchantdocs.PSP{Rail: "ccbill", Environment: "sandbox", AccountID: "999999", Settings: map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"}, Secrets: map[string]string{"salt.0000": "test-salt-value"}}},
	} {
		_, err = src.PutPSP(ctx, alpha, nonSolana.key, nonSolana.doc, 0)
		require.NoError(t, err)
	}
	_, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)
	for _, key := range []string{"nmi", "stripe", "ccbill"} {
		psp, err := svc.pspByKey(ctx, alpha, key)
		require.NoError(t, err)
		_, err = svc.UpdatePSP(ctx, alpha, psp.ID, billing.UpdatePSPParams{
			ExpectedRevision: &psp.Revision,
			Treasury:         strPtr(testSolanaTreasuryA),
		})
		ae = nil
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "treasury", ae.Param)
		after, err := src.Load(ctx, alpha)
		require.NoError(t, err)
		require.Equal(t, psp.Revision, after.PSPs[key].Revision)
	}

	// 8. Rotating back to the original treasury on the same key and network works cleanly.
	reverted, err := svc.UpdatePSP(ctx, alpha, rotated.ID, billing.UpdatePSPParams{
		ExpectedRevision: &rotated.Revision,
		Treasury:         strPtr(testSolanaTreasuryA),
	})
	require.NoError(t, err)
	require.Equal(t, active.ID, reverted.ID)
	require.Equal(t, testSolanaTreasuryA, reverted.Treasury)
	require.False(t, reverted.Archived)
	require.True(t, reverted.TakesNewPayments)
	require.Equal(t, 0, countIncidentsByType(t, ctx, database, alpha, incidents.ConfigPSPKeyMoved))

	// 9. Same-key Solana network mismatch (superseded row under SAME key "solana"
	// on testnet vs active devnet "solana") is refused with 400 invalid_param before mutating Vault.
	const testSolanaTreasuryE = "DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263"
	testnetID := PspID("solana", "testnet", testSolanaTreasuryE)
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		_, err := database.Pool().Exec(ctx,
			`INSERT INTO `+database.DataPool().Schema()+`.psps (id, merchant_id, key, rail, environment, account_id, superseded_at)
			 VALUES ($1, $2, 'solana', 'solana', 'testnet', $3, now())`,
			testnetID, alpha.UUID(), testSolanaTreasuryE)
		return err
	})
	require.NoError(t, err)

	_, err = svc.UpdatePSP(ctx, alpha, reverted.ID, billing.UpdatePSPParams{
		ExpectedRevision: &reverted.Revision,
		Treasury:         strPtr(testSolanaTreasuryE),
	})
	ae = nil
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, billing.CodeInvalidParam, ae.Code)
	require.Equal(t, "treasury", ae.Param)
	afterNetCheck, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.Equal(t, reverted.Revision, afterNetCheck.PSPs["solana"].Revision)
	require.Equal(t, testSolanaTreasuryA, afterNetCheck.PSPs["solana"].Value.AccountID)

	// 10. Cross-replica durable suppression: simulate Replica 1 recording an API
	// write in billing.merchant_config_changes (without running SyncConfig), then
	// a brand-new Service instance (Replica 2, zero shared memory) performing
	// SyncConfig -> supersedes cleanly with 0 config.psp_key_moved incidents.
	const testSolanaTreasuryF = "JUPyiwrYJFskUPiHa7hkeR8VUtAeFoSYbKedZNsDvCN"
	beforeReplica, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	nextDoc := clonePSP(beforeReplica.PSPs["solana"].Value)
	nextDoc.AccountID = testSolanaTreasuryF
	err = svc.RecordConfigWrite(ctx, alpha, merchantdocs.PSPDoc("solana"), beforeReplica, nextDoc, func() (int64, error) {
		w, err := src.PutPSP(ctx, alpha, "solana", nextDoc, beforeReplica.PSPs["solana"].Revision)
		return w.Revision, err
	})
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	replicaCache := merchantdocs.NewCache(logger, src)
	t.Cleanup(replicaCache.Close)
	replicaSvc, err := NewService(logger, database.DataPool(), replicaCache, &billing.Config{})
	require.NoError(t, err)
	replicaSvc.WithRails(rails.DefaultStatic())
	replicaCache.SetSync(replicaSvc.SyncConfig)

	loadedReplica, err := replicaCache.Reload(ctx, alpha)
	require.NoError(t, err)
	require.Equal(t, testSolanaTreasuryF, loadedReplica.PSPs["solana"].Value.AccountID)
	require.Equal(t, 0, countIncidentsByType(t, ctx, database, alpha, incidents.ConfigPSPKeyMoved),
		"fresh replica syncing a recorded API treasury edit must not raise config.psp_key_moved")

	// 11. Out-of-band Vault edit (bypassing RecordConfigWrite) STILL raises config.psp_key_moved.
	const testSolanaTreasuryG = "mSoLzYCxHdYgdzU16g5QSh3i5K3z3KZK7ytfqcJm7So"
	oobDoc := clonePSP(loadedReplica.PSPs["solana"].Value)
	oobDoc.AccountID = testSolanaTreasuryG
	_, err = src.PutPSP(ctx, alpha, "solana", oobDoc, loadedReplica.PSPs["solana"].Revision)
	require.NoError(t, err)
	_, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)
	require.Equal(t, 1, countIncidentsByType(t, ctx, database, alpha, incidents.ConfigPSPKeyMoved),
		"out-of-band Vault edit must still raise config.psp_key_moved")
}

func TestCreatePSPRollsBackWhenSyncRefusesConcurrentClaim(t *testing.T) {
	svc, database, src, alpha, beta := testSolanaPostgres(t)
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	var raced atomic.Bool
	svc.config.SetSync(func(syncCtx context.Context, id billing.MerchantID, previous, loaded merchantdocs.Set) (merchantdocs.Set, error) {
		if id == alpha && loaded.PSPs["wallet"].Value.AccountID == testSolanaTreasuryA && raced.CompareAndSwap(false, true) {
			if _, err := database.DataPool().Exec(syncCtx,
				`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id)
				 VALUES ($1, $2, 'wallet', 'solana', 'devnet', $3)`,
				PspID("solana", "devnet", testSolanaTreasuryA), beta.UUID(), testSolanaTreasuryA); err != nil {
				return previous, err
			}
		}
		return svc.SyncConfig(syncCtx, id, previous, loaded)
	})
	req := billing.CreatePSPParams{
		Key: "wallet", Rail: billing.RailSolana, Environment: billing.EnvironmentDevnet,
		PSPAccount: billing.PSPAccount{Treasury: testSolanaTreasuryA},
	}
	_, err := svc.CreatePSP(ctx, alpha, req)
	require.True(t, raced.Load())
	require.ErrorIs(t, err, ErrPSPExists)
	stored, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.NotContains(t, stored.PSPs, req.Key)

	req.Treasury = testSolanaTreasuryB
	created, err := svc.CreatePSP(ctx, alpha, req)
	require.NoError(t, err)
	require.Equal(t, billing.ConfigurationApplied, created.ApplicationStatus)
	require.Equal(t, testSolanaTreasuryB, created.Treasury)
}

func TestUpdatePSPSolanaTreasuryRollbackOnConcurrentClaim(t *testing.T) {
	svc, database, src, alpha, beta := testSolanaPostgres(t)
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	created, err := svc.CreatePSP(ctx, alpha, billing.CreatePSPParams{
		Key:         "solana",
		Rail:        billing.RailSolana,
		Environment: billing.EnvironmentDevnet,
		PSPAccount:  billing.PSPAccount{Treasury: testSolanaTreasuryA},
	})
	require.NoError(t, err)

	// Inject a concurrent race hook: the moment alpha writes testSolanaTreasuryB
	// into Vault and SyncConfig starts, beta claims testSolanaTreasuryB in Postgres
	// right before alpha's SyncConfig runs.
	var raced atomic.Bool
	svc.config.SetSync(func(syncCtx context.Context, id billing.MerchantID, previous, loaded merchantdocs.Set) (merchantdocs.Set, error) {
		if id == alpha && loaded.PSPs["solana"].Value.AccountID == testSolanaTreasuryB && raced.CompareAndSwap(false, true) {
			betaPSPID := PspID("solana", "devnet", testSolanaTreasuryB)
			if _, err := database.Pool().Exec(syncCtx,
				`INSERT INTO `+database.DataPool().Schema()+`.psps (id, merchant_id, key, rail, environment, account_id)
				 VALUES ($1, $2, 'solana', 'solana', 'devnet', $3)`,
				betaPSPID, beta.UUID(), testSolanaTreasuryB); err != nil {
				return previous, err
			}
		}
		return svc.SyncConfig(syncCtx, id, previous, loaded)
	})

	_, err = svc.UpdatePSP(ctx, alpha, created.ID, billing.UpdatePSPParams{
		ExpectedRevision: &created.Revision,
		Treasury:         strPtr(testSolanaTreasuryB),
	})
	require.ErrorIs(t, err, ErrPSPExists, "concurrent cross-merchant rejection maps to 409 ErrPSPExists")
	require.True(t, raced.Load())

	// Verify Vault was compensated back to testSolanaTreasuryA (NOT poisoned at R+1)
	// and Rejected is empty.
	stored, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	require.Equal(t, testSolanaTreasuryA, stored.PSPs["solana"].Value.AccountID,
		"compensating rollback must restore original treasury in Vault")
	served, err := svc.config.Get(ctx, alpha)
	require.NoError(t, err)
	require.Empty(t, served.Rejected, "compensating rollback must clear rejected state")
	require.Equal(t, stored.PSPs["solana"].Revision, served.PSPs["solana"].Revision,
		"served revision must match Vault revision so subsequent edits do not fail with revision_mismatch")

	// Verify a subsequent legitimate edit succeeds cleanly without 409 revision_mismatch!
	refreshed, err := svc.GetPSP(ctx, alpha, created.ID)
	require.NoError(t, err)
	rotated, err := svc.UpdatePSP(ctx, alpha, refreshed.ID, billing.UpdatePSPParams{
		ExpectedRevision: &refreshed.Revision,
		Treasury:         strPtr(testSolanaTreasuryC),
	})
	require.NoError(t, err)
	require.Equal(t, testSolanaTreasuryC, rotated.Treasury)
}

func TestMoveLabelsDurableSuppressionAndGuardedSupersede(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("recorded non-reload Solana treasury edit suppresses config.psp_key_moved", func(t *testing.T) {
		_, database, _, mid, _ := testSolanaPostgres(t)
		ctx := t.Context()
		oldID := PspID("solana", "devnet", testSolanaTreasuryA)
		oldRow := gen.BillingPsp{
			ID:          oldID,
			MerchantID:  mid.UUID(),
			Key:         "solana",
			Rail:        "solana",
			Environment: "devnet",
			AccountID:   testSolanaTreasuryA,
		}
		nextDoc := merchantdocs.PSP{Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryB}
		labels := map[pspIdentity]string{docIdentity(nextDoc): "solana"}
		docs := map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"solana": {Revision: 2, Value: nextDoc},
		}

		changes, err := json.Marshal(map[string]any{
			"version":  1,
			"revision": 2,
			"fields": map[string]any{
				"treasury": map[string]any{
					"before": testSolanaTreasuryA,
					"after":  testSolanaTreasuryB,
				},
			},
		})
		require.NoError(t, err)

		require.NoError(t, database.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
			schema := database.DataPool().Schema()
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'solana', 'solana', 'devnet', $3)`,
				oldID, mid.UUID(), testSolanaTreasuryA); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.merchant_config_changes (merchant_id, actor, source, object_type, object_id, action, changes)
				 VALUES ($1, 'staff:op', 'api', 'psp', 'solana', 'update', $2)`,
				mid.UUID(), changes); err != nil {
				return err
			}
			return moveLabels(ctx, logger, gen.New(tx), mid, []gen.BillingPsp{oldRow}, labels, docs)
		}))

		var superseded bool
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT superseded_at IS NOT NULL FROM billing.psps WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), oldID).Scan(&superseded))
		require.True(t, superseded)
		require.Equal(t, 0, countIncidentsByType(t, ctx, database, mid, incidents.ConfigPSPKeyMoved),
			"durable API treasury edit must not raise config.psp_key_moved")
	})

	t.Run("unrecorded out-of-band Solana move still raises config.psp_key_moved", func(t *testing.T) {
		_, database, _, mid, _ := testSolanaPostgres(t)
		ctx := t.Context()
		oldID := PspID("solana", "devnet", testSolanaTreasuryA)
		oldRow := gen.BillingPsp{
			ID:          oldID,
			MerchantID:  mid.UUID(),
			Key:         "solana",
			Rail:        "solana",
			Environment: "devnet",
			AccountID:   testSolanaTreasuryA,
		}
		nextDoc := merchantdocs.PSP{Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryB}
		labels := map[pspIdentity]string{docIdentity(nextDoc): "solana"}
		docs := map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"solana": {Revision: 2, Value: nextDoc},
		}

		require.NoError(t, database.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
			schema := database.DataPool().Schema()
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'solana', 'solana', 'devnet', $3)`,
				oldID, mid.UUID(), testSolanaTreasuryA); err != nil {
				return err
			}
			return moveLabels(ctx, logger, gen.New(tx), mid, []gen.BillingPsp{oldRow}, labels, docs)
		}))

		var superseded bool
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT superseded_at IS NOT NULL FROM billing.psps WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), oldID).Scan(&superseded))
		require.True(t, superseded)
		require.Equal(t, 1, countIncidentsByType(t, ctx, database, mid, incidents.ConfigPSPKeyMoved),
			"out-of-band move must still raise config.psp_key_moved")
	})

	t.Run("already superseded row (0 rows affected) does not double-report move", func(t *testing.T) {
		_, database, _, mid, _ := testSolanaPostgres(t)
		ctx := t.Context()
		oldID := PspID("solana", "devnet", testSolanaTreasuryA)
		// Stale in-memory snapshot with SupersededAt == nil simulating a concurrent
		// replica racing after another replica already set superseded_at in Postgres.
		staleRow := gen.BillingPsp{
			ID:          oldID,
			MerchantID:  mid.UUID(),
			Key:         "solana",
			Rail:        "solana",
			Environment: "devnet",
			AccountID:   testSolanaTreasuryA,
		}
		nextDoc := merchantdocs.PSP{Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryB}
		labels := map[pspIdentity]string{docIdentity(nextDoc): "solana"}
		docs := map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"solana": {Revision: 2, Value: nextDoc},
		}

		require.NoError(t, database.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
			schema := database.DataPool().Schema()
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id, superseded_at)
				 VALUES ($1, $2, 'solana', 'solana', 'devnet', $3, now())`,
				oldID, mid.UUID(), testSolanaTreasuryA); err != nil {
				return err
			}
			return moveLabels(ctx, logger, gen.New(tx), mid, []gen.BillingPsp{staleRow}, labels, docs)
		}))

		require.Equal(t, 0, countIncidentsByType(t, ctx, database, mid, incidents.ConfigPSPKeyMoved),
			"concurrent replica losing SupersedePSP guard must not raise incident")
	})

	t.Run("non-Solana rail never suppresses config.psp_key_moved", func(t *testing.T) {
		_, database, _, mid, _ := testSolanaPostgres(t)
		ctx := t.Context()
		ccbillID := PspID("ccbill", "sandbox", "999999")
		ccbillOld := gen.BillingPsp{
			ID:          ccbillID,
			MerchantID:  mid.UUID(),
			Key:         "ccbill",
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "999999",
		}
		ccbillNext := merchantdocs.PSP{Rail: "ccbill", Environment: "sandbox", AccountID: "999998"}
		ccbillLabels := map[pspIdentity]string{docIdentity(ccbillNext): "ccbill"}
		ccbillDocs := map[string]merchantdocs.Doc[merchantdocs.PSP]{"ccbill": {Revision: 2, Value: ccbillNext}}

		changes, err := json.Marshal(map[string]any{
			"version":  1,
			"revision": 2,
			"fields": map[string]any{
				"treasury": map[string]any{
					"before": "999999",
					"after":  "999998",
				},
			},
		})
		require.NoError(t, err)

		require.NoError(t, database.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
			schema := database.DataPool().Schema()
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id)
				 VALUES ($1, $2, 'ccbill', 'ccbill', 'sandbox', '999999')`,
				ccbillID, mid.UUID()); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.merchant_config_changes (merchant_id, actor, source, object_type, object_id, action, changes)
				 VALUES ($1, 'staff:op', 'api', 'psp', 'ccbill', 'update', $2)`,
				mid.UUID(), changes); err != nil {
				return err
			}
			return moveLabels(ctx, logger, gen.New(tx), mid, []gen.BillingPsp{ccbillOld}, ccbillLabels, ccbillDocs)
		}))

		require.Equal(t, 1, countIncidentsByType(t, ctx, database, mid, incidents.ConfigPSPKeyMoved),
			"non-Solana rail must always raise config.psp_key_moved")
	})
}

func TestUndeclaredBillingSkipsSolana(t *testing.T) {
	_, database, _, mid, _ := testSolanaPostgres(t)
	ctx := t.Context()

	solanaID := PspID("solana", "devnet", testSolanaTreasuryA)
	nmiID := PspID("nmi", "test", "579145")
	custID := uuid.New()
	prodID := uuid.New()

	var out map[string]string
	require.NoError(t, database.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
		schema := database.DataPool().Schema()
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.psps (id, merchant_id, key, rail, environment, account_id, superseded_at)
			 VALUES ($1, $2, 'solana', 'solana', 'devnet', $3, now()),
			        ($4, $2, 'nmi', 'nmi', 'test', '579145', now())`,
			solanaID, mid.UUID(), testSolanaTreasuryA, nmiID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.customers (id, merchant_id, key) VALUES ($1, $2, 'cust_undec')`,
			custID, mid.UUID()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.products (id, merchant_id, key, display_name, tier_rank, archived)
			 VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
			prodID, mid.UUID()); err != nil {
			return err
		}
		// Active subscriptions on BOTH the superseded Solana PSP and the superseded NMI PSP.
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (id, merchant_id, customer_id, product_id, psp_id, status, rail, collection_policy, card_subscription, rail_subscription_id)
			 VALUES ($1, $2, $3, $4, $5, 'active', 'solana', 'engine', false, 'sol-sub-undec'),
			        ($6, $2, $3, $4, $7, 'active', 'nmi', 'nmi_schedule', true, 'nmi-sub-undec')`,
			uuid.New(), mid.UUID(), custID, prodID, solanaID, uuid.New(), nmiID); err != nil {
			return err
		}

		nextSolana := merchantdocs.PSP{Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryB}
		labels := map[pspIdentity]string{docIdentity(nextSolana): "solana"}
		rows := []gen.BillingPsp{
			{ID: solanaID, MerchantID: mid.UUID(), Key: "solana", Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryA},
			{ID: nmiID, MerchantID: mid.UUID(), Key: "nmi", Rail: "nmi", Environment: "test", AccountID: "579145"},
		}
		var err error
		out, err = undeclaredBilling(ctx, gen.New(tx), mid, rows, labels)
		return err
	}))

	require.NotContains(t, out, merchantdocs.UndeclaredAccount("solana", testSolanaTreasuryA),
		"Solana superseded PSPs must not trigger undeclared_account warnings")
	require.Contains(t, out, merchantdocs.UndeclaredAccount("nmi", "579145"),
		"non-Solana superseded PSPs with active subscriptions must trigger undeclared_account warnings")
}
