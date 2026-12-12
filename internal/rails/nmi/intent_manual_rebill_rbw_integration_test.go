//go:build integration

package nmi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
)

func testNMIPostgresWithRiver(t *testing.T, prefix string) (*db.DB, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))
	return database, schema
}

type rbwMerchantConfig struct{}

func (rbwMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Test Shop", billing.MerchantSettings{}, nil
}
func (rbwMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (rbwMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (rbwMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (rbwMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (rbwMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

type staticNMIResolver struct {
	client *nmiint.NMIClient
}

func (r staticNMIResolver) ResolveNMIClient(context.Context, uuid.UUID, *uuid.UUID) (*nmiint.NMIClient, bool, error) {
	return r.client, true, nil
}

type rbwCountingTransport struct {
	base          http.RoundTripper
	transactCalls atomic.Int32
	lastOrderID   atomic.Value
	lastPONumber  atomic.Value
}

func (c *rbwCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL != nil && req.URL.Path == "/api/transact.php" {
		c.transactCalls.Add(1)
		if req.Body != nil {
			raw, _ := io.ReadAll(req.Body)
			_ = req.Body.Close()
			req.Body = io.NopCloser(bytes.NewReader(raw))
			if vals, err := url.ParseQuery(string(raw)); err == nil {
				c.lastOrderID.Store(vals.Get("orderid"))
				c.lastPONumber.Store(vals.Get("ponumber"))
			}
		}
	}
	return c.base.RoundTrip(req)
}

func TestManualRebillReadBeforeWriteAndExactOrderIDStamp(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	priorStart := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	due := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	nextDue := due.Add(720 * time.Hour)

	setup := func(t *testing.T, prefix string) func(seedRemote func(gw *nmimock.Mock, vaultID, schedID string, invID uuid.UUID)) (
		actionStatus string,
		transactCalls int32,
		lastOrderID string,
		invStatus string,
		subStatus string,
	) {
		t.Helper()
		dbConn, schema := testNMIPostgresWithRiver(t, prefix)
		dbConn.SetMerchantConfig(rbwMerchantConfig{})
		mid := billing.MerchantID(uuid.New())
		pspID := uuid.New()
		prodID := uuid.New()
		priceID := uuid.New()
		custID := uuid.New()
		pmID := uuid.New()
		subID := uuid.New()
		schedID := "sched_" + prefix

		gw := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vaultID := gw.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		gw.AddPlan(nmimock.Plan{ID: "plan_10", Name: "Pro Monthly", Amount: "10.00", Days: 30})
		gw.AddSchedule(nmimock.Schedule{
			ID: schedID, Vault: vaultID, Plan: "plan_10", Amount: "10.00",
			Days: 30, NextBilling: nextDue, Created: started,
		})

		_, err := dbConn.DataPool().Exec(t.Context(),
			`INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', false)`,
			mid.UUID(), prefix+"-"+uuid.NewString()[:8])
		require.NoError(t, err)
		mctx := merchant.WithID(t.Context(), mid)

		var invID uuid.UUID
		require.NoError(t, dbConn.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := dbConn.NewWithPgxTx(tx)
			q := txdb.Gen(ctx)
			if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
				ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-" + prefix,
			}); err != nil {
				return err
			}
			if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, read_at) VALUES ($1, $2, $3)`,
				mid.UUID(), pspID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`,
				mid.UUID(), prodID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
				 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, 720, false, $4, $4)`,
				mid.UUID(), priceID, prodID, now, pspID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
				RailCustomerRef: vaultID, RailMethodRef: gw.Vault(vaultID).BillingID, PspID: &pspID, CreatedAt: started, UpdatedAt: started,
			}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, access_duration_hours_snapshot)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, $8, 'past_due', $9, $10, $11, $12, 720)`,
				mid.UUID(), subID, custID, prodID, priceID, pmID, pspID, schedID, started, priorStart, due, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO `+schema+`.mandates (
					id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
					status, card_brand, initial_transaction_id, accepted_at
				) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', 'init-txn-1', $7)
			`, uuid.New(), mid.UUID(), custID, pmID, pspID, subID, started); err != nil {
				return err
			}
			// Simulate NMI schedule read already advancing terms_due_at to nextDue.
			if err := observed.AcceptTerms(ctx, txdb, "nmi_subscription:"+schedID, observed.Terms{
				SubscriptionID: subID, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: nextDue, Hours: 720,
			}, now); err != nil {
				return err
			}
			sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			inv, err := observed.CycleInvoice(ctx, txdb, sub, due, now)
			if err != nil {
				return err
			}
			invID = inv.ID
			return nil
		}))

		clk := clockwork.NewFakeClockAt(now)
		act, err := intents.EnqueueScheduledManualRebill(mctx, dbConn, clk, subID)
		require.NoError(t, err)

		return func(seedRemote func(gw *nmimock.Mock, vaultID, schedID string, invID uuid.UUID)) (string, int32, string, string, string) {
			if seedRemote != nil {
				seedRemote(gw, vaultID, schedID, invID)
			}
			ct := &rbwCountingTransport{base: gw.Transport()}
			client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), pspID, "gw-"+prefix, &billing.NMIPSP{
				SecurityKey: "test_sec_key",
				Environment: billing.EnvironmentTest,
			})
			require.NoError(t, err)
			client.LoopbackFixture = true
			client.V5BaseURL = "http://127.0.0.1:9/api/v5"
			client.DirectPostURL = "http://127.0.0.1:9/api/transact.php"
			client.QueryURL = "http://127.0.0.1:9/api/query.php"
			client.UseTransport(ct)

			cfg := billing.DefaultConfig()
			handler := NewManualRebillHandler(dbConn, &cfg, staticNMIResolver{client: client}, clk)
			reg := intents.NewRegistry()
			reg.Register(handler)
			runner := &intents.Runner{
				Store:    intents.NewStore(dbConn),
				Registry: reg,
				Controls: controls.View{DB: dbConn},
				Clock:    clk,
				Log:      slog.New(slog.DiscardHandler),
			}
			require.NoError(t, dbConn.RunInMerchantConn(mctx, func(ctx context.Context) error {
				_, err := runner.ExecuteDueByID(ctx, act.ID)
				return err
			}))

			var actionStatus, invStatus, subStatus string
			require.NoError(t, dbConn.DataPool().QueryRow(t.Context(),
				`SELECT status FROM `+schema+`.actions WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), act.ID).Scan(&actionStatus))
			require.NoError(t, dbConn.DataPool().QueryRow(t.Context(),
				`SELECT status FROM `+schema+`.invoices WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), invID).Scan(&invStatus))
			require.NoError(t, dbConn.DataPool().QueryRow(t.Context(),
				`SELECT status FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), subID).Scan(&subStatus))
			lastOrd, _ := ct.lastOrderID.Load().(string)
			return actionStatus, ct.transactCalls.Load(), lastOrd, invStatus, subStatus
		}
	}

	t.Run("read_before_write_aborts_when_NMI_schedule_already_charged_remotely", func(t *testing.T) {
		run := setup(t, "rbw_sched")
		actionStatus, transactCalls, _, invStatus, subStatus := run(func(gw *nmimock.Mock, _ string, schedID string, _ uuid.UUID) {
			// NMI's own recurring schedule paid the Dec 11 cycle remotely (no OpenRails invoice orderid).
			gw.AddScheduleSale(schedID, due.Add(3*time.Hour))
		})
		require.Zero(t, transactCalls, "Read-Before-Write must abort without firing AttemptManualRebill when NMI already paid remotely")
		require.Equal(t, intents.StatusFailedTerminal, actionStatus)
		require.Equal(t, "paid", invStatus, "Read-Before-Write settlement must mark target invoice paid")
		require.Equal(t, "active", subStatus, "Read-Before-Write settlement must transition subscription back to active")
	})

	t.Run("attempt_zero_obligationPaid_settles_prior_exact_invoice_id_charge", func(t *testing.T) {
		run := setup(t, "rbw_exact")
		actionStatus, transactCalls, _, invStatus, subStatus := run(func(gw *nmimock.Mock, vaultID, schedID string, invID uuid.UUID) {
			// Prior OpenRails charge already stamped exact invoice_id onto NMI orderid.
			gw.AddSale(nmimock.Sale{
				Vault: vaultID, BillingID: gw.Vault(vaultID).BillingID, ScheduleID: schedID, OrderID: invID.String(),
				Amount: "10.00", Currency: "USD", At: due.Add(4 * time.Hour),
			})
		})
		require.Zero(t, transactCalls, "exact invoice_id match on NMI must prevent duplicate charge even on attempt 0")
		require.Equal(t, intents.StatusSucceeded, actionStatus)
		require.Equal(t, "paid", invStatus)
		require.Equal(t, "active", subStatus)
	})

	t.Run("unpaid_remotely_sends_exact_invoice_id_as_orderid", func(t *testing.T) {
		run := setup(t, "rbw_send")
		var wantOrderID string
		actionStatus, transactCalls, lastOrderID, invStatus, subStatus := run(func(_ *nmimock.Mock, _, _ string, invID uuid.UUID) {
			wantOrderID = invID.String()
		})
		require.Equal(t, int32(1), transactCalls)
		require.Equal(t, wantOrderID, lastOrderID, "AttemptManualRebill must send exact invoice_id as NMI orderid")
		require.Equal(t, intents.StatusSucceeded, actionStatus)
		require.Equal(t, "paid", invStatus)
		require.Equal(t, "active", subStatus)
	})
}
