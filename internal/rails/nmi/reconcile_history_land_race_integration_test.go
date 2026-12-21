//go:build integration

package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
)

func TestRecordNMIHistoryResolvesAlreadyLandedScheduleAndRecordsPayments(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	renewalAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	nextDue := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	database, schema, mid, pspID, prodID, priceID, custID := seedNMIWebhookFixture(t, "nmi_land_race", now)
	mctx := merchant.WithID(t.Context(), mid)
	pmID := uuid.New()
	racedLiveSubID := uuid.New()
	racedEndedSubID := uuid.New()

	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, plan_id, configuration)
			 VALUES ($1, $2, $3, 'nmi', 'plan_race_monthly', '{}'::jsonb)`,
			mid.UUID(), priceID, pspID); err != nil {
			return err
		}
		_, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault_race_1", RailMethodRef: "1", PspID: &pspID, CreatedAt: started, UpdatedAt: started,
		})
		return err
	}))

	clk := clockwork.NewFakeClockAt(now)
	lc := subscriptions.NewSubscriptionLifecycleService(
		database,
		catalog.NewProductService(database),
		catalog.NewPriceService(database),
		entitlements.NewEntitlementService(database, clk),
		payments.NewPaymentService(database, clk),
		clk,
	)

	// Simulate the concurrent import + psp_history race:
	// placeNMICharges sees neither schedule in billing.subscriptions, so
	// recordNMIHistory calls landNMISchedule -> GetSubscription. While
	// GetSubscription is in flight, the concurrent import inserts both rows
	// (one live, one already ended) right before landNMIRecord runs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subscriptions/sched_race_live":
			_, err := database.DataPool().Exec(t.Context(),
				`INSERT INTO `+schema+`.subscriptions (
					merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id,
					rail, collection_policy, card_subscription, rail_subscription_id, status,
					started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot
				) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, 'sched_race_live', 'active', $8, $9, $10, true)
				ON CONFLICT DO NOTHING`,
				mid.UUID(), racedLiveSubID, custID, prodID, priceID, pmID, pspID, started, renewalAt, nextDue)
			require.NoError(t, err)
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(nmiint.V5Subscription{
				ID:               "sched_race_live",
				CustomerVaultID:  "vault_race_1",
				DelayedCondition: "active",
				StartDate:        started.Format("2006-01-02"),
				NextBillingDate:  nextDue.Format("2006-01-02"),
				Amount:           "10.00",
				Plan:             &nmiint.V5Plan{ID: "plan_race_monthly", DayFrequency: "30"},
			}))
		case "/subscriptions/sched_race_deleted":
			_, err := database.DataPool().Exec(t.Context(),
				`INSERT INTO `+schema+`.subscriptions (
					merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id,
					rail, collection_policy, card_subscription, rail_subscription_id, status,
					started_at, ended_at, end_reason, provider_access_default_snapshot
				) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, 'sched_race_deleted', 'ended', $8, $9, 'unknown', true)
				ON CONFLICT DO NOTHING`,
				mid.UUID(), racedEndedSubID, custID, prodID, priceID, pmID, pspID, started, renewalAt)
			require.NoError(t, err)
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(nmiint.V5Subscription{
				ID:               "sched_race_deleted",
				CustomerVaultID:  "vault_race_1",
				DelayedCondition: "inactive",
				StartDate:        started.Format("2006-01-02"),
				Amount:           "10.00",
				Plan:             &nmiint.V5Plan{ID: "plan_race_monthly", DayFrequency: "30"},
			}))
		default:
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<nm_response></nm_response>`))
		}
	}))
	t.Cleanup(srv.Close)

	client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), pspID, "gw-race", &billing.NMIPSP{
		SecurityKey: "sec_key",
		Environment: billing.EnvironmentTest,
	})
	require.NoError(t, err)
	client.LoopbackFixture = true
	client.QueryURL = srv.URL
	client.V5BaseURL = srv.URL

	raw := []nmiint.QueryTransaction{
		{
			TransactionID:   "txn_race_live_1",
			SubscriptionID:  "sched_race_live",
			CustomerVaultID: "vault_race_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount:     "10.00",
				ActionType: "sale",
				Date:       renewalAt.Format(nmiint.QueryTimeFormat),
				Success:    "1",
			}},
		},
		{
			TransactionID:   "txn_race_deleted_1",
			SubscriptionID:  "sched_race_deleted",
			CustomerVaultID: "vault_race_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount:     "10.00",
				ActionType: "sale",
				Date:       renewalAt.Format(nmiint.QueryTimeFormat),
				Success:    "1",
			}},
		},
	}

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, raw, true, nil, now)
	}))

	// Both payments must be recorded on the concurrently-landed subscriptions.
	var liveSubID uuid.UUID
	var liveAmt int64
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT subscription_id, amount FROM `+schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'txn_race_live_1'`,
		mid.UUID()).Scan(&liveSubID, &liveAmt))
	require.Equal(t, racedLiveSubID, liveSubID)
	require.Equal(t, int64(10_000_000), liveAmt)

	var deletedSubID uuid.UUID
	var deletedAmt int64
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT subscription_id, amount FROM `+schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'txn_race_deleted_1'`,
		mid.UUID()).Scan(&deletedSubID, &deletedAmt))
	require.Equal(t, racedEndedSubID, deletedSubID)
	require.Equal(t, int64(10_000_000), deletedAmt)

	// Zero provider.unapplied incidents may be raised for either already-landed schedule.
	var unapplied int
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2`,
		mid.UUID(), incidents.ProviderUnapplied).Scan(&unapplied))
	require.Zero(t, unapplied, "already-landed schedules must resolve existing subscription_id with zero provider.unapplied incidents")

	// Direct landNMIRecord call when the live schedule already has provider_read_at set
	// must also resolve cleanly and return the existing subscription id.
	_, err = database.DataPool().Exec(t.Context(),
		`UPDATE `+schema+`.subscriptions SET provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), racedLiveSubID, now)
	require.NoError(t, err)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		gotID, why, lerr := landNMIRecord(ctx, database, mid.UUID(), pspID, custID, nmiint.V5Subscription{
			ID:              "sched_race_live",
			CustomerVaultID: "vault_race_1",
			StartDate:       started.Format("2006-01-02"),
			NextBillingDate: nextDue.Format("2006-01-02"),
			Amount:          "10.00",
			Plan:            &nmiint.V5Plan{ID: "plan_race_monthly", DayFrequency: "30"},
		}, true, nil, now)
		require.NoError(t, lerr)
		require.Empty(t, why)
		require.Equal(t, racedLiveSubID, gotID)
		return nil
	}))
}

func TestRecordNMIHistoryDefersToStagedImport(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	database, schema, mid, pspID, prodID, priceID, customer := seedNMIWebhookFixture(t, "nmi_import_hold", now)
	ctx := merchant.WithID(t.Context(), mid)
	schedule := "sched_import_hold"
	at := now.Add(-time.Hour)
	importCustomer, importedSub := uuid.New(), uuid.New()
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		_, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: customer,
			Rail: "nmi", RailCustomerRef: "held_vault", RailMethodRef: "1", PspID: &pspID, CreatedAt: now, UpdatedAt: now})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, plan_id, configuration)
			VALUES ($1,$2,$3,'nmi','mapped_plan','{}')`, mid.UUID(), priceID, pspID); err != nil {
			return err
		}
		imp, err := q.CreatePSPImport(ctx, gen.CreatePSPImportParams{MerchantID: mid.UUID(), PspID: pspID, Rail: "nmi", Rules: []byte("[]")})
		if err != nil {
			return err
		}
		if err := q.UpsertPSPImportRecords(ctx, gen.UpsertPSPImportRecordsParams{MerchantID: mid.UUID(), PspID: pspID, ImportID: imp.ID,
			Kinds: []string{"subscription"}, Refs: []string{schedule}, CustomerRefs: []string{"held_vault"}, SubscriptionRefs: []string{""},
			OccurredAts: []time.Time{{}}, Facts: [][]byte{[]byte("{}")}, Data: [][]byte{[]byte("{}")}}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id,id) VALUES ($1,$2)`, mid.UUID(), importCustomer); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE `+schema+`.import_records SET customer_id=$3, state='linked'
			WHERE merchant_id=$1 AND import_id=$2`, mid.UUID(), imp.ID, importCustomer)
		return err
	}))
	client := newNMIHistoryTestClient(t, mid, pspID, func(w http.ResponseWriter, r *http.Request) {
		require.True(t, strings.HasSuffix(r.URL.Path, "/"+schedule))
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(nmiint.V5Subscription{
			ID: schedule, CustomerVaultID: "held_vault", DelayedCondition: "inactive", StartDate: now.AddDate(0, -2, 0).Format("2006-01-02"),
			Amount: "10.00", Plan: &nmiint.V5Plan{ID: "mapped_plan", DayFrequency: "30"},
		}))
	})
	raw := nmiint.QueryTransaction{TransactionID: "held_charge", SubscriptionID: schedule, CustomerVaultID: "held_vault", Currency: "USD",
		Condition: "complete", Email: "private@example.test", Actions: []nmiint.QueryAction{
			{Amount: "10.00", ActionType: "sale", Source: "recurring", Date: at.Format(nmiint.QueryTimeFormat), Success: "1"},
		}}
	lc := newNMIHistoryTestLifecycle(database, now)
	record := func(r nmiint.QueryTransaction) {
		t.Helper()
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, []nmiint.QueryTransaction{r}, true, nil, now)
		}))
	}
	record(raw)
	var n int
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.subscriptions WHERE merchant_id=$1`, mid.UUID()).Scan(&n))
	require.Zero(t, n)
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.payments WHERE merchant_id=$1`, mid.UUID()).Scan(&n))
	require.Zero(t, n)
	var body []byte
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT body->'transaction' FROM `+schema+`.incident_items
		WHERE merchant_id=$1 AND key='transaction:held_charge' AND cleared_at IS NULL`, mid.UUID()).Scan(&body))
	var kept nmiint.QueryTransaction
	require.NoError(t, json.Unmarshal(body, &kept))
	require.Empty(t, kept.Email)
	require.Equal(t, raw.TransactionID, kept.TransactionID)
	require.Equal(t, schedule, kept.RecurringScheduleID())

	// The staged import hands the schedule off on the customer it chose.
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions
			(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy,
			 rail_subscription_id, card_subscription, status, started_at, ended_at, end_reason)
			VALUES ($1,$2,$3,$4,$5,$6,'nmi','nmi_schedule',$7,true,'ended',$8,$9,'unknown')`,
			mid.UUID(), importedSub, importCustomer, prodID, priceID, pspID, schedule, now.AddDate(0, -2, 0), at)
		return err
	}))
	record(kept)
	var bookedCustomer, bookedSub uuid.UUID
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT customer_id, subscription_id FROM `+schema+`.payments
		WHERE merchant_id=$1 AND psp_id=$2 AND transaction_id=$3`, mid.UUID(), pspID, raw.TransactionID).Scan(&bookedCustomer, &bookedSub))
	require.Equal(t, importCustomer, bookedCustomer)
	require.Equal(t, importedSub, bookedSub)
}

func TestPlaceNMIHistoryChecksCompetingSchedulesBeforeSoleSpan(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	database, schema, mid, pspID, prodID, priceID, customer := seedNMIWebhookFixture(t, "nmi_competing", now)
	ctx := merchant.WithID(t.Context(), mid)
	held := uuid.New()
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		for _, vault := range []string{"vault_sale"} {
			if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: customer, Rail: "nmi",
				RailCustomerRef: vault, RailMethodRef: "1", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions
			(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy,
			 rail_subscription_id, card_subscription, status, started_at, ended_at, end_reason)
			VALUES ($1,$2,$3,$4,$5,$6,'nmi','nmi_schedule','held',true,'ended',$7,$8,'unknown')`,
			mid.UUID(), held, customer, prodID, priceID, pspID, now.AddDate(0, -2, 0), now)
		return err
	}))

	for _, tc := range []struct {
		name, reply                               string
		page, parked, placementError, missingPlan bool
		landsBeforeHeldRead                       bool
	}{
		{name: "sole span"},
		{name: "same-page unlanded schedule", page: true, reply: "other"},
		{name: "placement error on the sale vault without proof", parked: true, placementError: true},
		{name: "missing plan on the sale vault without proof", parked: true, missingPlan: true},
		{name: "missing plan on the sale vault with proof of the held schedule", parked: true, missingPlan: true, reply: "held"},
		{name: "parked on the sale vault without proof", parked: true},
		{name: "parked schedule lands during exact report", parked: true, reply: "other"},
		{name: "parked schedule lands between candidate reads", parked: true, reply: "other", landsBeforeHeldRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			landed := uuid.New()
			land := func() {
				t.Helper()
				require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions
						(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy,
						 rail_subscription_id, card_subscription, status, started_at, ended_at, end_reason)
						VALUES ($1,$2,$3,$4,$5,$6,'nmi','nmi_schedule','other',true,'ended',$7,$8,'unknown')`,
						mid.UUID(), landed, customer, prodID, priceID, pspID, now.AddDate(0, -2, 0), now); err != nil {
						return err
					}
					return blocks.Landed(ctx, gen.New(tx), mid.UUID(), pspID, "other")
				}))
				t.Cleanup(func() {
					_, err := database.DataPool().Exec(context.WithoutCancel(ctx), `UPDATE `+schema+`.subscriptions SET deleted_at=$3 WHERE merchant_id=$1 AND id=$2`,
						mid.UUID(), landed, now)
					require.NoError(t, err)
				})
			}
			if tc.parked {
				unplaced := webhooks.UnplacedSubscription{PSP: pspID, Rail: "nmi", Ref: "other", Customer: "vault_sale"}
				if tc.missingPlan {
					require.NoError(t, unplaced.Unattributed(ctx, database, "plan_missing"))
				} else {
					cause := blocks.PriceUnmapped(pspID, "unmapped_plan")
					require.NoError(t, unplaced.Keep(ctx, database, cause))
					if tc.placementError {
						require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
							q := gen.New(tx)
							items, err := blocks.PlaceRecords(ctx, q, mid.UUID(), cause, "", 1)
							if err != nil {
								return err
							}
							require.Len(t, items, 1)
							return blocks.Unplaceable(ctx, q, mid.UUID(), cause, items[0], errors.New("placement failed"))
						}))
					}
				}
				t.Cleanup(func() {
					ctx := context.WithoutCancel(ctx)
					require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
						return blocks.Landed(ctx, gen.New(tx), mid.UUID(), pspID, "other")
					}))
				})
			}
			var calls atomic.Int32
			client := newNMIHistoryTestClient(t, mid, pspID, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				require.NoError(t, r.ParseForm())
				w.Header().Set("Content-Type", "application/xml")
				if tc.reply != "" && r.Form.Get("subscription_id") == tc.reply {
					if tc.reply == "other" && tc.parked && !tc.landsBeforeHeldRead {
						land()
					}
					fmt.Fprint(w, "<nm_response><transaction><transaction_id>sale</transaction_id></transaction></nm_response>")
					return
				}
				fmt.Fprint(w, "<nm_response/>")
			})
			raw := nmiint.QueryTransaction{TransactionID: "sale", CustomerVaultID: "vault_sale", Currency: "USD", Condition: "complete",
				Actions: []nmiint.QueryAction{{Amount: "10.00", ActionType: "sale", Source: "recurring", Date: now.Add(-time.Hour).Format(nmiint.QueryTimeFormat), Success: "1"}}}
			sale := &nmiCharge{raw: raw, txns: normalizeNMITransaction(raw)}
			byID := map[string]*nmiCharge{"sale": sale}
			order := []string{"sale"}
			if tc.page {
				raw.TransactionID, raw.SubscriptionID = "named", "other"
				byID["named"] = &nmiCharge{raw: raw, txns: normalizeNMITransaction(raw)}
				order = append(order, "named")
			}
			var unknown map[string][]string
			require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
				var err error
				q := database.Gen(ctx)
				if tc.landsBeforeHeldRead {
					q = gen.New(historyCandidateReadHook{DBTX: database.Qx(ctx), beforeHeldRead: land})
				}
				unknown, _, err = placeNMICharges(ctx, q, client, mid.UUID(), pspID, byID, order)
				return err
			}))
			require.Equal(t, customer, sale.customer)
			if !tc.parked && !tc.page {
				require.Equal(t, held, sale.sub)
				require.Zero(t, calls.Load())
			} else if tc.reply == "held" {
				require.Equal(t, held, sale.sub)
				require.EqualValues(t, 2, calls.Load())
				require.Empty(t, unknown)
			} else if tc.landsBeforeHeldRead {
				require.Equal(t, landed, sale.sub)
				require.EqualValues(t, 2, calls.Load())
				require.Empty(t, unknown)
			} else {
				require.Equal(t, uuid.Nil, sale.sub)
				require.EqualValues(t, 2, calls.Load())
				if tc.reply != "" {
					require.Contains(t, unknown["other"], "sale")
				} else {
					require.Empty(t, unknown)
					require.True(t, sale.attachmentUnresolved)
				}
			}
			if (tc.placementError || tc.missingPlan) && tc.reply == "" {
				raw.TransactionID = "sale-" + uuid.NewString()
				lc := newNMIHistoryTestLifecycle(database, now)
				require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
					return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, []nmiint.QueryTransaction{raw}, true, nil, now)
				}))
				var sub *uuid.UUID
				require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT subscription_id FROM `+schema+`.payments
					WHERE merchant_id=$1 AND psp_id=$2 AND transaction_id=$3`, mid.UUID(), pspID, raw.TransactionID).Scan(&sub))
				require.Nil(t, sub)
				var findings int
				require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.incident_items
					WHERE merchant_id=$1 AND key=$2 AND cleared_at IS NULL`, mid.UUID(), "attachment:"+raw.TransactionID).Scan(&findings))
				require.Equal(t, 1, findings)
			}
		})
	}
}

type historyCandidateReadHook struct {
	gen.DBTX
	beforeHeldRead func()
}

func (h historyCandidateReadHook) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "-- name: ListCustomerPSPSubscriptions ") {
		h.beforeHeldRead()
	}
	return h.DBTX.Query(ctx, sql, args...)
}
