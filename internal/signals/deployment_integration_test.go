//go:build integration

package signals

import (
	"context"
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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/migrate"
)

type deploymentTestPG struct {
	pool    *pgxpool.Pool
	db      *db.DB
	schema  string
	nextSeq int
}

func newDeploymentTestPG(t *testing.T) *deploymentTestPG {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "signals_dep_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	return &deploymentTestPG{pool: rawPool, db: database, schema: schema}
}

func (f *deploymentTestPG) seedMerchant(t *testing.T, slug string) (mid, custID uuid.UUID, psps map[string]uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	mid = uuid.New()
	custID = uuid.New()
	psps = map[string]uuid.UUID{}

	_, err := f.db.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid, slug)
	require.NoError(t, err)
	_, err = f.db.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, $3)`, custID, mid, "cus-"+slug)
	require.NoError(t, err)

	f.nextSeq++
	seq := f.nextSeq
	for _, rail := range []string{"nmi", "stripe", "ccbill", "solana"} {
		pid := uuid.New()
		env := "test"
		acct := "acct-" + slug + "-" + rail
		switch rail {
		case "solana":
			env = "devnet"
		case "ccbill":
			acct = fmt.Sprintf("%d", 900000+seq)
		}
		_, err = f.db.DataPool().Exec(ctx, `
			INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, pid, mid, rail, rail, env, acct)
		require.NoError(t, err)
		psps[rail] = pid
	}
	return mid, custID, psps
}

func (f *deploymentTestPG) addPortalCount(t *testing.T, mid uuid.UUID, surface, driver, reason string, hourAt time.Time, count int64) {
	t.Helper()
	_, err := f.db.DataPool().Exec(t.Context(), `
		INSERT INTO billing.signal_counts (merchant_id, signal, subject, hour_at, count)
		VALUES ($1, $2, $3, $4, $5)
	`, mid, SignalPortalClientFailure, surface+":"+driver+":"+reason, hourAt.Truncate(time.Hour), count)
	require.NoError(t, err)
}

func (f *deploymentTestPG) addAttempts(t *testing.T, mid, custID, pspID uuid.UUID, rail, outcome string, at time.Time, n int) {
	t.Helper()
	var declineCause, reason, action any
	switch outcome {
	case "declined":
		declineCause, reason, action = "customer", "declined", "fix_payment_method"
	case "refused":
		declineCause, reason, action = "merchant", "refused", "non_recoverable"
	case "error":
		declineCause, reason, action = "processing", "error", "retry"
	}
	for i := range n {
		_, err := f.db.DataPool().Exec(t.Context(), `
			INSERT INTO billing.payment_attempts (
				merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
				amount, currency, attempted_at, step, outcome, decline_cause, reason, action
			) VALUES ($1, $2, $3, $4, 'initial', 'engine', 'new', 'openrails', 'response',
				10000000, 'USD', $5, '', $6, $7, $8, $9)
		`, mid, custID, pspID, rail, at.Add(time.Duration(i)*time.Millisecond), outcome, declineCause, reason, action)
		require.NoError(t, err)
	}
}

func (f *deploymentTestPG) deploymentIncidentStates(t *testing.T) map[string]string {
	t.Helper()
	rows, err := f.db.DataPool().Query(t.Context(), `
		SELECT type, subject, state FROM billing.incidents WHERE merchant_id IS NULL
	`)
	require.NoError(t, err)
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var typ, subj, state string
		require.NoError(t, rows.Scan(&typ, &subj, &state))
		got[typ+"|"+subj] = state
	}
	require.NoError(t, rows.Err())
	return got
}

func TestEvaluateDeploymentRaisesHoldsAndClears(t *testing.T) {
	now := time.Date(2026, time.December, 6, 15, 30, 0, 0, time.UTC)
	inWindow := now.Add(-10 * time.Minute)

	t.Run("multi-merchant and single-merchant raises", func(t *testing.T) {
		pg := newDeploymentTestPG(t)
		m1, c1, p1 := pg.seedMerchant(t, "m1")
		m2, c2, p2 := pg.seedMerchant(t, "m2")
		m3, c3, p3 := pg.seedMerchant(t, "m3")

		// Portal:
		// Multi-merchant trigger: 2 merchants, 5 total (each merchant < 5).
		pg.addPortalCount(t, m1, "embedded", "collect_js", "elements_mount_timeout", inWindow, 3)
		pg.addPortalCount(t, m2, "embedded", "collect_js", "elements_mount_timeout", inWindow, 2)
		// Single-merchant fallback trigger: 1 merchant, 15 total.
		pg.addPortalCount(t, m1, "pay_url", "iframe", "csp_blocked", inWindow, 15)
		// Below threshold: 2 merchants, 4 total.
		pg.addPortalCount(t, m1, "embedded", "stripe_elements", "elements_script_failed", inWindow, 2)
		pg.addPortalCount(t, m2, "embedded", "stripe_elements", "elements_script_failed", inWindow, 2)

		// Rails:
		// Multi-merchant trigger: 20 attempts across 2 merchants, 2 errors (10% > 5%).
		pg.addAttempts(t, m1, c1, p1["nmi"], "nmi", "approved", inWindow, 9)
		pg.addAttempts(t, m1, c1, p1["nmi"], "nmi", "error", inWindow, 1)
		pg.addAttempts(t, m2, c2, p2["nmi"], "nmi", "approved", inWindow, 9)
		pg.addAttempts(t, m2, c2, p2["nmi"], "nmi", "error", inWindow, 1)
		// Single-merchant fallback trigger: 20 attempts, 4 errors (20% > 15%).
		pg.addAttempts(t, m1, c1, p1["stripe"], "stripe", "approved", inWindow, 16)
		pg.addAttempts(t, m1, c1, p1["stripe"], "stripe", "error", inWindow, 4)
		// Below threshold: 100 attempts, 3 errors (3% <= 5%), 3 merchants.
		pg.addAttempts(t, m1, c1, p1["ccbill"], "ccbill", "approved", inWindow, 33)
		pg.addAttempts(t, m1, c1, p1["ccbill"], "ccbill", "error", inWindow, 1)
		pg.addAttempts(t, m2, c2, p2["ccbill"], "ccbill", "approved", inWindow, 32)
		pg.addAttempts(t, m2, c2, p2["ccbill"], "ccbill", "error", inWindow, 1)
		pg.addAttempts(t, m3, c3, p3["ccbill"], "ccbill", "approved", inWindow, 32)
		pg.addAttempts(t, m3, c3, p3["ccbill"], "ccbill", "error", inWindow, 1)

		require.NoError(t, EvaluateDeployment(t.Context(), pg.db, now))

		got := pg.deploymentIncidentStates(t)
		want := map[string]string{
			incidents.DeploymentPortalDegraded + "|collect_js:elements_mount_timeout": incidents.StateOpen,
			incidents.DeploymentPortalDegraded + "|iframe:csp_blocked":                incidents.StateOpen,
			incidents.DeploymentPaymentsFailing + "|nmi":                              incidents.StateOpen,
			incidents.DeploymentPaymentsFailing + "|stripe":                           incidents.StateOpen,
		}
		require.Equal(t, want, got)
	})

	t.Run("hysteresis holds open incidents and clears recovered ones", func(t *testing.T) {
		pg := newDeploymentTestPG(t)
		m1, c1, p1 := pg.seedMerchant(t, "m1")
		m2, c2, p2 := pg.seedMerchant(t, "m2")

		// Seed already-open deployment incidents.
		q := pg.db.GenDirectory()
		for _, inc := range []struct {
			typ  string
			subj string
		}{
			{incidents.DeploymentPortalDegraded, "collect_js:elements_mount_timeout"},
			{incidents.DeploymentPortalDegraded, "iframe:csp_blocked"},
			{incidents.DeploymentPortalDegraded, "page:page_boot_failed"},
			{incidents.DeploymentPaymentsFailing, "nmi"},
			{incidents.DeploymentPaymentsFailing, "stripe"},
			{incidents.DeploymentPaymentsFailing, "solana_pay"},
		} {
			_, err := incidents.Raise(t.Context(), q, incidents.Incident{
				Type:     inc.typ,
				Subject:  inc.subj,
				Severity: incidents.Critical,
				Action:   "check deployment",
			})
			require.NoError(t, err)
		}

		// Portal: 3 failures holds open; 1 failure resolves; absent subject resolves.
		pg.addPortalCount(t, m1, "embedded", "collect_js", "elements_mount_timeout", inWindow, 2)
		pg.addPortalCount(t, m2, "embedded", "collect_js", "elements_mount_timeout", inWindow, 1)
		pg.addPortalCount(t, m1, "pay_url", "iframe", "csp_blocked", inWindow, 1)

		// Rails: 3/100 (3% >= 2%, >=2 errors) holds open; 3/200 (1.5% < 2%) resolves; 0 traffic resolves.
		pg.addAttempts(t, m1, c1, p1["nmi"], "nmi", "approved", inWindow, 48)
		pg.addAttempts(t, m1, c1, p1["nmi"], "nmi", "error", inWindow, 2)
		pg.addAttempts(t, m2, c2, p2["nmi"], "nmi", "approved", inWindow, 49)
		pg.addAttempts(t, m2, c2, p2["nmi"], "nmi", "error", inWindow, 1)

		pg.addAttempts(t, m1, c1, p1["stripe"], "stripe", "approved", inWindow, 98)
		pg.addAttempts(t, m1, c1, p1["stripe"], "stripe", "error", inWindow, 2)
		pg.addAttempts(t, m2, c2, p2["stripe"], "stripe", "approved", inWindow, 99)
		pg.addAttempts(t, m2, c2, p2["stripe"], "stripe", "error", inWindow, 1)

		require.NoError(t, EvaluateDeployment(t.Context(), pg.db, now))

		got := pg.deploymentIncidentStates(t)
		want := map[string]string{
			incidents.DeploymentPortalDegraded + "|collect_js:elements_mount_timeout": incidents.StateOpen,
			incidents.DeploymentPortalDegraded + "|iframe:csp_blocked":                incidents.StateResolved,
			incidents.DeploymentPortalDegraded + "|page:page_boot_failed":             incidents.StateResolved,
			incidents.DeploymentPaymentsFailing + "|nmi":                              incidents.StateOpen,
			incidents.DeploymentPaymentsFailing + "|stripe":                           incidents.StateResolved,
			incidents.DeploymentPaymentsFailing + "|solana_pay":                       incidents.StateResolved,
		}
		require.Equal(t, want, got)
	})
}

func TestDeploymentPaymentHealthRollup(t *testing.T) {
	pg := newDeploymentTestPG(t)
	now := time.Date(2026, time.December, 6, 15, 0, 0, 0, time.UTC)
	inWindow := now.Add(-20 * time.Minute)

	mAcme, cAcme, pAcme := pg.seedMerchant(t, "acme")
	mBeta, cBeta, pBeta := pg.seedMerchant(t, "beta")
	mGamma, cGamma, pGamma := pg.seedMerchant(t, "gamma")

	// 50 NMI attempts across 3 merchants (2 with errors): 39 approved, 5 declined, 1 refused, 5 errors (10% error rate).
	// acme: 20 attempts, 4 errors (20% error rate); gamma: 10 attempts, 1 error.
	pg.addAttempts(t, mAcme, cAcme, pAcme["nmi"], "nmi", "approved", inWindow, 16)
	pg.addAttempts(t, mAcme, cAcme, pAcme["nmi"], "nmi", "error", inWindow, 4)
	pg.addAttempts(t, mBeta, cBeta, pBeta["nmi"], "nmi", "approved", inWindow, 14)
	pg.addAttempts(t, mBeta, cBeta, pBeta["nmi"], "nmi", "declined", inWindow, 5)
	pg.addAttempts(t, mBeta, cBeta, pBeta["nmi"], "nmi", "refused", inWindow, 1)
	pg.addAttempts(t, mGamma, cGamma, pGamma["nmi"], "nmi", "approved", inWindow, 9)
	pg.addAttempts(t, mGamma, cGamma, pGamma["nmi"], "nmi", "error", inWindow, 1)

	// 9 portal failures across 3 merchants (acme: 5, beta: 2, gamma: 2).
	pg.addPortalCount(t, mAcme, "embedded", "collect_js", "elements_mount_timeout", inWindow, 5)
	pg.addPortalCount(t, mBeta, "embedded", "collect_js", "elements_mount_timeout", inWindow, 2)
	pg.addPortalCount(t, mGamma, "embedded", "collect_js", "elements_mount_timeout", inWindow, 2)

	// Embedded checkout funnel: 100 created, 80 opened, 60 submitted, 50 paid.
	seedSessions := func(n int, status string, opened, submitted, completed bool) {
		var openedAt, submittedAt, completedAt any
		paymentStatus := "requires_payment_method"
		if opened {
			openedAt = inWindow
		}
		if submitted {
			submittedAt = inWindow
		}
		if completed {
			completedAt = inWindow
			paymentStatus = "succeeded"
		}
		for i := range n {
			u1, u2 := uuid.New(), uuid.New()
			var secretHash [32]byte
			copy(secretHash[:16], u1[:])
			copy(secretHash[16:], u2[:])
			var invID any
			if completed {
				id := uuid.New()
				_, err := pg.db.DataPool().Exec(t.Context(), `
					INSERT INTO billing.invoices (
						id, merchant_id, customer_id, origin, status, currency, subtotal, total, number,
						collection_method, payment_status, finalized_at, completed_at
					) VALUES ($1, $2, $3, 'checkout', 'paid', 'USD', 0, 0, $4,
						'charge_automatically', 'succeeded', $5, $5)
				`, id, mAcme, cAcme, int64(i+1), inWindow)
				require.NoError(t, err)
				invID = id
			}
			_, err := pg.db.DataPool().Exec(t.Context(), `
				INSERT INTO billing.checkout_sessions (
					merchant_id, customer_id, origin, status, currency, subtotal, discount_amount,
					tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total,
					payment_status, invoice_id, expires_at, created_at,
					pay_url_secret_hash, saved_payment_methods, embedded, opened_at, submitted_at, completed_at
				) VALUES ($1, $2, 'customer', $3, 'USD', 0, 0, 0, 0, 'none', 'none', 0,
					$4, $5, $6, $7, $8, false, true, $9, $10, $11)
			`, mAcme, cAcme, status, paymentStatus, invID, now.Add(time.Hour), inWindow, secretHash[:], openedAt, submittedAt, completedAt)
			require.NoError(t, err)
		}
	}
	seedSessions(50, "complete", true, true, true)
	seedSessions(10, "open", true, true, false)
	seedSessions(20, "open", true, false, false)
	seedSessions(20, "open", false, false, false)

	res, err := DeploymentPaymentHealth(t.Context(), pg.db, now, "1h")
	require.NoError(t, err)

	require.Equal(t, "1h", res.Window.Last)
	require.True(t, res.Window.To.Equal(now))
	require.True(t, res.Window.From.Equal(now.Add(-time.Hour)))

	require.Len(t, res.Rails, 1)
	require.Equal(t, billing.RailNMI, res.Rails[0].Rail)
	require.Equal(t, int64(50), res.Rails[0].Attempts)
	require.Equal(t, int64(39), res.Rails[0].Approved)
	require.Equal(t, int64(5), res.Rails[0].Declined)
	require.Equal(t, int64(1), res.Rails[0].Refused)
	require.Equal(t, int64(5), res.Rails[0].Errors)
	require.Equal(t, 0.1, res.Rails[0].ErrorRate)
	require.Equal(t, int64(2), res.Rails[0].AffectedMerchants)

	require.Len(t, res.PortalFailures, 1)
	require.Equal(t, billing.PortalFailureDriverCollectJS, res.PortalFailures[0].Driver)
	require.Equal(t, billing.PortalFailureElementsMountTimeout, res.PortalFailures[0].Reason)
	require.Equal(t, int64(9), res.PortalFailures[0].Failures)
	require.Equal(t, int64(3), res.PortalFailures[0].AffectedMerchants)

	require.Len(t, res.CheckoutFunnel, 1)
	require.Equal(t, billing.PortalFailureSurfaceEmbedded, res.CheckoutFunnel[0].Surface)
	require.Equal(t, int64(100), res.CheckoutFunnel[0].Created)
	require.Equal(t, int64(80), res.CheckoutFunnel[0].Opened)
	require.Equal(t, int64(60), res.CheckoutFunnel[0].Submitted)
	require.Equal(t, int64(50), res.CheckoutFunnel[0].Paid)
	require.Equal(t, 0.75, res.CheckoutFunnel[0].SubmissionRate)

	// Top degraded merchant is acme (4 errors + 5 portal failures = 9 > beta/gamma's 2).
	require.GreaterOrEqual(t, len(res.DegradedMerchants), 1)
	require.Equal(t, billing.MerchantID(mAcme), res.DegradedMerchants[0].MerchantID)
	require.Equal(t, "acme", res.DegradedMerchants[0].MerchantSlug)
	require.Equal(t, int64(20), res.DegradedMerchants[0].Attempts)
	require.Equal(t, int64(4), res.DegradedMerchants[0].Errors)
	require.Equal(t, int64(5), res.DegradedMerchants[0].PortalFailures)
	require.Equal(t, 0.2, res.DegradedMerchants[0].ErrorRate)
}
