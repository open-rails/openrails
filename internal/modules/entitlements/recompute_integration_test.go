//go:build integration

package entitlements

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

type stubConfigStore struct {
	policy *billing.DunningPolicy
}

func (s *stubConfigStore) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "test", billing.MerchantSettings{DunningPolicy: s.policy}, nil
}
func (s *stubConfigStore) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (s *stubConfigStore) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (s *stubConfigStore) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (s *stubConfigStore) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (s *stubConfigStore) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

func TestDerivedSubscriptionAccess_PG18(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "derived_acc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	cfgStore := &stubConfigStore{}
	database.SetMerchantConfig(cfgStore)

	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	prodID := uuid.New()
	priceID := uuid.New()
	pspNMI := uuid.New()
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "da-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived, entitlements)
			VALUES ($1, $2, 'pro', 'Pro', 'core', 1, false, ARRAY['pro:member'])`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, access_duration_hours, archived, revision, edits)
			VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)`, mid.UUID(), priceID, prodID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'live', 'gw-1')`, mid.UUID(), pspNMI)
		return err
	}))

	svc := NewEntitlementService(database, clockwork.NewFakeClockAt(now))

	t.Run("PushAccess refuses subscription and grace source types", func(t *testing.T) {
		custID := uuid.New()
		end := now.Add(24 * time.Hour)
		for _, src := range []models.AccessSourceType{models.AccessSourceSubscription, models.AccessSourceGrace} {
			_, err := svc.PushAccess(mctx, PushAccessParams{
				UserID:     custID.String(),
				CustomerID: custID,
				ProductID:  prodID,
				SourceType: src,
				SourceID:   uuid.NewString(),
				EndsAt:     &end,
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), "derived on read")
		}
	})

	t.Run("active subscription derives access, grace, and refuses direct revoke naming subID", func(t *testing.T) {
		custID := uuid.New()
		subID := uuid.New()
		pStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		pEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, 'active', $7, $7, $8, true, $9)`,
				mid.UUID(), subID, custID, prodID, priceID, pspNMI, pStart, pEnd, now); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot
			) VALUES ($1, $2, $3, $4, 0, true, $5, $6, true)`,
				mid.UUID(), uuid.New(), subID, custID, prodID, priceID)
			return err
		}))

		// No derived rows exist in billing.product_access.
		var paCount int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.product_access WHERE merchant_id = $1 AND customer_id = $2`,
			mid.UUID(), custID).Scan(&paCount))
		require.Equal(t, 0, paCount)

		// Check returns entitled at now.
		held, err := svc.Check(mctx, custID, billing.CheckEntitlementsParams{CustomerID: billing.CustomerID(custID), Entitlements: []string{"pro:member"}, At: now})
		require.NoError(t, err)
		require.True(t, held.Entitlements["pro:member"])

		// ListProductAccessPage returns synthesized subscription + grace windows.
		rows, more, err := svc.ListProductAccessPage(mctx, ProductAccessFilter{Customers: []uuid.UUID{custID}}, nil, 20)
		require.NoError(t, err)
		require.False(t, more)
		require.Len(t, rows, 2)
		var subWindowID uuid.UUID
		for _, r := range rows {
			if r.SourceType == string(models.AccessSourceSubscription) {
				subWindowID = r.ID
				require.Equal(t, subID.String(), r.SourceID)
			}
		}
		require.NotEqual(t, uuid.Nil, subWindowID)

		// Revoking the derived subscription window returns 409 resource_conflict naming subID.
		_, err = svc.RevokeProductAccessAsOf(mctx, subWindowID, models.AccessRevokeAdmin, &now)
		require.Error(t, err)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusConflict, ae.Status)
		require.Equal(t, billing.CodeResourceConflict, ae.Code)
		require.Contains(t, ae.Message, billing.SubscriptionID(subID).String())
	})

	t.Run("policy changes apply immediately on read without backfills", func(t *testing.T) {
		custID := uuid.New()
		subID := uuid.New()
		pStart := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		pEnd := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC) // past now (2026-03-20)

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, 'past_due', $7, $7, $8, true, $9)`,
				mid.UUID(), subID, custID, prodID, priceID, pspNMI, pStart, pEnd, now); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
				merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot
			) VALUES ($1, $2, $3, $4, 0, true, $5, $6, true)`,
				mid.UUID(), uuid.New(), subID, custID, prodID, priceID)
			return err
		}))

		// Default policy: keep access during dunning -> entitled.
		cfgStore.policy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessKeep}
		held, err := svc.Check(mctx, custID, billing.CheckEntitlementsParams{CustomerID: billing.CustomerID(custID), Entitlements: []string{"pro:member"}, At: now})
		require.NoError(t, err)
		require.True(t, held.Entitlements["pro:member"])

		// Flip merchant policy to suspend during dunning -> immediately not entitled on read!
		cfgStore.policy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessSuspend}
		held, err = svc.Check(mctx, custID, billing.CheckEntitlementsParams{CustomerID: billing.CustomerID(custID), Entitlements: []string{"pro:member"}, At: now})
		require.NoError(t, err)
		require.False(t, held.Entitlements["pro:member"])

		// Restore keep policy for subsequent subtests.
		cfgStore.policy = nil
	})

	t.Run("order independence between paid invoice and schedule read", func(t *testing.T) {
		pStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		pEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		runOrder := func(invoiceFirst bool) (bool, int64) {
			custID := uuid.New()
			subID := uuid.New()
			invID := uuid.New()
			payID := uuid.New()
			invNum := int64(100)
			if invoiceFirst {
				invNum = 101
			}

			seedSub := func() {
				require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, mid.UUID(), custID); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
						merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
						status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot, provider_read_at
					) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $7, $7, $8, true, $9)
					ON CONFLICT (merchant_id, id) DO UPDATE SET current_period_starts_at = EXCLUDED.current_period_starts_at, current_period_ends_at = EXCLUDED.current_period_ends_at, provider_read_at = EXCLUDED.provider_read_at`,
						mid.UUID(), subID, custID, prodID, priceID, pspNMI, pStart, pEnd, now); err != nil {
						return err
					}
					_, err := tx.Exec(ctx, `INSERT INTO billing.subscription_items (
						merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot
					) VALUES ($1, $2, $3, $4, 0, true, $5, $6, true) ON CONFLICT DO NOTHING`,
						mid.UUID(), uuid.New(), subID, custID, prodID, priceID)
					return err
				}))
			}
			seedInvoice := func() {
				require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, mid.UUID(), custID); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
						merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
						status, started_at, provider_access_default_snapshot
					) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $7, true) ON CONFLICT DO NOTHING`,
						mid.UUID(), subID, custID, prodID, priceID, pspNMI, pStart); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
						merchant_id, id, customer_id, origin, status, payment_status, currency,
						subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner,
						subscription_id, period_starts_at, period_ends_at, due_at
					) VALUES ($1, $2, $3, 'subscription', 'paid', 'succeeded', 'USD', 10000000, 10000000, $4, $6, $6, 'charge_automatically', 'nmi_schedule', $5, $6, $7, $6)`,
						mid.UUID(), invID, custID, invNum, subID, pStart, pEnd); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (
						merchant_id, id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at
					) VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', $7, 10000000, 'USD', $8)`,
						mid.UUID(), payID, custID, subID, invID, pspNMI, "tx-"+payID.String(), pStart); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `INSERT INTO billing.invoice_lines (
						merchant_id, id, invoice_id, customer_id, position, product_id, price_id, subscription_id, ownership, claim_key, description, quantity, unit_amount, amount, billing_interval_hours, service_starts_at, service_ends_at
					) VALUES ($1, $2, $3, $4, 1, $5, $6, $7, 'unique', $10, 'Pro', 1, 10000000, 10000000, 720, $8, $9)`,
						mid.UUID(), uuid.New(), invID, custID, prodID, priceID, subID, pStart, pEnd, prodID.String()); err != nil {
						return err
					}
					return nil
				}))
			}

			if invoiceFirst {
				seedInvoice()
				seedSub()
			} else {
				seedSub()
				seedInvoice()
			}

			held, err := svc.Check(mctx, custID, billing.CheckEntitlementsParams{CustomerID: billing.CustomerID(custID), Entitlements: []string{"pro:member"}, At: now})
			require.NoError(t, err)
			isHeld := held.Entitlements["pro:member"]

			var tenureSec int64
			require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := gen.New(tx).GetAccessTenure(ctx, gen.GetAccessTenureParams{
					MerchantID:   mid.UUID(),
					CustomerID:   custID,
					Entitlements: []string{"pro:member"},
					AtTime:       now,
				})
				if err != nil {
					return err
				}
				if len(rows) > 0 {
					tenureSec = rows[0].Seconds
				}
				return nil
			}))
			return isHeld, tenureSec
		}

		heldA, secA := runOrder(true)
		heldB, secB := runOrder(false)
		require.True(t, heldA)
		require.Equal(t, heldA, heldB)
		require.Equal(t, int64(now.Sub(pStart)/time.Second), secA)
		require.Equal(t, secA, secB)
	})
}
