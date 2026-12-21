//go:build integration

package nmi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
)

func newNMIHistoryTestClient(t *testing.T, mid billing.MerchantID, pspID uuid.UUID, handler http.HandlerFunc) *nmiint.NMIClient {
	t.Helper()
	if handler == nil {
		handler = func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error_code":"E_RESOURCE_NOT_FOUND","message":"not found"}`))
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<nm_response></nm_response>`))
		}
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), pspID, "gw-live", &billing.NMIPSP{
		SecurityKey: "sec_key",
		Environment: billing.EnvironmentTest,
	})
	require.NoError(t, err)
	client.LoopbackFixture = true
	client.QueryURL = srv.URL
	client.V5BaseURL = srv.URL
	return client
}

func newNMIHistoryTestLifecycle(database *db.DB, now time.Time) *subscriptions.SubscriptionLifecycleService {
	clk := clockwork.NewFakeClockAt(now)
	return subscriptions.NewSubscriptionLifecycleService(
		database,
		catalog.NewProductService(database),
		catalog.NewPriceService(database),
		entitlements.NewEntitlementService(database, clk),
		payments.NewPaymentService(database, clk),
		clk,
	)
}

func TestRecordUnplacedChargeNoFloodAndHandlesReversals(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	saleAt := now.Add(-10 * 24 * time.Hour)
	refundAt := now.Add(-8 * 24 * time.Hour)
	declineAt := now.Add(-5 * 24 * time.Hour)
	voidAt := now.Add(-3 * 24 * time.Hour)

	database, schema, mid, pspID, _, _, custID := seedNMIWebhookFixture(t, "nmi_unplaced_zero", now)
	mctx := merchant.WithID(t.Context(), mid)

	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		_, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault_cust_1", RailMethodRef: "1", PspID: &pspID, CreatedAt: saleAt, UpdatedAt: saleAt,
		})
		return err
	}))

	client := newNMIHistoryTestClient(t, mid, pspID, nil)
	lc := newNMIHistoryTestLifecycle(database, now)

	txns := []nmiint.QueryTransaction{
		// 1. Standalone approved sale -> recorded as customer payment, ZERO history_unplaced incident.
		{
			TransactionID:   "txn_standalone_sale",
			CustomerVaultID: "vault_cust_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "15.00", ActionType: "sale", Date: saleAt.Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
		// 2. Declined standalone attempt -> recorded as customer decline attempt, ZERO incident.
		{
			TransactionID:   "txn_standalone_decline",
			CustomerVaultID: "vault_cust_1",
			Currency:        "USD",
			Condition:       "failed",
			Actions: []nmiint.QueryAction{{
				Amount: "15.00", ActionType: "sale", Date: declineAt.Format(nmiint.QueryTimeFormat), Success: "0", ResponseCode: "200", ResponseText: "DECLINE",
			}},
		},
		// 3. Auth-only -> no money movement, ZERO incident.
		{
			TransactionID:   "txn_standalone_auth",
			CustomerVaultID: "vault_cust_1",
			Currency:        "USD",
			Condition:       "pendingsettlement",
			Actions: []nmiint.QueryAction{{
				Amount: "0.00", ActionType: "auth", Date: declineAt.Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
		// 4. Standalone sale + separate refund referencing it -> both recorded, ZERO incident.
		{
			TransactionID:   "txn_cust_sale_for_refund",
			CustomerVaultID: "vault_cust_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{
				{Amount: "12.00", ActionType: "sale", Date: saleAt.Format(nmiint.QueryTimeFormat), Success: "1"},
			},
		},
		{
			TransactionID:         "txn_linked_cust_refund",
			OriginalTransactionID: "txn_cust_sale_for_refund",
			CustomerVaultID:       "vault_cust_1",
			Currency:              "USD",
			Condition:             "complete",
			Actions: []nmiint.QueryAction{
				{Amount: "-12.00", ActionType: "refund", Date: refundAt.Format(nmiint.QueryTimeFormat), Success: "1"},
			},
		},
		// 5. Unlinked standalone refund (original sale missing) -> PullReversalUnlinked High with PSP, amount, currency.
		{
			TransactionID:         "txn_unlinked_cust_refund",
			OriginalTransactionID: "txn_missing_orig_sale",
			CustomerVaultID:       "vault_cust_1",
			Currency:              "USD",
			Condition:             "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "-7.50", ActionType: "refund", Date: refundAt.Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
		// 6. Voided standalone sale -> PullReversalUnlinked High with PSP, amount, currency.
		{
			TransactionID:   "txn_voided_cust_sale",
			CustomerVaultID: "vault_cust_1",
			Currency:        "USD",
			Condition:       "canceled",
			Actions: []nmiint.QueryAction{
				{Amount: "20.00", ActionType: "sale", Date: voidAt.Format(nmiint.QueryTimeFormat), Success: "1"},
				{Amount: "20.00", ActionType: "void", Date: voidAt.Format(nmiint.QueryTimeFormat), Success: "1"},
			},
		},
	}

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, txns, true, nil, now)
	}))

	// Zero provider.unapplied / history_unplaced incidents!
	var unappliedCount int
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2`,
		mid.UUID(), incidents.ProviderUnapplied).Scan(&unappliedCount))
	require.Zero(t, unappliedCount, "standalone sales, declines, auths, and customer-vault reversals must not flood provider.unapplied")

	// Standalone sales + linked refund recorded.
	var saleCount, linkedRefundCount, declineAttemptCount int
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND customer_id = $2 AND transaction_id IN ('txn_standalone_sale', 'txn_cust_sale_for_refund') AND reversal_kind IS NULL`,
		mid.UUID(), custID).Scan(&saleCount))
	require.Equal(t, 2, saleCount)
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND customer_id = $2 AND transaction_id = 'txn_linked_cust_refund' AND reversal_kind = 'refund' AND amount = -12000000`,
		mid.UUID(), custID).Scan(&linkedRefundCount))
	require.Equal(t, 1, linkedRefundCount)
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.payment_attempts WHERE merchant_id = $1 AND customer_id = $2 AND transaction_id = 'txn_standalone_decline' AND outcome = 'declined'`,
		mid.UUID(), custID).Scan(&declineAttemptCount))
	require.Equal(t, 1, declineAttemptCount)

	// Unlinked refund and void escalated to pull.reversal.unlinked at High severity with PSP, amount, currency.
	for _, tc := range []struct {
		subject      string
		wantType     string
		wantAmount   string
		wantCurrency string
	}{
		{subject: "nmi:txn_unlinked_cust_refund", wantType: "refund", wantAmount: "7500000", wantCurrency: "USD"},
		{subject: "nmi:txn_voided_cust_sale", wantType: "void", wantAmount: "20000000", wantCurrency: "USD"},
	} {
		var sev string
		var gotPSP *uuid.UUID
		var rawEv []byte
		require.NoError(t, database.DataPool().QueryRow(t.Context(),
			`SELECT severity, psp_id, evidence FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND subject = $3 AND state = 'open'`,
			mid.UUID(), incidents.PullReversalUnlinked, tc.subject).Scan(&sev, &gotPSP, &rawEv))
		require.Equal(t, string(incidents.High), sev)
		require.NotNil(t, gotPSP)
		require.Equal(t, pspID, *gotPSP)
		var ev map[string]any
		require.NoError(t, json.Unmarshal(rawEv, &ev))
		require.Equal(t, tc.wantType, ev["reversal_type"])
		require.Equal(t, tc.wantAmount, ev["amount"])
		require.Equal(t, tc.wantCurrency, ev["currency"])
	}
}

func TestRecordUnplacedChargeOrdersRefundAndVoidIncidents(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	database, _, mid, psp, _, _, customer := seedNMIWebhookFixture(t, "nmi_unplaced_order", now)
	ctx, release, err := database.WithMerchantConn(merchant.WithID(t.Context(), mid))
	require.NoError(t, err)
	defer release()
	midUUID := mid.UUID()
	merchantID := &midUUID

	sale := nmiint.QueryAction{ActionType: "sale", Amount: "20.00", Success: "1", Date: now.Add(-2 * time.Hour).Format(nmiint.QueryTimeFormat)}
	refund := nmiint.QueryAction{ActionType: "refund", Amount: "5.00", Success: "1", Date: now.Add(-time.Hour).Format(nmiint.QueryTimeFormat)}
	for _, tc := range []struct {
		id      string
		actions []nmiint.QueryAction
	}{
		{"refund_first", []nmiint.QueryAction{refund, sale}},
		{"void_first", []nmiint.QueryAction{sale, refund}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			raw := nmiint.QueryTransaction{TransactionID: tc.id, Condition: "canceled", Currency: "USD", Actions: tc.actions}
			require.NoError(t, qualifyNMITransaction(raw))
			charge := nmiCharge{raw: raw, customer: customer, txns: normalizeNMITransaction(raw)}
			require.NoError(t, recordUnplacedCharge(ctx, database, mid.UUID(), psp, &charge, now))
			cause := blocks.ChargeUnknown(psp, tc.id)
			_, err := database.Gen(ctx).GetIncidentByIdentity(ctx, gen.GetIncidentByIdentityParams{
				MerchantID: merchantID, PspID: &psp, Type: cause.IncidentType(), Subject: string(cause),
			})
			require.NoError(t, err)
			row, err := database.Gen(ctx).GetIncidentByIdentity(ctx, gen.GetIncidentByIdentityParams{
				MerchantID: merchantID, PspID: &psp, Type: incidents.PullReversalUnlinked, Subject: "nmi:" + tc.id,
			})
			require.NoError(t, err)
			var evidence map[string]any
			require.NoError(t, json.Unmarshal(row.Evidence, &evidence))
			require.Equal(t, "voided_unplaced_charge", evidence["reason"])
		})
	}
}

func TestNMIHistoryHighSeverityNoVaultUnknownScheduleAndUnreadable(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	at := now.Add(-10 * 24 * time.Hour)

	database, schema, mid, pspID, prodID, priceID, custID := seedNMIWebhookFixture(t, "nmi_high_sev", now)
	mctx := merchant.WithID(t.Context(), mid)
	subID := uuid.New()
	currentEmailOwner := uuid.New()
	const reusedEmail = "reused@example.com"

	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		pmID := uuid.New()
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault_known_1", RailMethodRef: "1", PspID: &pspID, CreatedAt: at, UpdatedAt: at,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, 'sched_good_1', 'active', $8, $8, $9, $10, true)`,
			mid.UUID(), subID, custID, prodID, priceID, pmID, pspID, at.Add(-30*24*time.Hour), at.Add(20*24*time.Hour), now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`,
			mid.UUID(), currentEmailOwner); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customer_contacts (merchant_id, customer_id, email, reported_at) VALUES ($1, $2, $3, $4)`,
			mid.UUID(), currentEmailOwner, reusedEmail, now); err != nil {
			return err
		}
		// The current email owner's schedule starts well after the charge's Day-0 window.
		laterSubID := uuid.New()
		laterStart := at.AddDate(0, 0, 90)
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched_later', 'active', $7)`,
			mid.UUID(), laterSubID, currentEmailOwner, prodID, priceID, pspID, laterStart); err != nil {
			return err
		}
		if err := observed.AcceptTerms(ctx, txdb, "nmi_subscription:sched_later", observed.Terms{
			SubscriptionID: laterSubID, PriceID: priceID, Amount: 19_990_000, Currency: "USD",
			FromDue: laterStart, Hours: 720,
		}, now); err != nil {
			return err
		}
		if _, err := q.ClaimPSPCustomer(ctx, gen.ClaimPSPCustomerParams{
			MerchantID: mid.UUID(), PspID: pspID, CustomerID: currentEmailOwner, RemoteCustomerRef: "vault_conflict", At: now,
		}); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault_conflict", RailMethodRef: "1", PspID: &pspID, CreatedAt: at, UpdatedAt: at,
		}); err != nil {
			return err
		}
		return observed.AcceptTerms(ctx, txdb, "nmi_subscription:sched_good_1", observed.Terms{
			SubscriptionID: subID, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
			FromDue: at.Truncate(24 * time.Hour), Hours: 720,
		}, now)
	}))

	client := newNMIHistoryTestClient(t, mid, pspID, nil)
	lc := newNMIHistoryTestLifecycle(database, now)

	txns := []nmiint.QueryTransaction{
		// 1. Unreadable transaction failing qualifyNMITransaction (invalid amount) -> High history_unreadable incident.
		{
			TransactionID:   "txn_unreadable_amt",
			CustomerVaultID: "vault_known_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "not-a-number", ActionType: "sale", Date: at.Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
		// 2. Healthy sibling transaction on same page -> still records cleanly.
		{
			TransactionID:   "txn_healthy_sibling",
			SubscriptionID:  "sched_good_1",
			CustomerVaultID: "vault_known_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "10.00", ActionType: "sale", Date: at.Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
		// 3. Reused email without a contemporaneous subscription -> parked with a lead.
		{
			TransactionID: "txn_no_vault_1",
			Email:         reusedEmail,
			Currency:      "USD",
			Condition:     "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "19.99", ActionType: "sale", Date: at.Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
		// 4 & 5. Unknown schedule on known customer vault (NMI 404s schedule) -> High history_unknown_schedule with summed amount.
		{
			TransactionID:   "txn_unk_sched_1",
			SubscriptionID:  "sched_missing_404",
			CustomerVaultID: "vault_known_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "10.00", ActionType: "sale", Date: at.Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
		{
			TransactionID:   "txn_unk_sched_2",
			SubscriptionID:  "sched_missing_404",
			CustomerVaultID: "vault_known_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "15.00", ActionType: "sale", Date: at.Add(time.Hour).Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
		{
			TransactionID:   "txn_vault_conflict",
			CustomerVaultID: "vault_conflict",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "12.00", ActionType: "sale", Date: at.Format(nmiint.QueryTimeFormat), Success: "1", Source: "recurring",
			}},
		},
	}

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, txns, true, nil, now)
	}))

	// Healthy sibling recorded.
	var siblingCount int
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'txn_healthy_sibling'`,
		mid.UUID()).Scan(&siblingCount))
	require.Equal(t, 1, siblingCount)

	// Unreadable transaction raised High history_unreadable with PSP and qualification error.
	var sev string
	var gotPSP *uuid.UUID
	var rawEv []byte
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT severity, psp_id, evidence FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND subject = 'history_unreadable' AND state = 'open'`,
		mid.UUID(), incidents.ProviderUnapplied).Scan(&sev, &gotPSP, &rawEv))
	require.Equal(t, string(incidents.High), sev)
	require.NotNil(t, gotPSP)
	require.Equal(t, pspID, *gotPSP)
	var unreadableEv map[string]any
	require.NoError(t, json.Unmarshal(rawEv, &unreadableEv))
	require.Equal(t, "txn_unreadable_amt", unreadableEv["transaction_id"])
	require.Contains(t, unreadableEv["error"], "unreadable amount")

	for _, tc := range []struct {
		id      string
		amount  string
		vault   string
		matchID string
	}{
		{id: "txn_no_vault_1", amount: "19990000", matchID: billing.CustomerID(currentEmailOwner).String()},
		{id: "txn_vault_conflict", amount: "12000000", vault: "vault_conflict"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			var count int
			require.NoError(t, database.DataPool().QueryRow(t.Context(),
				`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND psp_id = $2 AND transaction_id = $3`,
				mid.UUID(), pspID, tc.id).Scan(&count))
			require.Zero(t, count)

			var severity string
			var body []byte
			require.NoError(t, database.DataPool().QueryRow(t.Context(),
				`SELECT i.severity, it.body FROM `+schema+`.incidents i JOIN `+schema+`.incident_items it ON it.incident_id = i.id
				 WHERE i.merchant_id = $1 AND i.psp_id = $2 AND i.type = $3 AND i.subject = $4 AND i.state = 'open'
				   AND it.key = $5`,
				mid.UUID(), pspID, incidents.ProviderUnapplied, reconcile.HistoryUnplaced, "transaction:"+tc.id).Scan(&severity, &body))
			require.Equal(t, string(incidents.High), severity)
			var evidence map[string]any
			require.NoError(t, json.Unmarshal(body, &evidence))
			require.Equal(t, tc.id, evidence["transaction_id"])
			require.Equal(t, float64(1), evidence["charge_count"])
			require.Equal(t, tc.amount, evidence["amount"])
			require.Equal(t, "USD", evidence["currency"])
			if tc.matchID != "" {
				require.Equal(t, tc.matchID, evidence["email_match_customer_id"])
				require.NoError(t, database.DataPool().QueryRow(t.Context(),
					`SELECT count(*) FROM `+schema+`.invoices WHERE merchant_id = $1 AND customer_id = $2`,
					mid.UUID(), currentEmailOwner).Scan(&count))
				require.Zero(t, count)
			} else {
				require.Equal(t, tc.vault, evidence["vault"])
			}

			var parked []byte
			require.NoError(t, database.DataPool().QueryRow(t.Context(),
				`SELECT it.body->'transaction' FROM `+schema+`.incidents i JOIN `+schema+`.incident_items it ON it.incident_id = i.id
				 WHERE i.merchant_id = $1 AND i.psp_id = $2 AND i.type = $3 AND i.subject = $4 AND i.state = 'open'
				   AND it.key = $5 AND it.cleared_at IS NULL`,
				mid.UUID(), pspID, incidents.OrphanUnplaced, string(blocks.ChargeUnknown(pspID, tc.id)), "transaction:"+tc.id).Scan(&parked))
			require.NotContains(t, string(parked), reusedEmail)
			var receipt nmiint.QueryTransaction
			require.NoError(t, json.Unmarshal(parked, &receipt))
			require.Equal(t, tc.id, receipt.TransactionID)
			require.Equal(t, tc.vault, receipt.Vault())
			require.Empty(t, receipt.Email)
			require.NoError(t, qualifyNMITransaction(receipt))
			require.True(t, hasMoneyMovement(normalizeNMITransaction(receipt)))

			if tc.vault == "" {
				return
			}
			// Remove the conflicting card link and replay the parked receipt twice.
			require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `DELETE FROM `+schema+`.payment_methods
				 WHERE merchant_id = $1 AND psp_id = $2 AND rail_customer_ref = $3`, mid.UUID(), pspID, tc.vault)
				return err
			}))
			for range 2 {
				require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
					return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, []nmiint.QueryTransaction{receipt}, true, nil, now)
				}))
			}
			var owner uuid.UUID
			var invoiceID *uuid.UUID
			require.NoError(t, database.DataPool().QueryRow(t.Context(),
				`SELECT customer_id, invoice_id FROM `+schema+`.payments WHERE merchant_id = $1 AND psp_id = $2 AND transaction_id = $3`,
				mid.UUID(), pspID, tc.id).Scan(&owner, &invoiceID))
			require.Equal(t, currentEmailOwner, owner)
			require.NotNil(t, invoiceID)
			require.NoError(t, database.DataPool().QueryRow(t.Context(),
				`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND psp_id = $2 AND transaction_id = $3`,
				mid.UUID(), pspID, tc.id).Scan(&count))
			require.Equal(t, 1, count)
		})
	}

	// Unknown-schedule charges raised High history_unknown_schedule with PSP, charge_count=2, summed amount=25000000, currency=USD.
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT severity, psp_id, evidence FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND subject = $3 AND state = 'open'`,
		mid.UUID(), incidents.ProviderUnapplied, reconcile.HistoryUnknownSchedule).Scan(&sev, &gotPSP, &rawEv))
	require.Equal(t, string(incidents.High), sev)
	require.NotNil(t, gotPSP)
	require.Equal(t, pspID, *gotPSP)
	var unkSchedEv map[string]any
	require.NoError(t, json.Unmarshal(rawEv, &unkSchedEv))
	require.Equal(t, float64(2), unkSchedEv["charge_count"])
	require.Equal(t, "25000000", unkSchedEv["amount"])
	require.Equal(t, "USD", unkSchedEv["currency"])
}

func TestNMIHistoryUnpricedSubscriptionChargesParkedInsteadOfDropped(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	at := now.Add(-10 * 24 * time.Hour)

	database, schema, mid, pspID, prodID, _, custID := seedNMIWebhookFixture(t, "nmi_unpriced_park", now)
	mctx := merchant.WithID(t.Context(), mid)
	subWithPlan := uuid.New()
	subNoPlan := uuid.New()

	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		pmID := uuid.New()
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault_unpriced", RailMethodRef: "1", PspID: &pspID, CreatedAt: at, UpdatedAt: at,
		}); err != nil {
			return err
		}
		// Subscription A: price_id IS NULL, provider_schedules has remote_plan_id = "plan_unmapped_99".
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at)
			 VALUES ($1, $2, $3, $4, NULL, $5, $6, 'nmi', 'nmi_schedule', true, 'sched_unpriced_plan', 'active', $7)`,
			mid.UUID(), subWithPlan, custID, prodID, pmID, pspID, at.Add(-30*24*time.Hour)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, remote_plan_id, observed_at, observation_source)
			 VALUES ($1, $2, 'nmi', 'sched_unpriced_plan', 'active', 'plan_unmapped_99', $3, 'roster')`,
			mid.UUID(), pspID, now); err != nil {
			return err
		}
		// Subscription B: price_id IS NULL, no provider_schedules row at all.
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, ended_at, end_reason)
			 VALUES ($1, $2, $3, $4, NULL, $5, $6, 'nmi', 'nmi_schedule', true, 'sched_unpriced_noplan', 'ended', $7, $8, 'unknown')`,
			mid.UUID(), subNoPlan, custID, prodID, pmID, pspID, at.Add(-30*24*time.Hour), at.Add(24*time.Hour)); err != nil {
			return err
		}
		return nil
	}))

	client := newNMIHistoryTestClient(t, mid, pspID, nil)
	lc := newNMIHistoryTestLifecycle(database, now)

	txns := []nmiint.QueryTransaction{
		{
			TransactionID:   "txn_unpriced_plan_sale",
			SubscriptionID:  "sched_unpriced_plan",
			CustomerVaultID: "vault_unpriced",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "29.00", ActionType: "sale", Date: at.Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
		{
			TransactionID:   "txn_unpriced_noplan_sale",
			SubscriptionID:  "sched_unpriced_noplan",
			CustomerVaultID: "vault_unpriced",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount: "39.00", ActionType: "sale", Date: at.Format(nmiint.QueryTimeFormat), Success: "1",
			}},
		},
	}

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, txns, true, nil, now)
	}))

	// Subscription A's charge parked under blocks.PriceUnmapped(pspID, "plan_unmapped_99").
	var parkedCount int
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.incident_items ii
		 JOIN `+schema+`.incidents i ON i.merchant_id = ii.merchant_id AND i.id = ii.incident_id
		 WHERE ii.merchant_id = $1 AND i.type = $2 AND i.subject = $3 AND ii.key = 'transaction:txn_unpriced_plan_sale' AND ii.cleared_at IS NULL`,
		mid.UUID(), incidents.OrphanUnplaced, string(blocks.PriceUnmapped(pspID, "plan_unmapped_99"))).Scan(&parkedCount))
	require.Equal(t, 1, parkedCount, "money-moving charge on unpriced subscription with remote_plan_id must park under blocks.PriceUnmapped")

	// Subscription B's charge escalated to High provider.unapplied / history_price_unknown with PSP, amount, currency.
	var sev string
	var gotPSP *uuid.UUID
	var rawEv []byte
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT severity, psp_id, evidence FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND subject = 'history_price_unknown' AND state = 'open'`,
		mid.UUID(), incidents.ProviderUnapplied).Scan(&sev, &gotPSP, &rawEv))
	require.Equal(t, string(incidents.High), sev)
	require.NotNil(t, gotPSP)
	require.Equal(t, pspID, *gotPSP)
	var ev map[string]any
	require.NoError(t, json.Unmarshal(rawEv, &ev))
	require.Equal(t, float64(1), ev["charge_count"])
	require.Equal(t, "39000000", ev["amount"])
	require.Equal(t, "USD", ev["currency"])
}

func TestNMIHistoryAttachesExistingStandalonePaymentAfterProof(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour)
	database, schema, mid, pspID, product, price, customer := seedNMIWebhookFixture(t, "nmi_late_proof", now)
	ctx := merchant.WithID(t.Context(), mid)
	other := uuid.New()
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, plan_id, configuration)
			VALUES ($1,$2,$3,'nmi','late_plan','{}')`, mid.UUID(), price, pspID); err != nil {
			return err
		}
		_, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: customer, Rail: "nmi",
			RailCustomerRef: "vault_late_proof", RailMethodRef: "1", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		})
		return err
	}))
	land := func(id uuid.UUID, schedule string) {
		t.Helper()
		_, err := database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.subscriptions
			(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy,
			 rail_subscription_id, card_subscription, status, started_at, ended_at, end_reason)
			VALUES ($1,$2,$3,$4,$5,$6,'nmi','nmi_schedule',$7,true,'ended',$8,$9,'unknown')`,
			mid.UUID(), id, customer, product, price, pspID, schedule, now.AddDate(0, -2, 0), now)
		require.NoError(t, err)
	}
	land(other, "other")
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return blocks.Keep(ctx, gen.New(tx), mid.UUID(), blocks.Orphan{
			Cause: blocks.PriceUnmapped(pspID, "unmapped"), Kind: blocks.OrphanSubscription, Rail: "nmi", Ref: "target",
			Facts: map[string]any{"customer": "vault_late_proof", "subscription": "target"},
		})
	}))

	var exactReads atomic.Int32
	var namedRow atomic.Bool
	client := newNMIHistoryTestClient(t, mid, pspID, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			require.True(t, r.URL.Path == "/subscriptions/target")
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(nmiint.V5Subscription{
				ID: "target", CustomerVaultID: "vault_late_proof", DelayedCondition: "inactive",
				StartDate: now.AddDate(0, -2, 0).Format("2006-01-02"), Amount: "10.00",
				Plan: &nmiint.V5Plan{ID: "late_plan", DayFrequency: "30"},
			}))
			return
		}
		require.NoError(t, r.ParseForm())
		w.Header().Set("Content-Type", "application/xml")
		switch r.Form.Get("subscription_id") {
		case "other", "other,peer":
			if r.Form.Get("transaction_id") != "" {
				fmt.Fprint(w, "<nm_response/>")
				return
			}
			var scheduleXML string
			if namedRow.Load() {
				scheduleXML = "<subscription_id>other</subscription_id>"
			}
			fmt.Fprintf(w, `<nm_response><transaction><transaction_id>late_proof</transaction_id>%s<customer_vault_id>vault_late_proof</customer_vault_id><currency>USD</currency><condition>complete</condition><action><amount>10.00</amount><action_type>sale</action_type><source>recurring</source><date>%s</date><success>1</success></action></transaction></nm_response>`, scheduleXML, at.Format(nmiint.QueryTimeFormat))
		case "target":
			if r.Form.Get("transaction_id") == "" {
				exactReads.Add(1)
				var lockedCustomer uuid.UUID
				err := database.DataPool().QueryRow(r.Context(), `SELECT id FROM `+schema+`.customers
					WHERE merchant_id=$1 AND id=$2 FOR UPDATE NOWAIT`, mid.UUID(), customer).Scan(&lockedCustomer)
				if !assert.NoError(t, err, "the provider report must run before taking the customer lock") {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				fmt.Fprint(w, "<nm_response><transaction><transaction_id>late_proof</transaction_id></transaction></nm_response>")
				return
			}
			fallthrough
		default:
			fmt.Fprint(w, "<nm_response/>")
		}
	})
	lc := newNMIHistoryTestLifecycle(database, now)
	raw := nmiint.QueryTransaction{TransactionID: "late_proof", CustomerVaultID: "vault_late_proof", Currency: "USD", Condition: "complete",
		Actions: []nmiint.QueryAction{{Amount: "10.00", ActionType: "sale", Source: "recurring", Date: at.Format(nmiint.QueryTimeFormat), Success: "1"}}}
	record := func() {
		t.Helper()
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, []nmiint.QueryTransaction{raw}, true, nil, now)
		}))
	}
	capture := func() (id, invoice uuid.UUID, sub *uuid.UUID) {
		t.Helper()
		var owner uuid.UUID
		var amount int64
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT id, invoice_id, subscription_id, customer_id, amount FROM `+schema+`.payments
			WHERE merchant_id=$1 AND psp_id=$2 AND transaction_id=$3`, mid.UUID(), pspID, raw.TransactionID).Scan(&id, &invoice, &sub, &owner, &amount))
		require.Equal(t, customer, owner)
		require.EqualValues(t, 10_000_000, amount)
		return
	}
	record()
	paymentID, standaloneInvoice, sub := capture()
	require.Nil(t, sub)

	var findings int
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.incident_items
		WHERE merchant_id=$1 AND key='attachment:late_proof' AND cleared_at IS NULL`, mid.UUID()).Scan(&findings))
	require.Equal(t, 1, findings)

	for _, tc := range []struct {
		name     string
		withPeer bool
	}{
		{name: "single schedule with a vault"},
		{name: "batch of schedules with distinct vaults", withPeer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
				existing, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, other)
				if err != nil {
					return err
				}
				reader := &nmiPSPReader{client: client, skipCards: true, pageSubs: map[string]nmiint.V5Subscription{
					"other": {ID: "other", CustomerVaultID: "vault_late_proof", DelayedCondition: "inactive"},
					"peer":  {ID: "peer", CustomerVaultID: "vault_peer", DelayedCondition: "inactive"},
				}}
				subs := []*models.Subscription{existing}
				if tc.withPeer {
					subs = append(subs, &models.Subscription{ID: uuid.New(), RailSubscriptionID: "peer"})
				}
				read := reader.Read(ctx, subs, now)[other]
				require.NoError(t, read.Err)
				require.Len(t, read.Snapshot.Transactions, 1)
				require.Equal(t, "other", read.Snapshot.Transactions[0].SubscriptionID)
				require.False(t, read.Snapshot.Transactions[0].ScheduleProven)
				_, err = reconcile.BackfillSubscriptionPayments(ctx, database, existing, read.Snapshot.Transactions, now, reconcile.HistoryLookback)
				return err
			}))
			_, _, sub := capture()
			require.Nil(t, sub, "a vault-grouped read alone never moves a standalone payment")
		})
	}
	for _, tc := range []struct {
		name, vault string
		named       bool
	}{
		{name: "provider names the schedule", vault: "vault_late_proof", named: true},
		{name: "report filtered by the schedule"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namedRow.Store(tc.named)
			reader := &nmiPSPReader{client: client, skipCards: true, pageSubs: map[string]nmiint.V5Subscription{
				"other": {ID: "other", CustomerVaultID: tc.vault, DelayedCondition: "inactive"},
			}}
			read := reader.Read(ctx, []*models.Subscription{{ID: other, RailSubscriptionID: "other"}}, now)[other]
			require.NoError(t, read.Err)
			require.Len(t, read.Snapshot.Transactions, 1)
			require.Equal(t, "other", read.Snapshot.Transactions[0].SubscriptionID)
			require.True(t, read.Snapshot.Transactions[0].ScheduleProven)
		})
	}
	require.Zero(t, exactReads.Load())

	var target uuid.UUID
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var why string
		var err error
		target, why, _, err = landNMISchedule(ctx, database, client, mid.UUID(), pspID, customer, "target", nil, now)
		require.Empty(t, why)
		return err
	}))
	require.NotEqual(t, uuid.Nil, target)
	require.EqualValues(t, 1, exactReads.Load())
	record()
	require.EqualValues(t, 1, exactReads.Load())

	id, invoice, sub := capture()
	require.Equal(t, paymentID, id)
	require.NotEqual(t, standaloneInvoice, invoice)
	require.NotNil(t, sub)
	require.Equal(t, target, *sub)
	var count int
	var total int64
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*)::int, sum(amount)::bigint FROM `+schema+`.payments
		WHERE merchant_id=$1 AND psp_id=$2`, mid.UUID(), pspID).Scan(&count, &total))
	require.Equal(t, 1, count)
	require.EqualValues(t, 10_000_000, total)
	var billSub, billPayment uuid.UUID
	var status string
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT subscription_id, payment_id, status FROM `+schema+`.invoices
		WHERE merchant_id=$1 AND id=$2`, mid.UUID(), invoice).Scan(&billSub, &billPayment, &status))
	require.Equal(t, target, billSub)
	require.Equal(t, id, billPayment)
	require.Equal(t, "paid", status)
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT status FROM `+schema+`.invoices
		WHERE merchant_id=$1 AND id=$2`, mid.UUID(), standaloneInvoice).Scan(&status))
	require.Equal(t, "void", status)
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.incident_items
		WHERE merchant_id=$1 AND key='attachment:late_proof' AND cleared_at IS NULL`, mid.UUID()).Scan(&count))
	require.Zero(t, count)
}
