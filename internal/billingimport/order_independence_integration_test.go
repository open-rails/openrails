//go:build integration

package billingimport_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/rails"
	nmi "github.com/open-rails/openrails/internal/rails/nmi"
)

type importedSubSnap struct {
	status               string
	subStatus            string
	cancelAtPeriodEnd    bool
	endedAtMicro         int64
	hasEndedAt           bool
	canceledAtMicro      int64
	hasCanceledAt        bool
	cancelType           string
	periodEndsAtMicro    int64
	hasPeriodEndsAt      bool
	startedAtMicro       int64
	hasStartedAt         bool
	hasPriceID           bool
	recordState          string
	appliedAsOfMicro     int64
	hasAppliedAsOf       bool
	pendingEndCancelType string
	pendingEndAtMicro    int64
	hasPendingEndAt      bool
	queuedReads          int
	activeAccessAtNow    bool
	conflictIncidents    int
}

func readImportedSubSnap(t *testing.T, ctx context.Context, database *db.DB, schema string, mid uuid.UUID, railSubID string, now time.Time) importedSubSnap {
	t.Helper()
	var s importedSubSnap
	var subID uuid.UUID
	var subStatus, cancelType *string
	var endedAt, canceledAt, periodEndsAt, startedAt *time.Time
	var priceID *uuid.UUID
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT id, status, sub_status, cancel_at_period_end, ended_at, canceled_at, cancel_type, current_period_ends_at, started_at, price_id
		FROM `+schema+`.subscriptions
		WHERE merchant_id = $1 AND rail_subscription_id = $2 AND deleted_at IS NULL`,
		mid, railSubID).Scan(&subID, &s.status, &subStatus, &s.cancelAtPeriodEnd, &endedAt, &canceledAt, &cancelType, &periodEndsAt, &startedAt, &priceID))
	if subStatus != nil {
		s.subStatus = *subStatus
	}
	if cancelType != nil {
		s.cancelType = *cancelType
	}
	if endedAt != nil {
		s.hasEndedAt = true
		s.endedAtMicro = endedAt.UTC().UnixMicro()
	}
	if canceledAt != nil {
		s.hasCanceledAt = true
		s.canceledAtMicro = canceledAt.UTC().UnixMicro()
	}
	if periodEndsAt != nil {
		s.hasPeriodEndsAt = true
		s.periodEndsAtMicro = periodEndsAt.UTC().UnixMicro()
	}
	if startedAt != nil {
		s.hasStartedAt = true
		s.startedAtMicro = startedAt.UTC().UnixMicro()
	}
	s.hasPriceID = priceID != nil

	var appliedAsOf *time.Time
	var pendingEndRaw []byte
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT state, applied_as_of, pending_end
		FROM `+schema+`.import_records
		WHERE merchant_id = $1 AND kind = 'subscription' AND object_id = $2`,
		mid, subID).Scan(&s.recordState, &appliedAsOf, &pendingEndRaw))
	if appliedAsOf != nil {
		s.hasAppliedAsOf = true
		s.appliedAsOfMicro = appliedAsOf.UTC().UnixMicro()
	}
	if len(pendingEndRaw) > 0 {
		var pe struct {
			EndedAt    *time.Time `json:"ended_at"`
			CancelType string     `json:"cancel_type"`
		}
		require.NoError(t, json.Unmarshal(pendingEndRaw, &pe))
		s.pendingEndCancelType = pe.CancelType
		if pe.EndedAt != nil {
			s.hasPendingEndAt = true
			s.pendingEndAtMicro = pe.EndedAt.UTC().UnixMicro()
		}
	}

	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subID).Scan(&s.queuedReads))

	var accessCount int
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.product_access
		WHERE merchant_id = $1 AND source_id = $2 AND deleted_at IS NULL AND revoked_at IS NULL
		  AND starts_at <= $3 AND (ends_at IS NULL OR ends_at > $3)`,
		mid, subID.String(), now).Scan(&accessCount))
	s.activeAccessAtNow = accessCount > 0

	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.incidents
		WHERE merchant_id = $1 AND type = 'import.review' AND subject = 'conflict:live_at_provider'`,
		mid).Scan(&s.conflictIncidents))

	return s
}

// TestOrderPermutationTwoBooksDifferentAsOf proves that importing an older
// book declaring an end and a strictly newer book declaring the subscription
// live converges to the exact same subscription, import_records, psp_reads,
// and product_access state regardless of arrival order.
func TestOrderPermutationTwoBooksDifferentAsOf(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	may1 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	t.Run("past-ended older book vs live newer book", func(t *testing.T) {
		run := func(endedFirst bool) importedSubSnap {
			database, schema := testImportPostgres(t, "perm_books")
			mid := billing.MerchantID(uuid.New())
			_, _, _, _, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)
			reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			clock := clockwork.NewFakeClockAt(now)
			cust := billing.CustomerID(uuid.New())

			bookEnded := billingimport.DeclaredBilling{
				AsOf:       mar1,
				DefaultPSP: billing.PSPRef{Key: "nmi-main"},
				Customers:  []billing.DeclaredCustomer{{Customer: cust}},
				Subscriptions: []billing.DeclaredSubscription{{
					SourceID:           "sub-1",
					Customer:           cust,
					Price:              priceA1Pub,
					Rail:               billing.RailNMI,
					RailSubscriptionID: "sched_perm_1",
					StartedAt:          &jan1,
					End:                &billing.DeclaredEnd{At: feb1, CancelType: billing.CancelTypeUser},
				}},
			}
			bookLive := billingimport.DeclaredBilling{
				AsOf:       apr1,
				DefaultPSP: billing.PSPRef{Key: "nmi-main"},
				Customers:  []billing.DeclaredCustomer{{Customer: cust}},
				Subscriptions: []billing.DeclaredSubscription{{
					SourceID:           "sub-1",
					Customer:           cust,
					Price:              priceA1Pub,
					Rail:               billing.RailNMI,
					RailSubscriptionID: "sched_perm_1",
					StartedAt:          &jan1,
				}},
			}

			books := []billingimport.DeclaredBilling{bookLive, bookEnded}
			if endedFirst {
				books = []billingimport.DeclaredBilling{bookEnded, bookLive}
			}
			for _, b := range books {
				res, err := billingimport.Import(t.Context(), logger, billingimport.Options{
					DB:         database,
					Rails:      reg,
					MerchantID: mid,
					Clock:      clock,
					Book:       b,
				})
				require.NoError(t, err)
				require.Empty(t, res.Blocked, "%+v", res.Reasons)
			}

			return readImportedSubSnap(t, t.Context(), database, schema, mid.UUID(), "sched_perm_1", now)
		}

		snapEndedFirst := run(true)
		snapLiveFirst := run(false)

		require.Equal(t, "active", snapLiveFirst.status)
		require.Equal(t, "awaiting_read", snapLiveFirst.recordState)
		require.Equal(t, "user", snapLiveFirst.pendingEndCancelType)
		require.Equal(t, apr1.UnixMicro(), snapLiveFirst.appliedAsOfMicro)
		require.Equal(t, 1, snapLiveFirst.queuedReads)
		require.True(t, snapLiveFirst.activeAccessAtNow)
		require.Zero(t, snapLiveFirst.conflictIncidents)

		require.Equal(t, snapLiveFirst, snapEndedFirst, "Book1(ended)->Book2(live) and Book2(live)->Book1(ended) must converge identically")
	})

	t.Run("future-dated cancel older book vs live newer book", func(t *testing.T) {
		run := func(endedFirst bool) importedSubSnap {
			database, schema := testImportPostgres(t, "perm_books_fut")
			mid := billing.MerchantID(uuid.New())
			_, _, _, _, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)
			reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			clock := clockwork.NewFakeClockAt(now)
			cust := billing.CustomerID(uuid.New())

			bookEnded := billingimport.DeclaredBilling{
				AsOf:       mar1,
				DefaultPSP: billing.PSPRef{Key: "nmi-main"},
				Customers:  []billing.DeclaredCustomer{{Customer: cust}},
				Subscriptions: []billing.DeclaredSubscription{{
					SourceID:           "sub-fut",
					Customer:           cust,
					Price:              priceA1Pub,
					Rail:               billing.RailNMI,
					RailSubscriptionID: "sched_perm_fut",
					StartedAt:          &jan1,
					End:                &billing.DeclaredEnd{At: may1, CancelType: billing.CancelTypeUser},
				}},
			}
			bookLive := billingimport.DeclaredBilling{
				AsOf:       apr1,
				DefaultPSP: billing.PSPRef{Key: "nmi-main"},
				Customers:  []billing.DeclaredCustomer{{Customer: cust}},
				Subscriptions: []billing.DeclaredSubscription{{
					SourceID:           "sub-fut",
					Customer:           cust,
					Price:              priceA1Pub,
					Rail:               billing.RailNMI,
					RailSubscriptionID: "sched_perm_fut",
					StartedAt:          &jan1,
				}},
			}

			books := []billingimport.DeclaredBilling{bookLive, bookEnded}
			if endedFirst {
				books = []billingimport.DeclaredBilling{bookEnded, bookLive}
			}
			for _, b := range books {
				res, err := billingimport.Import(t.Context(), logger, billingimport.Options{
					DB:         database,
					Rails:      reg,
					MerchantID: mid,
					Clock:      clock,
					Book:       b,
				})
				require.NoError(t, err)
				require.Empty(t, res.Blocked, "%+v", res.Reasons)
			}

			return readImportedSubSnap(t, t.Context(), database, schema, mid.UUID(), "sched_perm_fut", now)
		}

		snapEndedFirst := run(true)
		snapLiveFirst := run(false)
		require.Equal(t, "active", snapLiveFirst.status)
		require.False(t, snapLiveFirst.cancelAtPeriodEnd)
		require.False(t, snapLiveFirst.hasPeriodEndsAt)
		require.Equal(t, "user", snapLiveFirst.pendingEndCancelType)
		require.Equal(t, snapLiveFirst, snapEndedFirst)
	})
}

// TestOrderPermutationBookEndVsProviderPull proves that a newer book declaring
// an explicit past terminal end (user/merchant/chargeback, End.At <= now) and
// an earlier active provider pull converge identically in both orders, while
// an older or concurrent book (book.AsOf <= provider_read_at) continues to
// raise live_at_provider conflict and preserve the active subscription.
func TestOrderPermutationBookEndVsProviderPull(t *testing.T) {
	now := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	feb20 := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	t.Run("newer book terminal cancel vs earlier provider pull active converge symmetrically", func(t *testing.T) {
		type subState struct {
			status            string
			subStatus         string
			cancelAtPeriodEnd bool
			cancelType        string
			endedAtMicro      int64
			canceledAtMicro   int64
			activeAccessAtNow bool
		}

		run := func(bookFirst bool) subState {
			database, schema := testImportPostgres(t, "perm_pull")
			mid := billing.MerchantID(uuid.New())
			pspID, prodA, _, priceA1, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)
			reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			clock := clockwork.NewFakeClockAt(now)
			cust := billing.CustomerID(uuid.New())
			mctx := merchant.WithID(t.Context(), mid)

			runBook := func() {
				res, err := billingimport.Import(t.Context(), logger, billingimport.Options{
					DB:         database,
					Rails:      reg,
					MerchantID: mid,
					Clock:      clock,
					Book: billingimport.DeclaredBilling{
						AsOf:       mar1,
						DefaultPSP: billing.PSPRef{Key: "nmi-main"},
						Customers:  []billing.DeclaredCustomer{{Customer: cust}},
						Subscriptions: []billing.DeclaredSubscription{{
							SourceID:           "sub-term",
							Customer:           cust,
							Price:              priceA1Pub,
							Rail:               billing.RailNMI,
							RailSubscriptionID: "sched_term_1",
							StartedAt:          &jan1,
							End:                &billing.DeclaredEnd{At: feb1, CanceledAt: &feb1, CancelType: billing.CancelTypeUser},
						}},
					},
				})
				require.NoError(t, err)
				require.Empty(t, res.Blocked, "%+v", res.Reasons)
			}

			runProviderPull := func() {
				require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
					var existingID uuid.UUID
					err := tx.QueryRow(ctx, `SELECT id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = 'sched_term_1'`, mid.UUID()).Scan(&existingID)
					if err == pgx.ErrNoRows {
						// Provider pull lands an active schedule observed at feb20.
						subID := uuid.New()
						if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, mid.UUID(), cust.UUID()); err != nil {
							return err
						}
						if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
							merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
							rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at,
							access_duration_hours_snapshot, created_at, updated_at
						) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched_term_1', 'active', $7, $8, $9, $10, 720, $7, $10)`,
							mid.UUID(), subID, cust.UUID(), prodA, priceA1, pspID, jan1, feb1, apr1, feb20); err != nil {
							return err
						}
						ent := entitlements.NewEntitlementService(database.NewWithPgxTx(tx), clock)
						return ent.RecomputeCustomerAccessAt(ctx, cust.UUID(), now)
					}
					if err != nil {
						return err
					}
					// Subscription already ended locally by book: provider pull stamps provider_read_at
					// without reviving the locally canceled subscription.
					_, err = tx.Exec(ctx, `UPDATE `+schema+`.subscriptions SET provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
						mid.UUID(), existingID, feb20)
					return err
				}))
			}

			if bookFirst {
				runBook()
				runProviderPull()
			} else {
				runProviderPull()
				runBook()
			}

			var st subState
			var subID uuid.UUID
			var subStatus, cancelType *string
			var endedAt, canceledAt *time.Time
			require.NoError(t, database.DataPool().QueryRow(t.Context(), `
				SELECT id, status, sub_status, cancel_at_period_end, cancel_type, ended_at, canceled_at
				FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = 'sched_term_1'`,
				mid.UUID()).Scan(&subID, &st.status, &subStatus, &st.cancelAtPeriodEnd, &cancelType, &endedAt, &canceledAt))
			require.NotNil(t, subStatus)
			require.NotNil(t, cancelType)
			require.NotNil(t, endedAt)
			require.NotNil(t, canceledAt)
			st.subStatus = *subStatus
			st.cancelType = *cancelType
			st.endedAtMicro = endedAt.UTC().UnixMicro()
			st.canceledAtMicro = canceledAt.UTC().UnixMicro()

			var accessCount int
			require.NoError(t, database.DataPool().QueryRow(t.Context(), `
				SELECT count(*) FROM `+schema+`.product_access
				WHERE merchant_id = $1 AND source_id = $2 AND deleted_at IS NULL AND revoked_at IS NULL
				  AND starts_at <= $3 AND (ends_at IS NULL OR ends_at > $3)`,
				mid.UUID(), subID.String(), now).Scan(&accessCount))
			st.activeAccessAtNow = accessCount > 0
			return st
		}

		stBookFirst := run(true)
		stPullFirst := run(false)

		require.Equal(t, "ended", stBookFirst.status)
		require.Equal(t, "user_cancel", stBookFirst.subStatus)
		require.Equal(t, "user", stBookFirst.cancelType)
		require.Equal(t, feb1.UnixMicro(), stBookFirst.endedAtMicro)
		require.False(t, stBookFirst.activeAccessAtNow)
		require.Equal(t, stBookFirst, stPullFirst, "Book(End)->ProviderPull and ProviderPull->Book(End) must converge identically")
	})

	t.Run("older or equal book against newer provider pull preserves live_at_provider conflict", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			bookAsOf time.Time
		}{
			{name: "book strictly older than provider read", bookAsOf: feb20},
			{name: "book equal to provider read", bookAsOf: mar1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				database, schema := testImportPostgres(t, "perm_conflict")
				mid := billing.MerchantID(uuid.New())
				pspID, prodA, _, priceA1, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)
				reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))
				logger := slog.New(slog.NewTextHandler(io.Discard, nil))
				clock := clockwork.NewFakeClockAt(now)
				cust := billing.CustomerID(uuid.New())
				mctx := merchant.WithID(t.Context(), mid)

				// Provider read settled the subscription live at mar1.
				require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
					subID := uuid.New()
					if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cust.UUID()); err != nil {
						return err
					}
					_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
						merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
						rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at,
						access_duration_hours_snapshot, created_at, updated_at
					) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched_live_1', 'active', $7, $8, $9, $10, 720, $7, $10)`,
						mid.UUID(), subID, cust.UUID(), prodA, priceA1, pspID, jan1, feb1, apr1, mar1)
					return err
				}))

				res, err := billingimport.Import(t.Context(), logger, billingimport.Options{
					DB:         database,
					Rails:      reg,
					MerchantID: mid,
					Clock:      clock,
					Book: billingimport.DeclaredBilling{
						AsOf:       tc.bookAsOf,
						DefaultPSP: billing.PSPRef{Key: "nmi-main"},
						Customers:  []billing.DeclaredCustomer{{Customer: cust}},
						Subscriptions: []billing.DeclaredSubscription{{
							SourceID:           "sub-live",
							Customer:           cust,
							Price:              priceA1Pub,
							Rail:               billing.RailNMI,
							RailSubscriptionID: "sched_live_1",
							StartedAt:          &jan1,
							End:                &billing.DeclaredEnd{At: feb1, CancelType: billing.CancelTypeUser},
						}},
					},
				})
				require.NoError(t, err)
				require.Equal(t, []string{"sub-live"}, res.Skipped)
				require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(res.Reasons["sub-live"]))

				snap := readImportedSubSnap(t, t.Context(), database, schema, mid.UUID(), "sched_live_1", now)
				require.Equal(t, "active", snap.status, "older/concurrent book must never end a provider-read live subscription")
				require.Equal(t, "conflict", snap.recordState)
				require.Equal(t, "user", snap.pendingEndCancelType)
				require.Equal(t, 1, snap.conflictIncidents)
			})
		}
	})
}
