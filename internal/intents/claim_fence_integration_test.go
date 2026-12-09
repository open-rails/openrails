//go:build integration

package intents

import (
	"context"
	"encoding/json"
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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

type claimFencePG struct {
	pool   *pgxpool.Pool
	db     *db.DB
	store  *Store
	schema string
	mid    uuid.UUID
	pspNMI uuid.UUID
	pspStr uuid.UUID
	pspSol uuid.UUID
	ctx    context.Context
}

func newClaimFencePG(t *testing.T) *claimFencePG {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "intents_fence_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := uuid.New()
	pspNMI := uuid.New()
	pspStr := uuid.New()
	pspSol := uuid.New()
	ident := func(tbl string) string { return pgx.Identifier{schema, tbl}.Sanitize() }

	_, err = rawPool.Exec(ctx, fmt.Sprintf(
		"INSERT INTO %s (id, slug, status) VALUES ($1, $2, 'active')", ident("merchants"),
	), mid, "fence-"+mid.String()[:8])
	require.NoError(t, err)

	for _, p := range []struct {
		id   uuid.UUID
		key  string
		rail string
		env  string
	}{
		{pspNMI, "nmi", "nmi", "test"},
		{pspStr, "stripe", "stripe", "test"},
		{pspSol, "solana", "solana", "devnet"},
	} {
		_, err = rawPool.Exec(ctx, fmt.Sprintf(
			"INSERT INTO %s (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, $3, $4, $5, $6)", ident("psps"),
		), p.id, mid, p.key, p.rail, p.env, "acct-"+p.key)
		require.NoError(t, err)
	}

	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	return &claimFencePG{
		pool:   rawPool,
		db:     database,
		store:  NewStore(database),
		schema: schema,
		mid:    mid,
		pspNMI: pspNMI,
		pspStr: pspStr,
		pspSol: pspSol,
		ctx:    mctx,
	}
}

func (f *claimFencePG) seedAction(t *testing.T, rail string, pspID uuid.UUID, intentType string, payload []byte) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if payload == nil {
		payload = []byte(`{}`)
	}
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`
		INSERT INTO %s (id, merchant_id, rail, intent_type, psp_id, payload, idempotency_key, status, next_attempt_at, origin)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, 'pending', now() - interval '1 minute', 'system')
	`, pgx.Identifier{f.schema, "actions"}.Sanitize()),
		id, f.mid, rail, intentType, pspID, payload, intentType+":"+id.String(),
	)
	require.NoError(t, err)
	return id
}

func (f *claimFencePG) expireLease(t *testing.T, id uuid.UUID) {
	t.Helper()
	tag, err := f.pool.Exec(t.Context(), fmt.Sprintf(
		"UPDATE %s SET lease_expires_at = now() - interval '1 second' WHERE merchant_id = $1 AND id = $2",
		pgx.Identifier{f.schema, "actions"}.Sanitize(),
	), f.mid, id)
	require.NoError(t, err)
	require.Equal(t, int64(1), tag.RowsAffected())
}

func (f *claimFencePG) evidenceMap(t *testing.T, id uuid.UUID) map[string]any {
	t.Helper()
	row, err := f.store.Get(f.ctx, id)
	require.NoError(t, err)
	if len(row.ResultEvidence) == 0 {
		return map[string]any{}
	}
	var out map[string]any
	require.NoError(t, json.Unmarshal(row.ResultEvidence, &out))
	return out
}

func TestClaimFenceProgressIfAbsent_ActiveIdempotentAndLapsedRejection(t *testing.T) {
	f := newClaimFencePG(t)
	now := time.Now().UTC()

	// 1. Active claim writes once (written=true, err=nil); second write under the
	//    SAME active claim is idempotent (written=false, err=nil).
	saleID := f.seedAction(t, "nmi", f.pspNMI, "card_sale", []byte(`{"order":"1"}`))
	claim1, ok, err := f.store.ClaimNowByID(f.ctx, saleID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, StatusInFlight, claim1.Status)
	require.Equal(t, int32(1), claim1.ClaimToken)

	claim1Ctx, _ := withClaim(f.ctx, claim1)
	written, err := f.store.RecordProgressIfAbsent(claim1Ctx, saleID, "sale_submitted", true)
	require.NoError(t, err)
	require.True(t, written)
	require.Equal(t, true, f.evidenceMap(t, saleID)["sale_submitted"])

	// Repeating under the SAME active claim must return (false, nil), NOT ErrClaimLost.
	written, err = f.store.RecordProgressIfAbsent(claim1Ctx, saleID, "sale_submitted", true)
	require.NoError(t, err)
	require.False(t, written)

	// 2. Expired lease BEFORE recovery even runs: Postgres physically rejects
	//    RecordProgressIfAbsent with ErrClaimLost and leaves result_evidence untouched.
	sale2ID := f.seedAction(t, "nmi", f.pspNMI, "card_sale", []byte(`{"order":"2"}`))
	staleClaim, ok, err := f.store.ClaimNowByID(f.ctx, sale2ID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	staleCtx, _ := withClaim(f.ctx, staleClaim)

	f.expireLease(t, sale2ID)
	written, err = f.store.RecordProgressIfAbsent(staleCtx, sale2ID, "sale_submitted", true)
	require.False(t, written)
	require.ErrorIs(t, err, ErrClaimLost)
	require.Empty(t, f.evidenceMap(t, sale2ID), "expired claim must leave result_evidence completely untouched")

	// 3. Recovery + Claim 2 takeover: stale Claim 1 is physically rejected by
	//    Postgres on BOTH RecordProgressIfAbsent and RecordProgress, leaving
	//    result_evidence untouched.
	recovered, err := f.db.Gen(f.ctx).RecoverAbandonedActionByID(f.ctx, gen.RecoverAbandonedActionByIDParams{
		MerchantID: f.mid, ID: sale2ID, Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), recovered)

	claim2, ok, err := f.store.ClaimUnknownByID(f.ctx, sale2ID, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, StatusUnknownNeedsVerify, claim2.Status)
	require.Greater(t, claim2.ClaimToken, staleClaim.ClaimToken)
	claim2Ctx, _ := withClaim(f.ctx, claim2)

	// Stale Claim 1 attempts RecordProgressIfAbsent -> rejected with ErrClaimLost!
	written, err = f.store.RecordProgressIfAbsent(staleCtx, sale2ID, "sale_submitted", true)
	require.False(t, written)
	require.ErrorIs(t, err, ErrClaimLost)
	require.Empty(t, f.evidenceMap(t, sale2ID))

	// Stale Claim 1 attempts RecordProgress -> rejected with ErrClaimLost!
	err = f.store.RecordProgress(staleCtx, sale2ID, map[string]any{"transaction_id": "stale_tx"})
	require.ErrorIs(t, err, ErrClaimLost)
	require.Empty(t, f.evidenceMap(t, sale2ID))

	// Live Claim 2 writes progress & write-once marker cleanly.
	require.NoError(t, f.store.RecordProgress(claim2Ctx, sale2ID, map[string]any{"verified_by": "claim2"}))
	written, err = f.store.RecordProgressIfAbsent(claim2Ctx, sale2ID, "sale_submitted", true)
	require.NoError(t, err)
	require.True(t, written)
	ev := f.evidenceMap(t, sale2ID)
	require.Equal(t, "claim2", ev["verified_by"])
	require.Equal(t, true, ev["sale_submitted"])

	// Even when the key ALREADY exists under Claim 2, stale Claim 1 MUST still
	// receive ErrClaimLost (not idempotent false, nil).
	written, err = f.store.RecordProgressIfAbsent(staleCtx, sale2ID, "sale_submitted", true)
	require.False(t, written)
	require.ErrorIs(t, err, ErrClaimLost)
}

func TestClaimFenceProgressIfAbsent_RefusalGuard(t *testing.T) {
	f := newClaimFencePG(t)
	now := time.Now().UTC()

	saleID := f.seedAction(t, "nmi", f.pspNMI, "card_sale", []byte(`{"order":"refused"}`))
	claim1, ok, err := f.store.ClaimNowByID(f.ctx, saleID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	claim1Ctx, _ := withClaim(f.ctx, claim1)

	require.NoError(t, f.store.RecordProgress(claim1Ctx, saleID, map[string]any{"not_executed": true}))

	// Active claim still matches, so Postgres refuses contradicting sale_submitted
	// with (written=false, err=nil) rather than ErrClaimLost, and keeps result_evidence clean.
	written, err := f.store.RecordProgressIfAbsent(claim1Ctx, saleID, "sale_submitted", true)
	require.NoError(t, err)
	require.False(t, written)
	ev := f.evidenceMap(t, saleID)
	require.Equal(t, true, ev["not_executed"])
	_, hasSubmitted := ev["sale_submitted"]
	require.False(t, hasSubmitted)
}

func TestClaimFenceSecondaryAndCompletionQueries_LapsedWorkerRejectedByPostgres(t *testing.T) {
	f := newClaimFencePG(t)
	now := time.Now().UTC()

	// Seed a Stripe subscription_collection with a valid payload for BeginCollectedPayment / ArmLostSubmissionResend / RetainCollectionCandidate / RetainRecurringDecline / CompleteActionCollection.
	subCollID := f.seedAction(t, "stripe", f.pspStr, subscriptions.TypeSubscriptionCollection, []byte(`{"attempt":0}`))
	claim1, ok, err := f.store.ClaimNowByID(f.ctx, subCollID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	claim1Ctx, _ := withClaim(f.ctx, claim1)

	// Claim 1 writes submitted_at so resend arming preconditions are satisfied.
	written, err := f.store.RecordProgressIfAbsent(claim1Ctx, subCollID, "submitted_at", now.Format(time.RFC3339Nano))
	require.NoError(t, err)
	require.True(t, written)

	// Claim 1 lapses; recovery + Claim 2 takes over.
	f.expireLease(t, subCollID)
	_, err = f.db.Gen(f.ctx).RecoverAbandonedActionByID(f.ctx, gen.RecoverAbandonedActionByIDParams{
		MerchantID: f.mid, ID: subCollID, Now: now,
	})
	require.NoError(t, err)
	claim2, ok, err := f.store.ClaimUnknownByID(f.ctx, subCollID, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	require.Greater(t, claim2.ClaimToken, claim1.ClaimToken)

	// Stale Claim 1 cannot arm a resend.
	err = f.store.ArmLostSubmissionResend(claim1Ctx, claim1, 1)
	require.ErrorIs(t, err, ErrClaimLost)
	_, hasArmed := f.evidenceMap(t, subCollID)["resend_armed"]
	require.False(t, hasArmed)

	// Stale Claim 1 cannot write collection_candidate in Postgres; live Claim 2 can.
	rows, err := f.db.Gen(f.ctx).RetainActionCollectionCandidate(f.ctx, gen.RetainActionCollectionCandidateParams{
		ID: subCollID, MerchantID: f.mid, PspID: f.pspStr, IntentType: subscriptions.TypeSubscriptionCollection,
		Payload: claim1.Payload, ClaimToken: claim1.ClaimToken, Candidate: []byte(`{"transaction_id":"pi_stale"}`),
	})
	require.NoError(t, err)
	require.Zero(t, rows, "stale claim_token must not write collection_candidate")
	_, hasCandidate := f.evidenceMap(t, subCollID)["collection_candidate"]
	require.False(t, hasCandidate)

	rows, err = f.db.Gen(f.ctx).RetainActionCollectionCandidate(f.ctx, gen.RetainActionCollectionCandidateParams{
		ID: subCollID, MerchantID: f.mid, PspID: f.pspStr, IntentType: subscriptions.TypeSubscriptionCollection,
		Payload: claim2.Payload, ClaimToken: claim2.ClaimToken, Candidate: []byte(`{"transaction_id":"pi_live"}`),
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), rows)

	// Stale Claim 1 cannot write rebill_decline in Postgres; live Claim 2 can.
	rows, err = f.db.Gen(f.ctx).RetainActionRebillDecline(f.ctx, gen.RetainActionRebillDeclineParams{
		ID: subCollID, MerchantID: f.mid, PspID: f.pspStr, Payload: claim1.Payload,
		ClaimToken: claim1.ClaimToken, Decline: []byte(`{"response_code":200}`),
	})
	require.NoError(t, err)
	require.Zero(t, rows, "stale claim_token must not write rebill_decline")
	_, hasDecline := f.evidenceMap(t, subCollID)["rebill_decline"]
	require.False(t, hasDecline)

	// Stale Claim 1 cannot commit CompleteActionCollection underneath Claim 2.
	rows, err = f.db.Gen(f.ctx).CompleteActionCollection(f.ctx, gen.CompleteActionCollectionParams{
		ID: subCollID, MerchantID: f.mid, ClaimToken: claim1.ClaimToken,
		Status: StatusFailedTerminal, Evidence: []byte(`{"stale":true}`), Reason: "stale failure", Now: now,
	})
	require.NoError(t, err)
	require.Zero(t, rows, "stale claim_token must not complete collection under active Claim 2")

	// Live Claim 2 CAN arm resend, retain decline, and complete collection.
	claim2Ctx, _ := withClaim(f.ctx, claim2)
	require.NoError(t, f.store.ArmLostSubmissionResend(claim2Ctx, claim2, 1))
	require.Equal(t, float64(1), f.evidenceMap(t, subCollID)["resend_armed"])

	rows, err = f.db.Gen(f.ctx).RetainActionRebillDecline(f.ctx, gen.RetainActionRebillDeclineParams{
		ID: subCollID, MerchantID: f.mid, PspID: f.pspStr, Payload: claim2.Payload,
		ClaimToken: claim2.ClaimToken, Decline: []byte(`{"response_code":200}`),
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), rows)

	rows, err = f.db.Gen(f.ctx).CompleteActionCollection(f.ctx, gen.CompleteActionCollectionParams{
		ID: subCollID, MerchantID: f.mid, ClaimToken: claim2.ClaimToken,
		Status: StatusFailedTerminal, Evidence: []byte(`{"declined":true}`), Reason: "declined", Now: now,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), rows)

	// Verify CompleteSaleOutcome, CompleteTierChangeOutcome, CompleteInitialEnrollmentOutcome,
	// CompleteCustodianMethodDelete, RetainActionRebillPreparation, FenceSolanaPullSubmission,
	// and FreezeSolanaPullAgreement all reject a stale claim_token in Postgres.
	saleID := f.seedAction(t, "nmi", f.pspNMI, "card_sale", []byte(`{}`))
	saleClaim, ok, err := f.store.ClaimNowByID(f.ctx, saleID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	reason := "stale"
	rows, err = f.db.Gen(f.ctx).CompleteSaleOutcome(f.ctx, gen.CompleteSaleOutcomeParams{
		MerchantID: f.mid, ID: saleID, ClaimToken: saleClaim.ClaimToken + 99,
		Status: StatusFailedTerminal, Evidence: []byte(`{}`), Reason: &reason, Now: now,
	})
	require.NoError(t, err)
	require.Zero(t, rows)

	tierID := f.seedAction(t, "nmi", f.pspNMI, TypeTierChange, []byte(`{}`))
	tierClaim, ok, err := f.store.ClaimNowByID(f.ctx, tierID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	rows, err = f.db.Gen(f.ctx).CompleteTierChangeOutcome(f.ctx, gen.CompleteTierChangeOutcomeParams{
		MerchantID: f.mid, ID: tierID, ClaimToken: tierClaim.ClaimToken + 99,
		Status: StatusFailedTerminal, Evidence: []byte(`{}`), Reason: &reason, Now: now,
	})
	require.NoError(t, err)
	require.Zero(t, rows)

	initID := f.seedAction(t, "nmi", f.pspNMI, subscriptions.TypeInitialMembership, []byte(`{}`))
	initClaim, ok, err := f.store.ClaimNowByID(f.ctx, initID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	rows, err = f.db.Gen(f.ctx).CompleteInitialEnrollmentOutcome(f.ctx, gen.CompleteInitialEnrollmentOutcomeParams{
		MerchantID: f.mid, ID: initID, ClaimToken: initClaim.ClaimToken + 99,
		Status: StatusFailedTerminal, Evidence: []byte(`{}`), Reason: &reason, Now: now,
	})
	require.NoError(t, err)
	require.Zero(t, rows)

	delID := f.seedAction(t, "nmi", f.pspNMI, TypeMethodDelete, []byte(`{}`))
	delClaim, ok, err := f.store.ClaimNowByID(f.ctx, delID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	rows, err = f.db.Gen(f.ctx).CompleteCustodianMethodDelete(f.ctx, gen.CompleteCustodianMethodDeleteParams{
		MerchantID: f.mid, ID: delID, ClaimToken: delClaim.ClaimToken + 99,
		Evidence: []byte(`{}`), Now: now,
	})
	require.NoError(t, err)
	require.Zero(t, rows)

	rebillID := f.seedAction(t, "nmi", f.pspNMI, subscriptions.TypeManualRebill, []byte(`{"attempt":0}`))
	rebillClaim, ok, err := f.store.ClaimNowByID(f.ctx, rebillID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	rows, err = f.db.Gen(f.ctx).RetainActionRebillPreparation(f.ctx, gen.RetainActionRebillPreparationParams{
		ID: rebillID, MerchantID: f.mid, PspID: f.pspNMI, Payload: rebillClaim.Payload,
		ClaimToken: rebillClaim.ClaimToken + 99, Preparation: []byte(`{"plan":"p1"}`),
	})
	require.NoError(t, err)
	require.Zero(t, rows)

	solID := f.seedAction(t, "solana", f.pspSol, "solana_pull", []byte(`{}`))
	solClaim, ok, err := f.store.ClaimNowByID(f.ctx, solID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	rows, err = f.db.Gen(f.ctx).FreezeSolanaPullAgreement(f.ctx, gen.FreezeSolanaPullAgreementParams{
		MerchantID: f.mid, ID: solID, Attempts: solClaim.Attempts, ClaimToken: solClaim.ClaimToken + 99,
		Agreement: []byte(`{"amount":100}`), Now: now,
	})
	require.NoError(t, err)
	require.Zero(t, rows)
	rows, err = f.db.Gen(f.ctx).FenceSolanaPullSubmission(f.ctx, gen.FenceSolanaPullSubmissionParams{
		MerchantID: f.mid, ID: solID, Attempts: solClaim.Attempts, ClaimToken: solClaim.ClaimToken + 99,
		Signature: "5sigStale", Execution: []byte(`{"sig":"5sigStale"}`), Now: now,
	})
	require.NoError(t, err)
	require.Zero(t, rows)

	// MarkActionSent (breaker) rejects stale claim_token and expired lease.
	sentID := f.seedAction(t, "nmi", f.pspNMI, TypeRefund, []byte(`{}`))
	sentClaim, ok, err := f.store.ClaimNowByID(f.ctx, sentID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	staleSent := sentClaim
	staleSent.ClaimToken = sentClaim.ClaimToken + 99
	require.ErrorIs(t, f.store.MarkSent(f.ctx, staleSent), ErrClaimLost)

	f.expireLease(t, sentID)
	require.ErrorIs(t, f.store.MarkSent(f.ctx, sentClaim), ErrClaimLost)

	// Active claim with live lease marks sent once, and a second call fails.
	sentID2 := f.seedAction(t, "nmi", f.pspNMI, TypeRefund, []byte(`{}`))
	sentClaim2, ok, err := f.store.ClaimNowByID(f.ctx, sentID2, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	sentClaim2Ctx, _ := withClaim(f.ctx, sentClaim2)
	require.NoError(t, f.store.MarkSent(sentClaim2Ctx, sentClaim2))
	require.ErrorIs(t, f.store.MarkSent(sentClaim2Ctx, sentClaim2), ErrClaimLost)
}

func TestClaimFenceUnclaimedLifecycleAnnotations(t *testing.T) {
	f := newClaimFencePG(t)
	now := time.Now().UTC()

	// 1. MarkSubscriptionCollectionCancelRevoked works without a claim on pending
	//    collections and is write-once.
	subCollID := f.seedAction(t, "stripe", f.pspStr, subscriptions.TypeSubscriptionCollection, []byte(`{}`))
	at1, err := json.Marshal(now.Format(time.RFC3339Nano))
	require.NoError(t, err)
	at2, err := json.Marshal(now.Add(time.Minute).Format(time.RFC3339Nano))
	require.NoError(t, err)

	n, err := f.db.Gen(f.ctx).MarkSubscriptionCollectionCancelRevoked(f.ctx, gen.MarkSubscriptionCollectionCancelRevokedParams{
		MerchantID: f.mid, ID: subCollID, RevokedAt: at1,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	n, err = f.db.Gen(f.ctx).MarkSubscriptionCollectionCancelRevoked(f.ctx, gen.MarkSubscriptionCollectionCancelRevokedParams{
		MerchantID: f.mid, ID: subCollID, RevokedAt: at2,
	})
	require.NoError(t, err)
	require.Zero(t, n, "cancel_revoked_access_at must be write-once")
	require.Equal(t, now.Format(time.RFC3339Nano), f.evidenceMap(t, subCollID)["cancel_revoked_access_at"])

	// 2. Store.MarkInvoiceClosed works without a claim on an unresolved card_sale.
	saleID := f.seedAction(t, "stripe", f.pspStr, "card_sale", []byte(`{}`))
	require.NoError(t, f.store.MarkInvoiceClosed(f.ctx, saleID))
	require.Equal(t, "true", f.evidenceMap(t, saleID)["invoice_closed"])
}

func TestStripeReplayWindowUsesDatabaseClock(t *testing.T) {
	f := newClaimFencePG(t)
	now := time.Now().UTC()

	// Seed a Stripe invoice_collection and fence it with a wildly skewed
	// writer application clock (+2h ahead of real time).
	collID := f.seedAction(t, "stripe", f.pspStr, TypeInvoiceCollection, []byte(`{}`))
	claim, ok, err := f.store.ClaimNowByID(f.ctx, collID, now, DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	claimCtx, _ := withClaim(f.ctx, claim)

	skewedWriterTime := now.Add(2 * time.Hour)
	written, err := f.store.RecordProgressIfAbsent(claimCtx, collID, "submitted_at", skewedWriterTime.Format(time.RFC3339Nano))
	require.NoError(t, err)
	require.True(t, written)

	// submitted_db_at must be stamped by PostgreSQL now(), ignoring the writer's
	// +2h skewed clock, and generic progress writes cannot overwrite it.
	ev := f.evidenceMap(t, collID)
	rawDBAt, ok := ev[SubmittedDBAtKey].(string)
	require.True(t, ok, "submitted_db_at must be stamped when submitted_at is fenced")
	dbAt, err := time.Parse(time.RFC3339Nano, rawDBAt)
	require.NoError(t, err)
	require.WithinDuration(t, now, dbAt, 30*time.Second, "submitted_db_at must track database time, not skewed app clock")
	require.Error(t, f.store.RecordProgress(claimCtx, collID, map[string]any{SubmittedDBAtKey: skewedWriterTime.Format(time.RFC3339Nano)}))

	// Inside Stripe's 24h retention window on DB clock: StripeReplaySafe is true.
	safe, err := f.store.StripeReplaySafe(f.ctx, claim)
	require.NoError(t, err)
	require.True(t, safe)

	// Age submitted_db_at past Stripe's 24h retention while leaving submitted_at
	// at +2h ahead (simulating a skewed writer + skewed replayer >2h behind).
	_, err = f.pool.Exec(f.ctx, fmt.Sprintf(
		"UPDATE %s SET result_evidence = jsonb_set(result_evidence, '{submitted_db_at}', to_jsonb(to_char((now() - interval '24 hours 5 minutes') AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"'))) WHERE merchant_id = $1 AND id = $2",
		pgx.Identifier{f.schema, "actions"}.Sanitize(),
	), f.mid, collID)
	require.NoError(t, err)

	// DB-clock check refuses replay and SQL ArmLostSubmissionResend refuses to arm.
	safe, err = f.store.StripeReplaySafe(f.ctx, claim)
	require.NoError(t, err)
	require.False(t, safe, "DB-clock replay window must reject replay past 24h regardless of skewed submitted_at")

	err = f.store.ArmLostSubmissionResend(claimCtx, claim, 1)
	require.ErrorIs(t, err, ErrClaimLost, "ArmActionResend SQL must refuse arming past DB-clock retention window")
	_, hasArmed := f.evidenceMap(t, collID)["resend_armed"]
	require.False(t, hasArmed)
}
