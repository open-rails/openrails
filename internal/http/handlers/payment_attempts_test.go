package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
)

type stubDirectory struct {
	contacts map[uuid.UUID]identity.Contact
}

func (s stubDirectory) Contacts(_ context.Context, _ billing.MerchantID, ids []uuid.UUID) (map[uuid.UUID]identity.Contact, error) {
	out := make(map[uuid.UUID]identity.Contact, len(ids))
	for _, id := range ids {
		if c, ok := s.contacts[id]; ok {
			out[id] = c
		}
	}
	return out, nil
}

func (s stubDirectory) Search(_ context.Context, _ billing.MerchantID, _ string, _ int) ([]identity.Contact, error) {
	return nil, nil
}

func (s stubDirectory) SearchCustomers(_ context.Context, _ billing.MerchantID, _ string, _ int, _ identity.CustomerFilter) ([]identity.Contact, error) {
	return nil, nil
}

func TestGetPaymentAttempt_IncludesContactAndPaymentsSortByOccurredAt(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "pay_attempts_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	pspID := uuid.New()
	custID := uuid.New()
	attemptID := uuid.New()
	invOld, invNew := uuid.New(), uuid.New()
	payOldOccurredInsertedLater := uuid.New()
	payNewOccurredInsertedEarlier := uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "pa-"+uuid.NewString()[:8])
	require.NoError(t, err)

	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'acct_1')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
			merchant_id, id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
			amount, currency, attempted_at, step, outcome, decline_cause, reason, action
		) VALUES ($1, $2, $3, $4, 'nmi', 'initial', 'engine', 'saved', 'openrails', 'response',
			20000000, 'USD', $5, '', 'declined', 'issuer', 'insufficient_funds', 'retry')`,
			mid.UUID(), attemptID, custID, pspID, now); err != nil {
			return err
		}
		for i, inv := range []uuid.UUID{invOld, invNew} {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
				merchant_id, id, customer_id, number, origin, status, payment_status, collection_method, currency, subtotal, total, finalized_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, 'merchant', 'open', 'requires_payment_method', 'send_invoice', 'USD', 20000000, 20000000, $5, $5, $5)`,
				mid.UUID(), inv, custID, i+1, now); err != nil {
				return err
			}
		}
		// Backfilled payment: occurred 6 months ago, but inserted today (newer created_at).
		if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (
			merchant_id, id, customer_id, psp_id, rail, channel, transaction_id, invoice_id,
			amount, currency, occurred_at, created_at
		) VALUES ($1, $2, $3, $4, 'nmi', 'rail', 'tx-old', $5, 20000000, 'USD', $6, $7)`,
			mid.UUID(), payOldOccurredInsertedLater, custID, pspID, invOld, now.AddDate(0, -6, 0), now); err != nil {
			return err
		}
		// Recent payment: occurred yesterday, inserted yesterday (older created_at than backfill).
		_, err := tx.Exec(ctx, `INSERT INTO billing.payments (
			merchant_id, id, customer_id, psp_id, rail, channel, transaction_id, invoice_id,
			amount, currency, occurred_at, created_at
		) VALUES ($1, $2, $3, $4, 'nmi', 'rail', 'tx-new', $5, 20000000, 'USD', $6, $7)`,
			mid.UUID(), payNewOccurredInsertedEarlier, custID, pspID, invNew, now.Add(-24*time.Hour), now.Add(-24*time.Hour))
		return err
	})
	require.NoError(t, err)

	// 1. GetPaymentAttempt attaches CustomerContact from directory.
	rt := &app.Runtime{
		DB:                 database,
		Collector:          &checkout.Collector{},
		EntitlementService: &entitlements.EntitlementService{},
		Contacts: stubDirectory{
			contacts: map[uuid.UUID]identity.Contact{
				custID: {Email: "alice@example.com", Username: "alice"},
			},
		},
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/payment-attempts/"+billing.PaymentAttemptID(attemptID).String(), nil)
	req = req.WithContext(mctx)
	req.SetPathValue("id", billing.PaymentAttemptID(attemptID).String())
	r := httprequest.New(logger, rec, req, rt)
	GetPaymentAttempt(r)
	require.Equal(t, http.StatusOK, rec.Code)

	var got billing.PaymentAttempt
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.NotNil(t, got.CustomerContact)
	require.NotNil(t, got.CustomerContact.Email)
	require.Equal(t, "alice@example.com", *got.CustomerContact.Email)
	require.NotNil(t, got.CustomerContact.Username)
	require.Equal(t, "alice", *got.CustomerContact.Username)

	// 2. PaymentService.ListPage orders by occurred_at DESC across keyset pages (not backfill created_at).
	paySvc := payments.NewPaymentService(database)
	page1, err := paySvc.ListPage(mctx, billing.PaymentListParams{PageRequest: billing.PageRequest{Limit: 1}})
	require.NoError(t, err)
	require.Len(t, page1.Items, 1)
	require.Equal(t, payNewOccurredInsertedEarlier, page1.Items[0].ID, "payment that occurred more recently must sort before newer-inserted backfill")
	require.True(t, page1.HasMore)

	page2, err := paySvc.ListPage(mctx, billing.PaymentListParams{PageRequest: billing.PageRequest{Limit: 1, Cursor: page1.Next}})
	require.NoError(t, err)
	require.Len(t, page2.Items, 1)
	require.Equal(t, payOldOccurredInsertedLater, page2.Items[0].ID, "backfilled payment follows on page 2")
	require.False(t, page2.HasMore)
}
