package nmi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/reconcile"
)

type placementStubDB struct {
	gen.DBTX
	byRail         map[string]uuid.UUID
	vaultCustomers map[string]uuid.UUID
	emailCustomers map[string][]uuid.UUID
	customerSubs   map[uuid.UUID][]gen.ListCustomerPSPSubscriptionsRow
	queriedRailIDs []string
	queriedVaults  []string
	queriedEmails  []string
	queriedCusts   []uuid.UUID
}

func (db *placementStubDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "ListPSPSubscriptionsByRailID"):
		railIDs := args[2].([]string)
		db.queriedRailIDs = append(db.queriedRailIDs, railIDs...)
		var rows [][]any
		for _, rid := range railIDs {
			if id, ok := db.byRail[rid]; ok {
				rows = append(rows, []any{id, rid})
			}
		}
		return &sliceRows{rows: rows}, nil
	case strings.Contains(sql, "ListPSPVaultCustomers"):
		vaults := args[2].([]string)
		db.queriedVaults = append(db.queriedVaults, vaults...)
		var rows [][]any
		for _, v := range vaults {
			if cid, ok := db.vaultCustomers[v]; ok {
				rows = append(rows, []any{v, cid})
			}
		}
		return &sliceRows{rows: rows}, nil
	case strings.Contains(sql, "ListCustomersByEmail"):
		email := strings.ToLower(strings.TrimSpace(args[1].(string)))
		db.queriedEmails = append(db.queriedEmails, email)
		var rows [][]any
		for _, cid := range db.emailCustomers[email] {
			rows = append(rows, []any{cid})
		}
		return &sliceRows{rows: rows}, nil
	case strings.Contains(sql, "ListCustomerPSPSubscriptions"):
		custIDs := args[2].([]uuid.UUID)
		db.queriedCusts = append(db.queriedCusts, custIDs...)
		var rows [][]any
		for _, cid := range custIDs {
			for _, s := range db.customerSubs[cid] {
				rows = append(rows, []any{
					s.ID, s.CustomerID, s.RailSubscriptionID, s.Status, s.EndReason,
					s.StartedAt, s.EndedAt, s.TermsAmount, s.TermsCurrency,
					s.TermsCadenceHours, s.TermsCadenceMonths, s.PriceAmount,
					s.PriceCurrency, s.PriceCadenceHours, s.PriceCadenceMonths,
					s.EarliestPaymentAt, s.HasDay0Sale,
				})
			}
		}
		return &sliceRows{rows: rows}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", sql)
	}
}

type sliceRows struct {
	pgx.Rows
	rows [][]any
	idx  int
}

func (r *sliceRows) Close()                                       {}
func (r *sliceRows) Err() error                                   { return nil }
func (r *sliceRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *sliceRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *sliceRows) RawValues() [][]byte                          { return nil }
func (r *sliceRows) Conn() *pgx.Conn                              { return nil }
func (r *sliceRows) Values() ([]any, error)                       { return r.rows[r.idx-1], nil }

func (r *sliceRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *sliceRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	if len(dest) != len(row) {
		return fmt.Errorf("scan column mismatch: got %d, want %d", len(dest), len(row))
	}
	for i := range dest {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = row[i].(uuid.UUID)
		case *string:
			*d = row[i].(string)
		case **string:
			*d = row[i].(*string)
		case **time.Time:
			*d = row[i].(*time.Time)
		case **int64:
			*d = row[i].(*int64)
		case **int32:
			*d = row[i].(*int32)
		case *time.Time:
			*d = row[i].(time.Time)
		case *bool:
			*d = row[i].(bool)
		default:
			return fmt.Errorf("unsupported scan dest %T", dest[i])
		}
	}
	return nil
}

type countingTransport struct {
	calls atomic.Int32
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return nil, fmt.Errorf("unexpected NMI HTTP request: %s %s", r.Method, r.URL.String())
}

func newZeroCallNMIClient(t *testing.T) (*nmiint.NMIClient, *countingTransport) {
	t.Helper()
	tr := &countingTransport{}
	client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), uuid.New(), uuid.New(), "gateway", &billing.NMIPSP{
		SecurityKey: "key",
		Environment: billing.EnvironmentTest,
	})
	require.NoError(t, err)
	client.LoopbackFixture = true
	client.QueryURL = "http://127.0.0.1:9/api/query.php"
	client.UseTransport(tr)
	return client, tr
}

func TestNormalizeNMITransactionPopulatesRecurringScheduleIDAndPreservesRefundLink(t *testing.T) {
	at := "20261120120000"

	t.Run("vaultless_recurring_sale_populates_subscription_id", func(t *testing.T) {
		raw := nmiint.QueryTransaction{
			TransactionID:         "12829570369",
			OriginalTransactionID: "4823304363",
			Condition:             "complete",
			Currency:              "USD",
			Actions: []nmiint.QueryAction{
				{Amount: "29.99", ActionType: "sale", Date: at, Success: "1", Source: "recurring"},
				{Amount: "29.99", ActionType: "settle", Date: at, Success: "1", Source: "internal"},
			},
		}
		require.NoError(t, qualifyNMITransaction(raw))
		txns := normalizeNMITransaction(raw)
		require.Len(t, txns, 1)
		require.Equal(t, reconcile.TransactionTypeSale, txns[0].Type)
		require.Equal(t, "4823304363", txns[0].SubscriptionID)
		require.Empty(t, txns[0].OriginalTransactionID)
	})

	t.Run("declined_recurring_attempt_populates_subscription_id", func(t *testing.T) {
		raw := nmiint.QueryTransaction{
			TransactionID:         "12829570370",
			OriginalTransactionID: "4823304363",
			Condition:             "failed",
			Currency:              "USD",
			Actions: []nmiint.QueryAction{
				{Amount: "29.99", ActionType: "sale", Date: at, Success: "0", Source: "recurring", ResponseCode: "202"},
			},
		}
		require.NoError(t, qualifyNMITransaction(raw))
		txns := normalizeNMITransaction(raw)
		require.Len(t, txns, 1)
		require.Equal(t, reconcile.TransactionTypeDecline, txns[0].Type)
		require.Equal(t, "4823304363", txns[0].SubscriptionID)
	})

	t.Run("separate_refund_never_sets_subscription_id_and_keeps_original_sale_id", func(t *testing.T) {
		raw := nmiint.QueryTransaction{
			TransactionID:         "12829999001",
			OriginalTransactionID: "12829570369",
			CustomerID:            "vault_1",
			Condition:             "complete",
			Currency:              "USD",
			Actions: []nmiint.QueryAction{
				{Amount: "-29.99", ActionType: "refund", Date: at, Success: "1", Source: "api"},
			},
		}
		require.NoError(t, qualifyNMITransaction(raw))
		txns := normalizeNMITransaction(raw)
		require.Len(t, txns, 1)
		require.Equal(t, reconcile.TransactionTypeRefund, txns[0].Type)
		require.Empty(t, txns[0].SubscriptionID)
		require.Equal(t, "12829570369", txns[0].OriginalTransactionID)
	})

	t.Run("inline_refund_on_recurring_sale_links_to_sale_not_schedule_id", func(t *testing.T) {
		raw := nmiint.QueryTransaction{
			TransactionID:         "12829570369",
			OriginalTransactionID: "4823304363",
			Condition:             "complete",
			Currency:              "USD",
			Actions: []nmiint.QueryAction{
				{Amount: "29.99", ActionType: "sale", Date: at, Success: "1", Source: "recurring"},
				{Amount: "-10.00", ActionType: "refund", Date: at, Success: "1", Source: "api"},
			},
		}
		require.NoError(t, qualifyNMITransaction(raw))
		txns := normalizeNMITransaction(raw)
		require.Len(t, txns, 2)
		require.Equal(t, reconcile.TransactionTypeSale, txns[0].Type)
		require.Equal(t, "4823304363", txns[0].SubscriptionID)
		require.Equal(t, reconcile.TransactionTypeRefund, txns[1].Type)
		require.Equal(t, "4823304363", txns[1].SubscriptionID)
		require.Equal(t, "12829570369", txns[1].OriginalTransactionID)
	})
}

func TestPlaceNMIChargesRecurringOriginalTransactionIDAndRefunds(t *testing.T) {
	merchantID, pspID := uuid.New(), uuid.New()
	subVaultless := uuid.New()
	subMultiA, subMultiB := uuid.New(), uuid.New()
	subRefundCust := uuid.New()
	custMulti, custRefund := uuid.New(), uuid.New()

	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	chargeAt := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	at := chargeAt.Format(nmiint.QueryTimeFormat)

	stub := &placementStubDB{
		byRail: map[string]uuid.UUID{
			"4823304363": subVaultless,
			"5000000001": subMultiA,
			"5000000002": subMultiB,
		},
		vaultCustomers: map[string]uuid.UUID{
			"vault_multi":  custMulti,
			"vault_refund": custRefund,
		},
		customerSubs: map[uuid.UUID][]gen.ListCustomerPSPSubscriptionsRow{
			custMulti: {
				{
					ID:                 subMultiA,
					CustomerID:         custMulti,
					RailSubscriptionID: ptrStr("5000000001"),
					Status:             string(models.StatusActive),
					StartedAt:          ptrTime(started),
				},
				{
					ID:                 subMultiB,
					CustomerID:         custMulti,
					RailSubscriptionID: ptrStr("5000000002"),
					Status:             string(models.StatusActive),
					StartedAt:          ptrTime(started),
				},
			},
			custRefund: {
				{
					ID:                 subRefundCust,
					CustomerID:         custRefund,
					RailSubscriptionID: ptrStr("6000000001"),
					Status:             string(models.StatusActive),
					StartedAt:          ptrTime(started),
				},
			},
		},
	}

	makeRawCharge := func(raw nmiint.QueryTransaction) *nmiCharge {
		require.NoError(t, qualifyNMITransaction(raw))
		txns := normalizeNMITransaction(raw)
		require.NotEmpty(t, txns)
		return &nmiCharge{raw: raw, txns: txns}
	}

	// 1. Vaultless approved recurring renewal (empty subscription_id, empty vault).
	vaultlessApproved := makeRawCharge(nmiint.QueryTransaction{
		TransactionID:         "12829570369",
		OriginalTransactionID: "4823304363",
		Condition:             "complete",
		Currency:              "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "29.99", ActionType: "sale", Date: at, Success: "1", Source: "recurring"},
		},
	})

	// 2. Vaultless declined recurring attempt (empty subscription_id, empty vault).
	vaultlessDeclined := makeRawCharge(nmiint.QueryTransaction{
		TransactionID:         "12829570370",
		OriginalTransactionID: "4823304363",
		Condition:             "failed",
		Currency:              "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "29.99", ActionType: "sale", Date: at, Success: "0", Source: "recurring", ResponseCode: "202"},
		},
	})

	// 3. Vaulted multi-schedule customer recurring renewal: must resolve directly
	//    without calling tieByFilteredReport despite having two spanning schedules.
	vaultedMulti := makeRawCharge(nmiint.QueryTransaction{
		TransactionID:         "12829570371",
		OriginalTransactionID: "5000000002",
		CustomerID:            "vault_multi",
		Condition:             "complete",
		Currency:              "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "19.99", ActionType: "sale", Date: at, Success: "1", Source: "recurring"},
		},
	})

	// 4. Vaulted customer recurring renewal for a schedule OpenRails does not hold yet.
	unknownSched := makeRawCharge(nmiint.QueryTransaction{
		TransactionID:         "12829570372",
		OriginalTransactionID: "9999999999",
		CustomerID:            "vault_multi",
		Condition:             "complete",
		Currency:              "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "9.99", ActionType: "sale", Date: at, Success: "1", Source: "recurring"},
		},
	})

	// 5. Refund whose original_transaction_id is the refunded sale's transaction id:
	//    must NOT be treated as a schedule id or placed in unknown, and must attach
	//    cleanly to the customer's spanning subscription via vault.
	refundCharge := makeRawCharge(nmiint.QueryTransaction{
		TransactionID:         "12829999001",
		OriginalTransactionID: "12829570369",
		CustomerID:            "vault_refund",
		Condition:             "complete",
		Currency:              "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "-29.99", ActionType: "refund", Date: at, Success: "1", Source: "api"},
		},
	})

	byID := map[string]*nmiCharge{
		"12829570369": vaultlessApproved,
		"12829570370": vaultlessDeclined,
		"12829570371": vaultedMulti,
		"12829570372": unknownSched,
		"12829999001": refundCharge,
	}
	order := []string{"12829570369", "12829570370", "12829570371", "12829570372", "12829999001"}

	client, tr := newZeroCallNMIClient(t)
	unknown, unknownCustomer, err := placeNMICharges(t.Context(), gen.New(stub), client, merchantID, pspID, byID, order)
	require.NoError(t, err)
	require.Zero(t, tr.calls.Load(), "expected zero tieByFilteredReport NMI API calls")

	// Vaultless recurring charges placed directly onto matching subscription.
	require.Equal(t, subVaultless, vaultlessApproved.sub)
	require.Equal(t, "4823304363", vaultlessApproved.txns[0].SubscriptionID)
	require.Equal(t, subVaultless, vaultlessDeclined.sub)
	require.Equal(t, "4823304363", vaultlessDeclined.txns[0].SubscriptionID)

	// Vaulted multi-schedule customer resolved directly to subMultiB with zero filtered reports.
	require.Equal(t, subMultiB, vaultedMulti.sub)
	require.Equal(t, "5000000002", vaultedMulti.txns[0].SubscriptionID)

	// Unknown recurring schedule on a known customer vault routed into unknown map
	// keyed by RecurringScheduleID(), matching recordNMIHistory's skip guard.
	require.Equal(t, uuid.Nil, unknownSched.sub)
	require.Equal(t, []string{"12829570372"}, unknown["9999999999"])
	require.Equal(t, custMulti, unknownCustomer["9999999999"])
	require.NotNil(t, unknown[unknownSched.raw.RecurringScheduleID()])

	// Refund attached cleanly to subRefundCust and never queried or treated as a schedule id.
	require.Equal(t, subRefundCust, refundCharge.sub)
	require.Empty(t, refundCharge.txns[0].SubscriptionID)
	require.Equal(t, "12829570369", refundCharge.txns[0].OriginalTransactionID)
	require.Nil(t, unknown["12829570369"])
	require.False(t, slices.Contains(stub.queriedRailIDs, "12829570369"), "refund original_transaction_id must never be queried as a rail_subscription_id")
}

func TestPlaceNMIChargesVaultlessEmailAttribution(t *testing.T) {
	merchantID, pspID := uuid.New(), uuid.New()
	custSpan, custNoSub, custAmbigA, custAmbigB, custUnlinked := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	subSpan := uuid.New()

	started := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	day0At := started.Add(-10 * time.Minute)
	at := day0At.Format(nmiint.QueryTimeFormat)

	stub := &placementStubDB{
		byRail:         map[string]uuid.UUID{},
		vaultCustomers: map[string]uuid.UUID{},
		emailCustomers: map[string][]uuid.UUID{
			"alice@example.com":    {custSpan},
			"oneoff@example.com":   {custNoSub},
			"shared@example.com":   {custAmbigA, custAmbigB},
			"unlinked@example.com": {custUnlinked},
		},
		customerSubs: map[uuid.UUID][]gen.ListCustomerPSPSubscriptionsRow{
			custSpan: {
				{
					ID:                 subSpan,
					CustomerID:         custSpan,
					RailSubscriptionID: ptrStr("sched_span"),
					Status:             string(models.StatusActive),
					StartedAt:          ptrTime(started),
					TermsAmount:        ptrInt64(23_000_000),
					TermsCurrency:      ptrStr("USD"),
					TermsCadenceHours:  ptrInt32(720),
				},
			},
		},
	}

	makeRawCharge := func(raw nmiint.QueryTransaction) *nmiCharge {
		require.NoError(t, qualifyNMITransaction(raw))
		txns := normalizeNMITransaction(raw)
		require.NotEmpty(t, txns)
		return &nmiCharge{raw: raw, txns: txns}
	}

	// 1. Vaultless Day-0 sale matching unique email + spanning subscription.
	day0Span := makeRawCharge(nmiint.QueryTransaction{
		TransactionID: "tx_day0_span",
		Email:         "  ALICE@Example.com ",
		Condition:     "complete",
		Currency:      "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "23.00", ActionType: "sale", Date: at, Success: "1", Source: "api"},
		},
	})
	// A standalone signup sale before the schedule starts, within one cadence.
	day0PreStart := makeRawCharge(nmiint.QueryTransaction{
		TransactionID: "tx_day0_pre_start",
		Email:         "alice@example.com",
		Condition:     "complete",
		Currency:      "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "23.00", ActionType: "sale", Date: started.AddDate(0, 0, -10).Format(nmiint.QueryTimeFormat), Success: "1", Source: "api"},
		},
	})
	// The same amount and email are insufficient outside the cadence window.
	tooEarly := makeRawCharge(nmiint.QueryTransaction{
		TransactionID: "tx_too_early",
		Email:         "alice@example.com",
		Condition:     "complete",
		Currency:      "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "23.00", ActionType: "sale", Date: started.AddDate(0, 0, -60).Format(nmiint.QueryTimeFormat), Success: "1", Source: "api"},
		},
	})
	// 2. Vaultless standalone purchase matching unique email with no subscription.
	oneOff := makeRawCharge(nmiint.QueryTransaction{
		TransactionID: "tx_oneoff",
		Email:         "oneoff@example.com",
		Condition:     "complete",
		Currency:      "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "9.99", ActionType: "sale", Date: at, Success: "1", Source: "api"},
		},
	})
	// 3. Vaultless Day-0 decline on same unique email + spanning subscription.
	day0Decline := makeRawCharge(nmiint.QueryTransaction{
		TransactionID: "tx_day0_decl",
		Email:         "alice@example.com",
		Condition:     "failed",
		Currency:      "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "23.00", ActionType: "sale", Date: at, Success: "0", Source: "api", ResponseCode: "200"},
		},
	})
	// 4. Ambiguous email (2 customers share email): must never guess.
	ambig := makeRawCharge(nmiint.QueryTransaction{
		TransactionID: "tx_ambig",
		Email:         "shared@example.com",
		Condition:     "complete",
		Currency:      "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "23.00", ActionType: "sale", Date: at, Success: "1", Source: "api"},
		},
	})
	// 5. Unknown email: stays unplaced.
	unknownEmail := makeRawCharge(nmiint.QueryTransaction{
		TransactionID: "tx_unknown_email",
		Email:         "nobody@example.com",
		Condition:     "complete",
		Currency:      "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "23.00", ActionType: "sale", Date: at, Success: "1", Source: "api"},
		},
	})
	// 6. Charge WITH an unlinked vault must NOT fall back to email (preserves CustomerUnlinked orphan flow).
	unlinkedVault := makeRawCharge(nmiint.QueryTransaction{
		TransactionID: "tx_unlinked_vault",
		CustomerID:    "vault_missing",
		Email:         "unlinked@example.com",
		Condition:     "complete",
		Currency:      "USD",
		Actions: []nmiint.QueryAction{
			{Amount: "23.00", ActionType: "sale", Date: at, Success: "1", Source: "api"},
		},
	})

	byID := map[string]*nmiCharge{
		"tx_day0_pre_start": day0PreStart,
		"tx_too_early":      tooEarly,
		"tx_day0_span":      day0Span,
		"tx_oneoff":         oneOff,
		"tx_day0_decl":      day0Decline,
		"tx_ambig":          ambig,
		"tx_unknown_email":  unknownEmail,
		"tx_unlinked_vault": unlinkedVault,
	}
	order := []string{"tx_day0_span", "tx_day0_pre_start", "tx_too_early", "tx_oneoff", "tx_day0_decl", "tx_ambig", "tx_unknown_email", "tx_unlinked_vault"}

	client, tr := newZeroCallNMIClient(t)
	_, _, err := placeNMICharges(t.Context(), gen.New(stub), client, merchantID, pspID, byID, order)
	require.NoError(t, err)
	require.Zero(t, tr.calls.Load())

	require.Equal(t, custSpan, day0Span.customer)
	require.Equal(t, subSpan, day0Span.sub)

	require.Equal(t, custSpan, day0PreStart.customer)
	require.Equal(t, subSpan, day0PreStart.sub)
	require.Equal(t, nmiAttributionDay0Sale, day0PreStart.txns[0].PaymentMetadata[nmiAttributionMetaKey])

	require.Equal(t, uuid.Nil, tooEarly.customer)
	require.Equal(t, uuid.Nil, tooEarly.sub)
	require.Equal(t, custSpan, tooEarly.emailMatch)

	require.Equal(t, custSpan, day0Decline.customer)
	require.Equal(t, subSpan, day0Decline.sub)

	require.Equal(t, uuid.Nil, oneOff.customer)
	require.Equal(t, uuid.Nil, oneOff.sub)

	require.Equal(t, uuid.Nil, ambig.customer)
	require.Equal(t, uuid.Nil, ambig.sub)

	require.Equal(t, uuid.Nil, unknownEmail.customer)
	require.Equal(t, uuid.Nil, unknownEmail.sub)

	require.Equal(t, uuid.Nil, unlinkedVault.customer)
	require.Equal(t, uuid.Nil, unlinkedVault.sub)
	require.False(t, slices.Contains(stub.queriedEmails, "unlinked@example.com"))
	// alice@example.com was queried once across all four receipts.
	aliceQueries := 0
	for _, e := range stub.queriedEmails {
		if e == "alice@example.com" {
			aliceQueries++
		}
	}
	require.Equal(t, 1, aliceQueries)
}
