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
	dunningState         string
	cancelAtPeriodEnd    bool
	endedAtMicro         int64
	hasEndedAt           bool
	canceledAtMicro      int64
	hasCanceledAt        bool
	endReason            string
	periodEndsAtMicro    int64
	hasPeriodEndsAt      bool
	startedAtMicro       int64
	hasStartedAt         bool
	hasPriceID           bool
	recordState          string
	appliedAsOfMicro     int64
	hasAppliedAsOf       bool
	firstActiveAsOfMicro int64
	hasFirstActiveAsOf   bool
	pendingEndEndReason  string
	pendingEndAtMicro    int64
	hasPendingEndAt      bool
	queuedReads          int
	activeAccessAtNow    bool
	conflictIncidents    int
}

func readImportedSubSnap(t *testing.T, ctx context.Context, database *db.DB, schema string, mid uuid.UUID, railSubID string, now time.Time) importedSubSnap {
	t.Helper()
	var s importedSubSnap
	var subID, custID, prodID uuid.UUID
	var dunningState, endReason *string
	var endedAt, canceledAt, periodEndsAt, startedAt *time.Time
	var priceID *uuid.UUID
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT s.id, s.customer_id, s.product_id, s.status,
			`+schema+`.derive_dunning_state(
				s.status, s.collection_policy, dc.id IS NOT NULL,
				dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
			),
			s.cancel_at_period_end, s.ended_at, s.canceled_at, s.end_reason, s.current_period_ends_at, s.started_at, s.price_id
		FROM `+schema+`.subscriptions s
		LEFT JOIN LATERAL (
			SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			  FROM `+schema+`.invoices i
			 WHERE s.status = 'past_due'
			   AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			   AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
			   AND i.collection_owner = s.collection_policy
			   AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			 ORDER BY i.created_at, i.id LIMIT 1
		) dc ON true
		WHERE s.merchant_id = $1 AND s.rail_subscription_id = $2 AND s.deleted_at IS NULL`,
		mid, railSubID).Scan(&subID, &custID, &prodID, &s.status, &dunningState, &s.cancelAtPeriodEnd, &endedAt, &canceledAt, &endReason, &periodEndsAt, &startedAt, &priceID))
	if dunningState != nil {
		s.dunningState = *dunningState
	}
	if endReason != nil {
		s.endReason = *endReason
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

	var appliedAsOf, firstActiveAsOf *time.Time
	var pendingEndRaw []byte
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT state, applied_as_of, first_active_as_of, pending_end
		FROM `+schema+`.import_records
		WHERE merchant_id = $1 AND kind = 'subscription' AND object_id = $2`,
		mid, subID).Scan(&s.recordState, &appliedAsOf, &firstActiveAsOf, &pendingEndRaw))
	if appliedAsOf != nil {
		s.hasAppliedAsOf = true
		s.appliedAsOfMicro = appliedAsOf.UTC().UnixMicro()
	}
	if firstActiveAsOf != nil {
		s.hasFirstActiveAsOf = true
		s.firstActiveAsOfMicro = firstActiveAsOf.UTC().UnixMicro()
	}
	if len(pendingEndRaw) > 0 {
		var pe struct {
			EndedAt   *time.Time `json:"ended_at"`
			EndReason string     `json:"end_reason"`
		}
		require.NoError(t, json.Unmarshal(pendingEndRaw, &pe))
		s.pendingEndEndReason = pe.EndReason
		if pe.EndedAt != nil {
			s.hasPendingEndAt = true
			s.pendingEndAtMicro = pe.EndedAt.UTC().UnixMicro()
		}
	}

	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subID).Scan(&s.queuedReads))

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	ent := entitlements.NewEntitlementService(database, clockwork.NewFakeClockAt(now))
	rows, _, err := ent.ListProductAccessPage(mctx, entitlements.ProductAccessFilter{
		Customers: []uuid.UUID{custID},
		Products:  []uuid.UUID{prodID},
		LiveOnly:  true,
	}, nil, 50)
	require.NoError(t, err)
	for _, r := range rows {
		if r.SourceID == subID.String() {
			s.activeAccessAtNow = true
			break
		}
	}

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
					End:                &billing.DeclaredEnd{At: feb1, EndReason: billing.EndReasonUser},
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
		require.Equal(t, "user", snapLiveFirst.pendingEndEndReason)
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
					End:                &billing.DeclaredEnd{At: may1, EndReason: billing.EndReasonUser},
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
		require.Equal(t, "user", snapLiveFirst.pendingEndEndReason)
		require.Equal(t, snapLiveFirst, snapEndedFirst)
	})

	t.Run("redeclared active unread book keeps provisional access in both arrival orders", func(t *testing.T) {
		asOf1 := time.Date(2026, 4, 13, 0, 0, 0, 0, time.UTC)
		asOf2 := time.Date(2026, 4, 14, 0, 0, 0, 0, time.UTC)

		run := func(olderFirst bool) importedSubSnap {
			database, schema := testImportPostgres(t, "perm_redecl")
			mid := billing.MerchantID(uuid.New())
			_, _, _, _, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)
			reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			clock := clockwork.NewFakeClockAt(now)
			cust := billing.CustomerID(uuid.New())

			decl := billing.DeclaredSubscription{
				SourceID:           "sub-redecl",
				Customer:           cust,
				Price:              priceA1Pub,
				Rail:               billing.RailNMI,
				RailSubscriptionID: "sched_perm_redecl",
				StartedAt:          &jan1,
				History:            []billing.DeclaredAccessWindow{{StartsAt: jan1, EndsAt: asOf1}},
			}
			book1 := billingimport.DeclaredBilling{
				AsOf:          asOf1,
				DefaultPSP:    billing.PSPRef{Key: "nmi-main"},
				Customers:     []billing.DeclaredCustomer{{Customer: cust}},
				Subscriptions: []billing.DeclaredSubscription{decl},
			}
			book2 := billingimport.DeclaredBilling{
				AsOf:          asOf2,
				DefaultPSP:    billing.PSPRef{Key: "nmi-main"},
				Customers:     []billing.DeclaredCustomer{{Customer: cust}},
				Subscriptions: []billing.DeclaredSubscription{decl},
			}

			books := []billingimport.DeclaredBilling{book2, book1}
			if olderFirst {
				books = []billingimport.DeclaredBilling{book1, book2}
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

			return readImportedSubSnap(t, t.Context(), database, schema, mid.UUID(), "sched_perm_redecl", now)
		}

		snapOlderFirst := run(true)
		snapNewerFirst := run(false)

		require.Equal(t, "active", snapOlderFirst.status)
		require.Equal(t, "awaiting_read", snapOlderFirst.recordState)
		require.Equal(t, asOf2.UnixMicro(), snapOlderFirst.appliedAsOfMicro)
		require.True(t, snapOlderFirst.hasFirstActiveAsOf)
		require.Equal(t, asOf1.UnixMicro(), snapOlderFirst.firstActiveAsOfMicro)
		require.True(t, snapOlderFirst.activeAccessAtNow)
		require.Equal(t, snapOlderFirst, snapNewerFirst, "Book(asOf1)->Book(asOf2) and Book(asOf2)->Book(asOf1) must converge identically")
	})
}

// TestOrderPermutationBookEndVsProviderPull proves that provider truth always
// wins over host book imports: any book end on a subscription held live by a
// provider read (whether book.AsOf is older than, equal to, or strictly newer
// than provider_read_at) preserves live access, records pending_end, raises
// import.review / conflict:live_at_provider, and queues a provider re-read,
// converging identically regardless of book arrival order.
func TestOrderPermutationBookEndVsProviderPull(t *testing.T) {
	now := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	feb15 := time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC)
	feb20 := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	mar10 := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	seedLiveProviderRead := func(t *testing.T, database *db.DB, schema string, mid billing.MerchantID, cust billing.CustomerID, pspID, prodA, priceA1 uuid.UUID, railSubID string, readAt time.Time) {
		t.Helper()
		mctx := merchant.WithID(t.Context(), mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			subID := uuid.New()
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cust.UUID()); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at,
				access_duration_hours_snapshot, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'active', $8, $9, $10, $11, 720, $8, $11)`,
				mid.UUID(), subID, cust.UUID(), prodA, priceA1, pspID, railSubID, jan1, feb1, apr1, readAt); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscription_items (
				merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id,
				access_duration_hours_snapshot, created_at, updated_at
			) VALUES ($1, $2, $3, $4, 0, true, $5, $6, 720, $7, $8)`,
				mid.UUID(), uuid.New(), subID, cust.UUID(), prodA, priceA1, jan1, readAt)
			return err
		}))
	}

	t.Run("any book end against provider-read live subscription preserves live_at_provider conflict", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			bookAsOf time.Time
		}{
			{name: "book strictly older than provider read", bookAsOf: feb20},
			{name: "book equal to provider read", bookAsOf: mar1},
			{name: "book strictly newer than provider read with past terminal end", bookAsOf: mar10},
		} {
			t.Run(tc.name, func(t *testing.T) {
				database, schema := testImportPostgres(t, "perm_conflict")
				mid := billing.MerchantID(uuid.New())
				pspID, prodA, _, priceA1, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)
				reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))
				logger := slog.New(slog.NewTextHandler(io.Discard, nil))
				clock := clockwork.NewFakeClockAt(now)
				cust := billing.CustomerID(uuid.New())

				seedLiveProviderRead(t, database, schema, mid, cust, pspID, prodA, priceA1, "sched_live_1", mar1)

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
							End:                &billing.DeclaredEnd{At: feb1, CanceledAt: &feb1, EndReason: billing.EndReasonUser},
						}},
					},
				})
				require.NoError(t, err)
				require.Equal(t, []string{"sub-live"}, res.Skipped)
				require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(res.Reasons["sub-live"]))

				snap := readImportedSubSnap(t, t.Context(), database, schema, mid.UUID(), "sched_live_1", now)
				require.Equal(t, "active", snap.status, "book must never end a provider-read live subscription")
				require.True(t, snap.activeAccessAtNow, "provider-confirmed live access must be preserved")
				require.Equal(t, "conflict", snap.recordState)
				require.Equal(t, "user", snap.pendingEndEndReason)
				require.Equal(t, 1, snap.queuedReads)
				require.Equal(t, 1, snap.conflictIncidents)
			})
		}
	})

	t.Run("active book and newer ended book on provider-read live subscription converge identically", func(t *testing.T) {
		run := func(activeFirst bool) importedSubSnap {
			database, schema := testImportPostgres(t, "perm_pull")
			mid := billing.MerchantID(uuid.New())
			pspID, prodA, _, priceA1, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)
			reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			clock := clockwork.NewFakeClockAt(now)
			cust := billing.CustomerID(uuid.New())

			seedLiveProviderRead(t, database, schema, mid, cust, pspID, prodA, priceA1, "sched_term_1", feb20)

			bookActive := billingimport.DeclaredBilling{
				AsOf:       feb15,
				DefaultPSP: billing.PSPRef{Key: "nmi-main"},
				Customers:  []billing.DeclaredCustomer{{Customer: cust}},
				Subscriptions: []billing.DeclaredSubscription{{
					SourceID:           "sub-term",
					Customer:           cust,
					Price:              priceA1Pub,
					Rail:               billing.RailNMI,
					RailSubscriptionID: "sched_term_1",
					StartedAt:          &jan1,
				}},
			}
			bookEnd := billingimport.DeclaredBilling{
				AsOf:       mar10,
				DefaultPSP: billing.PSPRef{Key: "nmi-main"},
				Customers:  []billing.DeclaredCustomer{{Customer: cust}},
				Subscriptions: []billing.DeclaredSubscription{{
					SourceID:           "sub-term",
					Customer:           cust,
					Price:              priceA1Pub,
					Rail:               billing.RailNMI,
					RailSubscriptionID: "sched_term_1",
					StartedAt:          &jan1,
					End:                &billing.DeclaredEnd{At: feb1, CanceledAt: &feb1, EndReason: billing.EndReasonUser},
				}},
			}

			books := []billingimport.DeclaredBilling{bookEnd, bookActive}
			if activeFirst {
				books = []billingimport.DeclaredBilling{bookActive, bookEnd}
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

			return readImportedSubSnap(t, t.Context(), database, schema, mid.UUID(), "sched_term_1", now)
		}

		snapActiveFirst := run(true)
		snapEndFirst := run(false)

		require.Equal(t, "active", snapActiveFirst.status)
		require.True(t, snapActiveFirst.activeAccessAtNow)
		require.Equal(t, "conflict", snapActiveFirst.recordState)
		require.Equal(t, "user", snapActiveFirst.pendingEndEndReason)
		require.Equal(t, mar10.UnixMicro(), snapActiveFirst.appliedAsOfMicro)
		require.Equal(t, feb15.UnixMicro(), snapActiveFirst.firstActiveAsOfMicro)
		require.Equal(t, 1, snapActiveFirst.queuedReads)
		require.Equal(t, 1, snapActiveFirst.conflictIncidents)
		require.Equal(t, snapActiveFirst, snapEndFirst, "both arrival orders must converge on live + live_at_provider conflict")
	})
}
