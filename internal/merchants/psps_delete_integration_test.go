//go:build integration

package merchants

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestDeletePSPUnusedAndHistoryGuard(t *testing.T) {
	svc, database, src, alpha, _ := testSolanaPostgres(t)
	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	// Create three unused Solana devnet PSPs to test clean deletion, subscription guard,
	// payment guard, and webhook guard.
	input := billing.CreatePSPParams{
		Key:         "sol-unused",
		Rail:        billing.RailSolana,
		Environment: billing.EnvironmentDevnet,
		PSPAccount:  billing.PSPAccount{Treasury: testSolanaTreasuryA},
	}
	unused, err := svc.CreatePSP(ctx, alpha, input)
	require.NoError(t, err)
	require.True(t, unused.Deletable, "newly created PSP with zero history must report Deletable=true")

	withSub, err := svc.CreatePSP(ctx, alpha, billing.CreatePSPParams{
		Key:         "sol-with-sub",
		Rail:        billing.RailSolana,
		Environment: billing.EnvironmentDevnet,
		PSPAccount:  billing.PSPAccount{Treasury: testSolanaTreasuryB},
	})
	require.NoError(t, err)
	require.True(t, withSub.Deletable)

	// Seed operational scaffolding (psp_sync_state with watermarks, incidents) on unused PSP:
	// these must NOT block deletion and must be cleaned up inside DeletePSP.
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		schema := database.DataPool().Schema()
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, events_watermark_at) VALUES ($1, $2, $3, $3)`,
			alpha.UUID(), unused.ID.UUID(), now); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.incidents (merchant_id, type, rail, psp_id, subject, severity, state, needs_person)
			 VALUES ($1, 'config.invalid', 'solana', $2, 'psp:test', 'medium', 'open', false)`,
			alpha.UUID(), unused.ID.UUID()); err != nil {
			return err
		}
		return nil
	})
	require.NoError(t, err)

	// Unused PSP with operational scaffolding still reports Deletable=true in GetPSP and ListPSPs.
	gotUnused, err := svc.GetPSP(ctx, alpha, unused.ID)
	require.NoError(t, err)
	require.True(t, gotUnused.Deletable)

	page, err := svc.ListPSPs(ctx, alpha, billing.PSPListParams{})
	require.NoError(t, err)
	byID := make(map[billing.PSPID]billing.PSP, len(page.Items))
	for _, p := range page.Items {
		byID[p.ID] = p
	}
	require.True(t, byID[unused.ID].Deletable)
	require.True(t, byID[withSub.ID].Deletable)

	// Delete the unused PSP: removes both Vault doc and Postgres row + scaffolding.
	require.NoError(t, svc.DeletePSP(ctx, alpha, unused.ID))

	_, err = svc.GetPSP(ctx, alpha, unused.ID)
	require.ErrorIs(t, err, ErrPSPNotFound)

	loadedSet, err := src.Load(ctx, alpha)
	require.NoError(t, err)
	_, stillInVault := loadedSet.PSPs["sol-unused"]
	require.False(t, stillInVault, "Vault document must be deleted")

	var rowCount int
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		return database.Pool().QueryRow(ctx,
			`SELECT count(*) FROM `+database.DataPool().Schema()+`.psps WHERE merchant_id = $1 AND id = $2`,
			alpha.UUID(), unused.ID.UUID()).Scan(&rowCount)
	})
	require.NoError(t, err)
	require.Equal(t, 0, rowCount, "Postgres billing.psps row must be deleted")

	recreated, err := svc.CreatePSP(ctx, alpha, input)
	require.NoError(t, err)
	require.True(t, recreated.Deletable)
	repeated, err := svc.CreatePSP(ctx, alpha, input)
	require.NoError(t, err)
	require.Equal(t, recreated.ID, repeated.ID)
	require.Equal(t, recreated.Revision, repeated.Revision)

	// A second delete and create also have their own admissions.
	require.NoError(t, svc.DeletePSP(ctx, alpha, recreated.ID))
	recreated, err = svc.CreatePSP(ctx, alpha, input)
	require.NoError(t, err)
	require.True(t, recreated.Deletable)

	// Seed a webhook event on recreated -> becomes non-deletable and refuses DeletePSP with 409 resource_conflict.
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		_, err := database.Pool().Exec(ctx,
			`INSERT INTO `+database.DataPool().Schema()+`.webhook_events (merchant_id, psp_id, op, event_id)
			 VALUES ($1, $2, 'test', 'evt_block_delete_1')`,
			alpha.UUID(), recreated.ID.UUID())
		return err
	})
	require.NoError(t, err)

	gotWithWebhook, err := svc.GetPSP(ctx, alpha, recreated.ID)
	require.NoError(t, err)
	require.False(t, gotWithWebhook.Deletable, "PSP with webhook_events row must not be deletable")

	err = svc.DeletePSP(ctx, alpha, recreated.ID)
	require.ErrorIs(t, err, ErrPSPNotDeletable)
	var appErr *apperr.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusConflict, appErr.Status)
	require.Equal(t, billing.CodeResourceConflict, appErr.Code)

	// Both Vault doc and Postgres row remain untouched after refusal.
	loadedSet, err = src.Load(ctx, alpha)
	require.NoError(t, err)
	_, inVault := loadedSet.PSPs["sol-unused"]
	require.True(t, inVault)

	// Seed a subscription and payment on withSub -> becomes non-deletable and refuses DeletePSP.
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		custID := uuid.New()
		prodID := uuid.New()
		subID := uuid.New()
		schema := database.DataPool().Schema()
		if _, err := database.Pool().Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, alpha.UUID(), custID); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'p-del', 'P Del', 0, false)`, alpha.UUID(), prodID); err != nil {
			return err
		}
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
			 VALUES ($1, $2, $3, 'active', 'solana', 'engine', false, 'sub_del_1', $4, $5)`,
			alpha.UUID(), subID, prodID, custID, withSub.ID.UUID()); err != nil {
			return err
		}
		csID := uuid.New()
		if _, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.checkout_sessions (id, merchant_id, customer_id, origin, status, payment_status, expires_at, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total)
			 VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', $4, 'USD', 1000000, 0, 0, 0, 'none', 'none', 1000000)`,
			csID, alpha.UUID(), custID, now.Add(time.Hour)); err != nil {
			return err
		}
		_, err := database.Pool().Exec(ctx,
			`INSERT INTO `+schema+`.payments (merchant_id, customer_id, checkout_session_id, channel, rail, psp_id, transaction_id, amount, currency, occurred_at)
			 VALUES ($1, $2, $3, 'rail', 'solana', $4, 'tx_del_1', 1000000, 'USD', $5)`,
			alpha.UUID(), custID, csID, withSub.ID.UUID(), now)
		return err
	})
	require.NoError(t, err)

	gotWithSub, err := svc.GetPSP(ctx, alpha, withSub.ID)
	require.NoError(t, err)
	require.False(t, gotWithSub.Deletable)

	err = svc.DeletePSP(ctx, alpha, withSub.ID)
	require.ErrorIs(t, err, ErrPSPNotDeletable)

	// Deleting a nonexistent PSP returns ErrPSPNotFound.
	err = svc.DeletePSP(ctx, alpha, billing.PSPID(uuid.New()))
	require.ErrorIs(t, err, ErrPSPNotFound)

	// Verify DB row for withSub is still intact.
	err = database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		var id uuid.UUID
		return database.Pool().QueryRow(ctx,
			`SELECT id FROM `+database.DataPool().Schema()+`.psps WHERE merchant_id = $1 AND id = $2`,
			alpha.UUID(), withSub.ID.UUID()).Scan(&id)
	})
	require.NoError(t, err)
	require.NotEqual(t, pgx.ErrNoRows, err)
}

func TestDeletePSPDecidesInPostgresBeforeDestroyingTheDocument(t *testing.T) {
	input := billing.CreatePSPParams{
		Key:         "sol-delete",
		Rail:        billing.RailSolana,
		Environment: billing.EnvironmentDevnet,
		PSPAccount:  billing.PSPAccount{Treasury: testSolanaTreasuryA},
	}
	count := func(t *testing.T, database *db.DB, mid billing.MerchantID, table string) int {
		t.Helper()
		var n int
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			return database.Pool().QueryRow(ctx, `SELECT count(*) FROM `+database.DataPool().Schema()+`.`+table+` WHERE merchant_id = $1`, mid.UUID()).Scan(&n)
		}))
		return n
	}
	inVault := func(t *testing.T, src *memWritableSource, mid billing.MerchantID) bool {
		t.Helper()
		set, err := src.Load(t.Context(), mid)
		require.NoError(t, err)
		_, ok := set.PSPs[input.Key]
		return ok
	}

	t.Run("a-failed-row-deletion-destroys-no-document-and-a-retry-completes", func(t *testing.T) {
		svc, database, src, alpha, _ := testSolanaPostgres(t)
		ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")
		psp, err := svc.CreatePSP(ctx, alpha, input)
		require.NoError(t, err)

		schema := database.DataPool().Schema()
		_, err = database.Pool().Exec(ctx, `CREATE FUNCTION `+schema+`.refuse_psp_delete() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'injected row delete failure'; END$$`)
		require.NoError(t, err)
		_, err = database.Pool().Exec(ctx, `CREATE TRIGGER refuse_psp_delete BEFORE DELETE ON `+schema+`.psps FOR EACH ROW EXECUTE FUNCTION `+schema+`.refuse_psp_delete()`)
		require.NoError(t, err)

		require.Error(t, svc.DeletePSP(ctx, alpha, psp.ID))
		require.Equal(t, 1, count(t, database, alpha, "psps"))
		require.True(t, inVault(t, src, alpha), "the remaining row keeps its credentials")
		_, err = svc.GetPSP(ctx, alpha, psp.ID)
		require.NoError(t, err)

		_, err = database.Pool().Exec(ctx, `DROP TRIGGER refuse_psp_delete ON `+schema+`.psps`)
		require.NoError(t, err)
		require.NoError(t, svc.DeletePSP(ctx, alpha, psp.ID))
		require.Zero(t, count(t, database, alpha, "psps"))
		require.Zero(t, count(t, database, alpha, "psp_deletions"))
		require.False(t, inVault(t, src, alpha))
	})

	t.Run("a-failed-document-destruction-keeps-the-deletion-and-a-retry-finishes-it", func(t *testing.T) {
		svc, database, src, alpha, _ := testSolanaPostgres(t)
		ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")
		psp, err := svc.CreatePSP(ctx, alpha, input)
		require.NoError(t, err)

		src.onDelete = func() error { return errors.New("injected vault failure") }
		require.Error(t, svc.DeletePSP(ctx, alpha, psp.ID))
		require.Zero(t, count(t, database, alpha, "psps"))
		require.Equal(t, 1, count(t, database, alpha, "psp_deletions"))
		require.True(t, inVault(t, src, alpha))

		// A full reconciliation of the remaining document registers no row.
		loaded, err := src.Load(ctx, alpha)
		require.NoError(t, err)
		_, err = svc.SyncConfig(ctx, alpha, merchantdocs.Set{}, loaded)
		require.NoError(t, err)
		require.Zero(t, count(t, database, alpha, "psps"))
		_, err = svc.GetPSP(ctx, alpha, psp.ID)
		require.ErrorIs(t, err, ErrPSPNotFound)

		src.onDelete = nil
		require.NoError(t, svc.DeletePSP(ctx, alpha, psp.ID))
		require.Zero(t, count(t, database, alpha, "psp_deletions"))
		require.False(t, inVault(t, src, alpha))
		require.ErrorIs(t, svc.DeletePSP(ctx, alpha, psp.ID), ErrPSPNotFound)
	})

	t.Run("an-edit-racing-the-deletion-is-refused", func(t *testing.T) {
		svc, database, src, alpha, _ := testSolanaPostgres(t)
		ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")
		psp, err := svc.CreatePSP(ctx, alpha, input)
		require.NoError(t, err)

		// The edit starts once the deletion has checked the document's
		// revision and before it destroys the document.
		edited := make(chan error, 1)
		svc.config.SetRecord(func(rctx context.Context, id billing.MerchantID, name string, before merchantdocs.Set, next any, put func() (int64, error)) error {
			if next == nil {
				go func() {
					_, err := svc.UpdatePSP(ctx, alpha, psp.ID, billing.UpdatePSPParams{TakesNewPayments: new(true)})
					edited <- err
				}()
				select {
				case err := <-edited:
					edited <- err
				case <-time.After(time.Second):
				}
			}
			return svc.RecordConfigWrite(rctx, id, name, before, next, put)
		})
		require.NoError(t, svc.DeletePSP(ctx, alpha, psp.ID))
		require.ErrorIs(t, <-edited, ErrPSPNotFound)
		require.Zero(t, count(t, database, alpha, "psps"))
		require.False(t, inVault(t, src, alpha))
	})
}
