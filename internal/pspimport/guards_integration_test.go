//go:build integration

package pspimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestImportStatusTransitionGuards(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "pspimport_grd_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "imp-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	var impID uuid.UUID
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "stripe", Rail: "stripe", Environment: "test", AccountID: "acct_imp"})
		require.NoError(t, err)
		created, err := q.CreatePSPImport(ctx, gen.CreatePSPImportParams{
			MerchantID: mid.UUID(), PspID: pspID, Rail: "stripe", Rules: []byte("[]"),
		})
		require.NoError(t, err)
		impID = created.ID

		// While pulling: SetPSPImportApplied and RequestPSPImportApply are refused;
		// FailPSPImport with from_status='applying' is refused.
		n, err := q.SetPSPImportApplied(ctx, gen.SetPSPImportAppliedParams{MerchantID: mid.UUID(), ID: impID, AppliedAt: now})
		require.NoError(t, err)
		require.Zero(t, n)

		_, err = q.RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID})
		require.ErrorIs(t, err, pgx.ErrNoRows)

		msg := "wrong phase"
		_, err = q.FailPSPImport(ctx, gen.FailPSPImportParams{MerchantID: mid.UUID(), ID: impID, FromStatus: string(billing.PSPImportApplying), Error: &msg})
		require.ErrorIs(t, err, pgx.ErrNoRows)

		// pulling -> pulled succeeds once; second call is a 0-row no-op.
		since := now.Add(-24 * time.Hour)
		require.NoError(t, q.SetPSPImportRoster(ctx, gen.SetPSPImportRosterParams{MerchantID: mid.UUID(), ID: impID, PulledAt: now, HistorySince: &since}))
		require.NoError(t, q.SetPSPImportHistoryThrough(ctx, gen.SetPSPImportHistoryThroughParams{MerchantID: mid.UUID(), ID: impID, HistoryThrough: now}))
		n, err = q.MarkPSPImportPulled(ctx, gen.MarkPSPImportPulledParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		n, err = q.MarkPSPImportPulled(ctx, gen.MarkPSPImportPulledParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Zero(t, n)

		// Once no longer pulling, stale SetPSPImportRoster / SetPSPImportHistoryThrough
		// writes must not overwrite as_of or history_through.
		staleTime := now.Add(-48 * time.Hour)
		require.NoError(t, q.SetPSPImportRoster(ctx, gen.SetPSPImportRosterParams{MerchantID: mid.UUID(), ID: impID, PulledAt: staleTime, HistorySince: &staleTime}))
		require.NoError(t, q.SetPSPImportHistoryThrough(ctx, gen.SetPSPImportHistoryThroughParams{MerchantID: mid.UUID(), ID: impID, HistoryThrough: staleTime}))
		gotPulled, err := q.GetPSPImport(ctx, gen.GetPSPImportParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.NotNil(t, gotPulled.AsOf)
		require.True(t, gotPulled.AsOf.Equal(now), "SetPSPImportRoster must not overwrite once status != pulling")
		require.NotNil(t, gotPulled.HistoryThrough)
		require.True(t, gotPulled.HistoryThrough.Equal(now), "SetPSPImportHistoryThrough must not overwrite once status != pulling")

		// pulled -> applying succeeds once; concurrent second apply request is refused.
		applying, err := q.RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Equal(t, string(billing.PSPImportApplying), applying.Status)
		_, err = q.RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID})
		require.ErrorIs(t, err, pgx.ErrNoRows)

		// A rescued slow Pull finishing or failing while status is 'applying'
		// cannot overwrite 'applying'.
		n, err = q.MarkPSPImportPulled(ctx, gen.MarkPSPImportPulledParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Zero(t, n)
		_, err = q.FailPSPImport(ctx, gen.FailPSPImportParams{MerchantID: mid.UUID(), ID: impID, FromStatus: string(billing.PSPImportPulling), Error: &msg})
		require.ErrorIs(t, err, pgx.ErrNoRows)

		// applying -> applied succeeds exactly once (so handOff cannot double-run).
		n, err = q.SetPSPImportApplied(ctx, gen.SetPSPImportAppliedParams{MerchantID: mid.UUID(), ID: impID, AppliedAt: now})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		n, err = q.SetPSPImportApplied(ctx, gen.SetPSPImportAppliedParams{MerchantID: mid.UUID(), ID: impID, AppliedAt: now})
		require.NoError(t, err)
		require.Zero(t, n)
		return nil
	})
	require.NoError(t, err)

	// Importer.Fail from a rescued Pull or Apply job after the import is already
	// 'applied' is a clean no-op and leaves the import 'applied'.
	im := &Importer{DB: database, Clock: clockwork.NewFakeClockAt(now), Log: logger}
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		require.NoError(t, im.Fail(ctx, billing.PSPImportID(impID), StepPull, errors.New("stale pull failure")))
		require.NoError(t, im.Fail(ctx, billing.PSPImportID(impID), StepApply, errors.New("stale apply failure")))
		row, err := database.Gen(ctx).GetPSPImport(ctx, gen.GetPSPImportParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Equal(t, string(billing.PSPImportApplied), row.Status)
		require.Nil(t, row.Error)

		// Re-applying an 'applied' import transitions to 'applying', then
		// StepApply failure transitions 'applying' -> 'failed', after which
		// RequestPSPImportApply is refused.
		reapply, err := database.Gen(ctx).RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Equal(t, string(billing.PSPImportApplying), reapply.Status)

		require.NoError(t, im.Fail(ctx, billing.PSPImportID(impID), StepApply, errors.New("apply failed")))
		row, err = database.Gen(ctx).GetPSPImport(ctx, gen.GetPSPImportParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Equal(t, string(billing.PSPImportFailed), row.Status)
		require.NotNil(t, row.Error)
		require.Equal(t, "apply failed", *row.Error)

		_, err = database.Gen(ctx).RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID})
		require.ErrorIs(t, err, pgx.ErrNoRows)
		return nil
	})
	require.NoError(t, err)
}

func TestErasedImportRecordsStayScrubbedOnRefresh(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "pspimport_era_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	custID := uuid.New()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "era-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	custFacts := []byte(`{"customer_ref":["cus_erased"],"billing_id":["b1"],"email":["erased@example.test"],"name":["Erased Person"]}`)
	custData := []byte(`{"cards":[{"method_ref":"b1","last4":"4242"}],"remote":[{"customer_vault_id":"cus_erased","billing_id":"b1","email":"erased@example.test","raw":{"first_name":"Erased"}}]}`)
	subFacts := []byte(`{"subscription_ref":["sub_erased"],"customer_ref":["cus_erased"],"plan":["gold"],"email":["erased@example.test"],"name":["Erased Person"]}`)
	subData := []byte(`{"plan":"gold","evidence":{"source":"stripe_psp_import","email":"erased@example.test"},"remote":{"rail_subscription_id":"sub_erased","status":"active","email":"erased@example.test","username":"erased","raw":{"x":1}}}`)
	freshFacts := []byte(`{"customer_ref":["cus_fresh"],"email":["fresh@example.test"],"name":["Fresh Person"]}`)
	freshData := []byte(`{"remote":[{"customer_vault_id":"cus_fresh","email":"fresh@example.test","raw":{"first_name":"Fresh"}}]}`)

	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "stripe", Rail: "stripe", Environment: "test", AccountID: "acct_era"})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)

		imp, err := q.CreatePSPImport(ctx, gen.CreatePSPImportParams{
			MerchantID: mid.UUID(), PspID: pspID, Rail: "stripe", Rules: []byte("[]"),
		})
		require.NoError(t, err)

		// Stage a customer record via Upsert and a subscription record via Merge.
		require.NoError(t, q.UpsertPSPImportRecords(ctx, gen.UpsertPSPImportRecordsParams{
			MerchantID: mid.UUID(), ImportID: imp.ID, PspID: pspID,
			Kinds: []string{"customer"}, Refs: []string{"cus_erased"},
			CustomerRefs: []string{"cus_erased"}, SubscriptionRefs: []string{""},
			OccurredAts: []time.Time{now}, Facts: [][]byte{custFacts}, Data: [][]byte{custData},
		}))
		require.NoError(t, q.MergePSPImportRecords(ctx, gen.MergePSPImportRecordsParams{
			MerchantID: mid.UUID(), ImportID: imp.ID, PspID: pspID,
			Kinds: []string{"subscription"}, Refs: []string{"sub_erased"},
			CustomerRefs: []string{"cus_erased"}, SubscriptionRefs: []string{"sub_erased"},
			OccurredAts: []time.Time{now}, Facts: [][]byte{subFacts}, Data: [][]byte{subData},
		}))

		custRecs, err := q.ListImportRecordsBySource(ctx, gen.ListImportRecordsBySourceParams{
			MerchantID: mid.UUID(), Kind: "customer", SourceIds: []string{pspID.String() + ":cus_erased"},
		})
		require.NoError(t, err)
		require.Len(t, custRecs, 1)
		subRecs, err := q.ListImportRecordsBySource(ctx, gen.ListImportRecordsBySourceParams{
			MerchantID: mid.UUID(), Kind: "subscription", SourceIds: []string{pspID.String() + ":sub_erased"},
		})
		require.NoError(t, err)
		require.Len(t, subRecs, 1)

		// Link the customer record so both linked and unmatched-by-email paths are covered.
		require.NoError(t, q.SetPSPImportRecordLinks(ctx, gen.SetPSPImportRecordLinksParams{
			MerchantID: mid.UUID(), ImportID: imp.ID,
			Ids: []uuid.UUID{custRecs[0].ID}, States: []string{"linked"},
			CustomerIds: []uuid.UUID{custID}, LinkedVias: []string{"rule:1"}, Reasons: []string{""},
		}))

		// Scrub both records via customer erasure.
		erasedAt := now.Add(time.Minute)
		require.NoError(t, q.EraseCustomerImportRecordContacts(ctx, gen.EraseCustomerImportRecordContactsParams{
			MerchantID: mid.UUID(), CustomerID: custID,
			Emails: []string{"erased@example.test"}, ErasedAt: erasedAt,
		}))

		// Re-run both the upsert and merge staging paths with the original email + raw payloads
		// and an updated customer_ref, plus a never-seen record.
		require.NoError(t, q.UpsertPSPImportRecords(ctx, gen.UpsertPSPImportRecordsParams{
			MerchantID: mid.UUID(), ImportID: imp.ID, PspID: pspID,
			Kinds: []string{"customer", "customer"}, Refs: []string{"cus_erased", "cus_fresh"},
			CustomerRefs: []string{"cus_erased_ref2", "cus_fresh"}, SubscriptionRefs: []string{"", ""},
			OccurredAts: []time.Time{now.Add(2 * time.Minute), now.Add(2 * time.Minute)},
			Facts:       [][]byte{custFacts, freshFacts}, Data: [][]byte{custData, freshData},
		}))
		require.NoError(t, q.MergePSPImportRecords(ctx, gen.MergePSPImportRecordsParams{
			MerchantID: mid.UUID(), ImportID: imp.ID, PspID: pspID,
			Kinds: []string{"subscription"}, Refs: []string{"sub_erased"},
			CustomerRefs: []string{"cus_erased_ref2"}, SubscriptionRefs: []string{"sub_erased"},
			OccurredAts: []time.Time{now.Add(2 * time.Minute)}, Facts: [][]byte{subFacts}, Data: [][]byte{subData},
		}))

		afterCust, err := q.ListImportRecordsBySource(ctx, gen.ListImportRecordsBySourceParams{
			MerchantID: mid.UUID(), Kind: "customer", SourceIds: []string{pspID.String() + ":cus_erased", pspID.String() + ":cus_fresh"},
		})
		require.NoError(t, err)
		require.Len(t, afterCust, 2)
		byRef := map[string]gen.BillingImportRecord{}
		for _, r := range afterCust {
			byRef[*r.ProviderRef] = r
		}

		erasedCust := byRef["cus_erased"]
		require.Equal(t, custRecs[0].ID, erasedCust.ID)
		require.Equal(t, imp.ID, erasedCust.ImportID)
		require.NotNil(t, erasedCust.ErasedAt)
		require.True(t, erasedCust.ErasedAt.Equal(erasedAt))
		require.NotNil(t, erasedCust.CustomerRef)
		require.Equal(t, "cus_erased_ref2", *erasedCust.CustomerRef, "refs may still refresh")
		var gotCustFacts, gotCustData map[string]any
		require.NoError(t, json.Unmarshal(erasedCust.Facts, &gotCustFacts))
		require.NoError(t, json.Unmarshal(erasedCust.Data, &gotCustData))
		require.Equal(t, map[string]any{"customer_ref": []any{"cus_erased"}, "billing_id": []any{"b1"}}, gotCustFacts)
		require.Equal(t, map[string]any{
			"cards":  []any{map[string]any{"method_ref": "b1", "last4": "4242"}},
			"remote": []any{map[string]any{"customer_vault_id": "cus_erased", "billing_id": "b1"}},
		}, gotCustData)

		// Never-seen source record keeps its full payload.
		fresh := byRef["cus_fresh"]
		require.Nil(t, fresh.ErasedAt)
		var gotFreshFacts, gotFreshData map[string]any
		require.NoError(t, json.Unmarshal(fresh.Facts, &gotFreshFacts))
		require.NoError(t, json.Unmarshal(fresh.Data, &gotFreshData))
		require.Contains(t, gotFreshFacts, "email")
		require.Contains(t, gotFreshData["remote"].([]any)[0], "raw")

		// Merge variant keeps scrubbed facts and data too.
		afterSub, err := q.ListImportRecordsBySource(ctx, gen.ListImportRecordsBySourceParams{
			MerchantID: mid.UUID(), Kind: "subscription", SourceIds: []string{pspID.String() + ":sub_erased"},
		})
		require.NoError(t, err)
		require.Len(t, afterSub, 1)
		erasedSub := afterSub[0]
		require.Equal(t, subRecs[0].ID, erasedSub.ID)
		require.Equal(t, imp.ID, erasedSub.ImportID)
		require.NotNil(t, erasedSub.ErasedAt)
		require.True(t, erasedSub.ErasedAt.Equal(erasedAt))
		require.NotNil(t, erasedSub.CustomerRef)
		require.Equal(t, "cus_erased_ref2", *erasedSub.CustomerRef)
		var gotSubFacts, gotSubData map[string]any
		require.NoError(t, json.Unmarshal(erasedSub.Facts, &gotSubFacts))
		require.NoError(t, json.Unmarshal(erasedSub.Data, &gotSubData))
		require.Equal(t, map[string]any{"subscription_ref": []any{"sub_erased"}, "customer_ref": []any{"cus_erased"}, "plan": []any{"gold"}}, gotSubFacts)
		require.Equal(t, map[string]any{"plan": "gold", "remote": map[string]any{"rail_subscription_id": "sub_erased", "status": "active"}}, gotSubData)
		return nil
	})
	require.NoError(t, err)
}
