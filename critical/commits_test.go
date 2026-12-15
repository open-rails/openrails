//go:build integration

package critical_test

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestCommits(t *testing.T) {
	t.Run("OR-J22-S316/prepaid-commit-grant-on-paid-vs-invoiced-and-void-revocation", prepaidCommitGrantOnAndVoidRevocation)
	t.Run("OR-J22-S317/prepaid-commit-expiry-rollover-cap-and-asc606-breakage-conservation", prepaidCommitRolloverAndBreakageConservation)
	t.Run("OR-J22-S318/postpaid-commit-marc-shortfall-trueup-and-met-minimum-zero-trueup", postpaidCommitMARCShortfallAndMetMinimum)
}

func commitReportFiguresUSD(t *testing.T, client *openrails.Client, month string) map[billing.RevenueFigure]int64 {
	t.Helper()
	report, err := invoke[*billing.RevenueReport](t.Context(), client, "GetRevenueReport", billing.GetRevenueReportParams{Month: month})
	require.NoError(t, err)
	require.Equal(t, month, report.Month)
	out := map[billing.RevenueFigure]int64{}
	for _, line := range report.Lines {
		if line.Currency == "USD" {
			out[line.Figure] += parseUSD(t, line.Amount)
		}
	}
	return out
}

func uniqueMonths(months ...string) []string {
	var out []string
	for _, m := range months {
		if m != "" && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// Prepaid commits with grant_on=paid wait for settlement before minting the
// scoped credit grant, while grant_on=invoiced mint immediately on invoice
// finalization, revoke the unspent grant on invoice void, and never double-grant
// when the invoice is subsequently paid.
func prepaidCommitGrantOnAndVoidRevocation(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	fleet := quietFleet(t, w)

	usageMeter(t, w.alpha, 1_000_000)

	custA := billing.CustomerID(uuid.New())
	custB := billing.CustomerID(uuid.New())
	custC := billing.CustomerID(uuid.New())
	require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{custA, custB, custC}))

	// Customer A: grant_on=paid scheduled 1s ahead so CommitsWorker runs it via billing_pass.
	wallStartMonth := time.Now().UTC().Format("2006-01")
	t0 := w.clock.Now().UTC().Truncate(time.Microsecond)
	startsA := t0.Add(time.Second)
	endsA := startsA.Add(30 * 24 * time.Hour)

	commitA, err := w.alpha.Commits().Create(ctx, billing.CreateCommitParams{
		CustomerID:          custA,
		Kind:                billing.CommitKindPrepaid,
		Currency:            "USD",
		TotalAmount:         decUSD(100_000_000),
		CreditAmount:        ptr(decUSD(100_000_000)),
		GrantOn:             billing.CommitGrantOnPaid,
		ApplicableMeterKeys: []string{"compute"},
		ApplicableOrigins:   []billing.InvoiceOrigin{billing.InvoiceOriginUsage},
		CollectionMethod:    billing.CollectSendInvoice,
		NetTermsDays:        ptr(30),
		StartsAt:            startsA,
		EndsAt:              endsA,
		InstallmentCount:    1,
	}, openrails.WithIdempotencyKey("s316-commit-a"))
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusScheduled, commitA.Status)
	require.Len(t, commitA.Installments, 1)
	require.Equal(t, billing.CommitInstallmentScheduled, commitA.Installments[0].Status)
	require.Nil(t, commitA.Installments[0].InvoiceID)
	require.Nil(t, commitA.Installments[0].CreditGrantID)

	w.clock.advanceTo(startsA)
	runRegistered(t, fleet, "openrails.billing_pass", 1)

	commitA, err = w.alpha.Commits().Get(ctx, commitA.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusActive, commitA.Status)
	instA := commitA.Installments[0]
	require.Equal(t, billing.CommitInstallmentInvoiced, instA.Status)
	require.NotNil(t, instA.InvoiceID)
	require.Nil(t, instA.CreditGrantID, "grant_on=paid must not mint a credit grant before payment")

	invA, err := w.alpha.Invoices().Get(ctx, *instA.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceOpen, invA.Status)
	require.Equal(t, decUSD(100_000_000), invA.Total)
	require.Equal(t, billing.CollectSendInvoice, invA.CollectionMethod)
	require.Equal(t, commitA.ID.String(), invA.Metadata["commit_id"])
	require.Equal(t, instA.ID.String(), invA.Metadata["commit_installment_id"])

	balA, err := invoke[*billing.CreditBalance](ctx, w.alpha, "GetCreditBalance", custA, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(0), balA.Balance, "customer must hold zero credit before paying a grant_on=paid invoice")

	payA, err := w.alpha.Payments().Create(ctx, billing.RecordExternalPaymentParams{
		InvoiceID:     *instA.InvoiceID,
		Amount:        decUSD(100_000_000),
		TransactionID: "s316-wire-a",
	})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, payA.Status)

	commitA, err = w.alpha.Commits().Get(ctx, commitA.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusCompleted, commitA.Status)
	instA = commitA.Installments[0]
	require.Equal(t, billing.CommitInstallmentCompleted, instA.Status)
	require.NotNil(t, instA.CreditGrantID)

	grantA, err := invoke[*billing.CreditGrant](ctx, w.alpha, "GetCreditGrant", *instA.CreditGrantID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantActive, grantA.Status)
	require.Equal(t, decUSD(100_000_000), grantA.Amount)
	require.Equal(t, decUSD(100_000_000), grantA.RemainingAmount)
	require.Equal(t, decUSD(100_000_000), grantA.PaidAmount)
	require.NotNil(t, grantA.PaidCurrency)
	require.Equal(t, catalog.Currency("USD"), *grantA.PaidCurrency)
	require.NotNil(t, grantA.SourceID)
	require.Equal(t, "commit_inst:"+instA.ID.UUID().String(), *grantA.SourceID)
	require.Equal(t, []string{"compute"}, grantA.ApplicableMeterKeys)
	require.Equal(t, []billing.InvoiceOrigin{billing.InvoiceOriginUsage}, grantA.ApplicableOrigins)

	balA, err = invoke[*billing.CreditBalance](ctx, w.alpha, "GetCreditBalance", custA, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(100_000_000), balA.Balance)

	// Confirm deferred credit revenue and credits sold reflect Customer A's $100 prepaid commit.
	runA := window(w)
	require.EqualValues(t, 100_000_000, held(t, w.alpha, "deferred_revenue_credit", "USD", runA))
	require.EqualValues(t, 100_000_000, creditsSoldIn(t, w.alpha, runA, "USD"))

	if wallNow := time.Now().UTC(); wallNow.After(w.clock.Now()) {
		w.clock.advanceTo(wallNow)
	}
	clockMonth := w.clock.Now().UTC().Format("2006-01")
	wallEndMonth := time.Now().UTC().Format("2006-01")
	var reportSold int64
	for _, m := range uniqueMonths(wallStartMonth, wallEndMonth, clockMonth) {
		figs := commitReportFiguresUSD(t, w.alpha, m)
		reportSold += figs[billing.RevenueFigureCreditsSold]
	}
	closingFigs := commitReportFiguresUSD(t, w.alpha, clockMonth)
	require.EqualValues(t, 100_000_000, reportSold)
	require.EqualValues(t, 100_000_000, closingFigs[billing.RevenueFigureCreditClosing])

	// Customer B: grant_on=invoiced mints immediately upon invoicing and revokes on invoice void.
	startsB := w.clock.Now().UTC().Truncate(time.Microsecond).Add(time.Second)
	endsB := startsB.Add(30 * 24 * time.Hour)

	commitB, err := w.alpha.Commits().Create(ctx, billing.CreateCommitParams{
		CustomerID:          custB,
		Kind:                billing.CommitKindPrepaid,
		Currency:            "USD",
		TotalAmount:         decUSD(50_000_000),
		GrantOn:             billing.CommitGrantOnInvoiced,
		ApplicableMeterKeys: []string{"compute"},
		ApplicableOrigins:   []billing.InvoiceOrigin{billing.InvoiceOriginUsage},
		CollectionMethod:    billing.CollectSendInvoice,
		NetTermsDays:        ptr(30),
		StartsAt:            startsB,
		EndsAt:              endsB,
		InstallmentCount:    1,
	}, openrails.WithIdempotencyKey("s316-commit-b"))
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusScheduled, commitB.Status)

	w.clock.advanceTo(startsB)
	runRegistered(t, fleet, "openrails.billing_pass", 1)

	commitB, err = w.alpha.Commits().Get(ctx, commitB.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusActive, commitB.Status)
	instB := commitB.Installments[0]
	require.Equal(t, billing.CommitInstallmentGranted, instB.Status)
	require.NotNil(t, instB.InvoiceID)
	require.NotNil(t, instB.CreditGrantID)

	invB, err := w.alpha.Invoices().Get(ctx, *instB.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceOpen, invB.Status)

	balB, err := invoke[*billing.CreditBalance](ctx, w.alpha, "GetCreditBalance", custB, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(50_000_000), balB.Balance, "grant_on=invoiced must grant credit before invoice payment")

	voidedB, err := w.alpha.Invoices().Void(ctx, *instB.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceVoid, voidedB.Status)

	grantB, err := invoke[*billing.CreditGrant](ctx, w.alpha, "GetCreditGrant", *instB.CreditGrantID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantVoided, grantB.Status)
	require.Equal(t, decUSD(0), grantB.RemainingAmount)
	require.NotNil(t, grantB.VoidedAt)

	balB, err = invoke[*billing.CreditBalance](ctx, w.alpha, "GetCreditBalance", custB, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(0), balB.Balance, "voiding an unpaid grant_on=invoiced invoice must revoke its unspent credit")

	commitB, err = w.alpha.Commits().Get(ctx, commitB.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitInstallmentCanceled, commitB.Installments[0].Status)

	// Customer C: paying an already-granted grant_on=invoiced installment must not double-grant.
	startsC := w.clock.Now().UTC().Truncate(time.Microsecond)
	endsC := startsC.Add(30 * 24 * time.Hour)

	commitC, err := w.alpha.Commits().Create(ctx, billing.CreateCommitParams{
		CustomerID:       custC,
		Kind:             billing.CommitKindPrepaid,
		Currency:         "USD",
		TotalAmount:      decUSD(50_000_000),
		GrantOn:          billing.CommitGrantOnInvoiced,
		CollectionMethod: billing.CollectSendInvoice,
		NetTermsDays:     ptr(30),
		StartsAt:         startsC,
		EndsAt:           endsC,
		InstallmentCount: 1,
	}, openrails.WithIdempotencyKey("s316-commit-c"))
	require.NoError(t, err)
	require.Len(t, commitC.Installments, 1)
	instC := commitC.Installments[0]
	require.Equal(t, billing.CommitInstallmentGranted, instC.Status)
	require.NotNil(t, instC.InvoiceID)
	require.NotNil(t, instC.CreditGrantID)
	origGrantC := *instC.CreditGrantID

	payC, err := w.alpha.Payments().Create(ctx, billing.RecordExternalPaymentParams{
		InvoiceID:     *instC.InvoiceID,
		Amount:        decUSD(50_000_000),
		TransactionID: "s316-wire-c",
	})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, payC.Status)

	commitC, err = w.alpha.Commits().Get(ctx, commitC.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusCompleted, commitC.Status)
	require.Equal(t, billing.CommitInstallmentCompleted, commitC.Installments[0].Status)
	require.NotNil(t, commitC.Installments[0].CreditGrantID)
	require.Equal(t, origGrantC, *commitC.Installments[0].CreditGrantID)

	grantsC, err := invoke[*billing.ListPage[billing.CreditGrant]](ctx, w.alpha, "ListCreditGrants", billing.CreditGrantListParams{
		CustomerID: custC,
		Currency:   "USD",
	})
	require.NoError(t, err)
	require.Len(t, grantsC.Items, 1, "paying a grant_on=invoiced installment must not mint a duplicate grant")
	require.Equal(t, origGrantC, grantsC.Items[0].ID)

	balC, err := invoke[*billing.CreditBalance](ctx, w.alpha, "GetCreditBalance", custC, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(50_000_000), balC.Balance)

	booksAudited(t, w)
}

// Expiring a discounted prepaid commit ($80 paid for $100 face credit) with a
// $20 rollover cap after $40 of usage rolls over exactly $20 with proportional
// $16 paid basis and matching scope, recognizes $32 breakage on the remaining
// $40, excludes the rollover grant from credits_sold, and conserves the $80
// paid basis to the micro (UsageRevenue + BreakageRevenue + DeferredEnding).
func prepaidCommitRolloverAndBreakageConservation(t *testing.T) {
	w := newWorld(t, calendarMonths)
	ctx := t.Context()

	wallStartMonth := time.Now().UTC().Format("2006-01")
	earlyInMonth(w)
	now := w.clock.Now().UTC()
	m1Start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	m2Start := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	m1Month := m1Start.Format("2006-01")
	m2Month := m2Start.Format("2006-01")
	grantExpiresAt := m2Start.Add(24 * time.Hour)

	prod, _ := usageMeter(t, w.alpha, 1_000_000)
	customer := billing.CustomerID(uuid.New())
	require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{customer}))

	commit, err := w.alpha.Commits().Create(ctx, billing.CreateCommitParams{
		CustomerID:           customer,
		Kind:                 billing.CommitKindPrepaid,
		Currency:             "USD",
		TotalAmount:          decUSD(80_000_000),
		CreditAmount:         ptr(decUSD(100_000_000)),
		GrantOn:              billing.CommitGrantOnPaid,
		RolloverCap:          ptr(decUSD(20_000_000)),
		RolloverDurationDays: ptr(30),
		ApplicableProductIDs: []billing.ProductID{prod.ID},
		ApplicableMeterKeys:  []string{"compute"},
		ApplicableOrigins:    []billing.InvoiceOrigin{billing.InvoiceOriginUsage},
		CollectionMethod:     billing.CollectSendInvoice,
		NetTermsDays:         ptr(30),
		StartsAt:             m1Start,
		EndsAt:               grantExpiresAt,
		InstallmentCount:     1,
	}, openrails.WithIdempotencyKey("s317-commit"))
	require.NoError(t, err)
	require.Len(t, commit.Installments, 1)
	inst := commit.Installments[0]
	require.Equal(t, billing.CommitInstallmentInvoiced, inst.Status)
	require.NotNil(t, inst.InvoiceID)
	require.Nil(t, inst.CreditGrantID)
	require.Equal(t, decUSD(80_000_000), inst.InvoiceAmount)
	require.NotNil(t, inst.CreditAmount)
	require.Equal(t, decUSD(100_000_000), *inst.CreditAmount)

	pay, err := w.alpha.Payments().Create(ctx, billing.RecordExternalPaymentParams{
		InvoiceID:     *inst.InvoiceID,
		Amount:        decUSD(80_000_000),
		TransactionID: "s317-wire",
	})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, pay.Status)

	commit, err = w.alpha.Commits().Get(ctx, commit.ID)
	require.NoError(t, err)
	inst = commit.Installments[0]
	require.Equal(t, billing.CommitInstallmentCompleted, inst.Status)
	require.NotNil(t, inst.CreditGrantID)
	origGrantID := *inst.CreditGrantID

	origGrant, err := invoke[*billing.CreditGrant](ctx, w.alpha, "GetCreditGrant", origGrantID)
	require.NoError(t, err)
	require.Equal(t, decUSD(100_000_000), origGrant.Amount)
	require.Equal(t, decUSD(80_000_000), origGrant.PaidAmount)
	require.NotNil(t, origGrant.ExpiresAt)
	sameInstant(t, grantExpiresAt, *origGrant.ExpiresAt)

	// Spend $40 of eligible metered usage in Month 1, leaving $60 on the grant.
	require.Empty(t, createEvents(t, w.alpha, usageInput(customer, "s317-usage-40", 40)).Refused)

	fleet := quietFleet(t, w)
	nextMonth(w)
	postDays(t, fleet)

	usageInvs := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, usageInvs, 1)
	require.Equal(t, billing.InvoicePaid, usageInvs[0].Status)
	require.Equal(t, decUSD(40_000_000), usageInvs[0].Total)
	require.Equal(t, decUSD(0), usageInvs[0].AmountDue)

	origGrant, err = invoke[*billing.CreditGrant](ctx, w.alpha, "GetCreditGrant", origGrantID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantActive, origGrant.Status)
	require.Equal(t, decUSD(40_000_000), origGrant.SpentAmount)
	require.Equal(t, decUSD(60_000_000), origGrant.RemainingAmount)

	// Advance past grant_expires_at and run billing_pass to trigger rollover + breakage.
	w.clock.advanceTo(grantExpiresAt.Add(time.Minute))
	postDays(t, fleet)

	origGrant, err = invoke[*billing.CreditGrant](ctx, w.alpha, "GetCreditGrant", origGrantID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantExpired, origGrant.Status)
	require.Equal(t, decUSD(40_000_000), origGrant.SpentAmount)
	require.Equal(t, decUSD(40_000_000), origGrant.ExpiredAmount)
	require.Equal(t, decUSD(0), origGrant.RemainingAmount)

	commit, err = w.alpha.Commits().Get(ctx, commit.ID)
	require.NoError(t, err)
	inst = commit.Installments[0]
	require.NotNil(t, inst.RolloverGrantID, "rollover grant must be linked on the commit installment")
	rollGrantID := *inst.RolloverGrantID
	require.NotEqual(t, origGrantID, rollGrantID)

	rollGrant, err := invoke[*billing.CreditGrant](ctx, w.alpha, "GetCreditGrant", rollGrantID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditGrantActive, rollGrant.Status)
	require.Equal(t, decUSD(20_000_000), rollGrant.Amount)
	require.Equal(t, decUSD(20_000_000), rollGrant.RemainingAmount)
	require.Equal(t, decUSD(16_000_000), rollGrant.PaidAmount, "rollover paid basis must be 20/100 of $80 paid")
	require.NotNil(t, rollGrant.PaidCurrency)
	require.Equal(t, catalog.Currency("USD"), *rollGrant.PaidCurrency)
	require.Equal(t, []billing.ProductID{prod.ID}, rollGrant.ApplicableProductIDs)
	require.Equal(t, []string{"compute"}, rollGrant.ApplicableMeterKeys)
	require.Equal(t, []billing.InvoiceOrigin{billing.InvoiceOriginUsage}, rollGrant.ApplicableOrigins)
	require.NotNil(t, rollGrant.ExpiresAt)
	sameInstant(t, grantExpiresAt.AddDate(0, 0, 30), *rollGrant.ExpiresAt)

	bal, err := invoke[*billing.CreditBalance](ctx, w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(20_000_000), bal.Balance)

	require.Equal(t, map[billing.CreditTransactionType]int64{
		billing.CreditTransactionDeposit:  120_000_000,
		billing.CreditTransactionSpend:    -40_000_000,
		billing.CreditTransactionRollover: -20_000_000,
		billing.CreditTransactionExpire:   -40_000_000,
	}, balanceMoves(t, w.alpha, customer, "USD"))

	// Verify ASC 606 conservation via metrics API: $32 usage + $32 breakage + $16 deferred == $80 paid,
	// with credits_sold excluding the rollover grant.
	run := window(w)
	rev := revenueIn(t, w.alpha, run, "USD")
	deferred := held(t, w.alpha, "deferred_revenue_credit", "USD", run)
	sold := creditsSoldIn(t, w.alpha, run, "USD")
	require.EqualValues(t, 32_000_000, rev["usage_revenue"])
	require.EqualValues(t, 32_000_000, rev["breakage_revenue"])
	require.EqualValues(t, 16_000_000, deferred)
	require.EqualValues(t, 80_000_000, sold, "credits_sold must exclude rollover grants")
	require.EqualValues(t, 80_000_000, rev["usage_revenue"]+rev["breakage_revenue"]+deferred)

	// Verify the same invariants over the monthly RevenueReport endpoint.
	wallEndMonth := time.Now().UTC().Format("2006-01")
	var reportSold, reportUsage, reportBreakage int64
	for _, m := range uniqueMonths(wallStartMonth, wallEndMonth, m1Month, m2Month) {
		figs := commitReportFiguresUSD(t, w.alpha, m)
		reportSold += figs[billing.RevenueFigureCreditsSold]
		reportUsage += figs[billing.RevenueFigureUsageRevenue]
		reportBreakage += figs[billing.RevenueFigureBreakageRevenue]
	}
	m2Closing := commitReportFiguresUSD(t, w.alpha, m2Month)[billing.RevenueFigureCreditClosing]
	require.EqualValues(t, 80_000_000, reportSold, "revenue report credits_sold must exclude rollover grants")
	require.EqualValues(t, 32_000_000, reportUsage)
	require.EqualValues(t, 32_000_000, reportBreakage)
	require.EqualValues(t, 16_000_000, m2Closing)
	require.EqualValues(t, 80_000_000, reportUsage+reportBreakage+m2Closing)

	booksAudited(t, w)
}

// A 2-period postpaid MARC scoped to meter m1 evaluates qualifying finalized
// usage after each period's grace window, emitting a $40 shortfall true-up
// invoice when period 1 reaches $60 (ignoring non-qualifying m2 usage) and
// completing period 2 with zero true-up invoice when qualifying spend reaches
// $125 >= $100.
func postpaidCommitMARCShortfallAndMetMinimum(t *testing.T) {
	w := newWorld(t, calendarMonths)
	ctx := t.Context()

	earlyInMonth(w)
	now := w.clock.Now().UTC()
	m1Start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	m2Start := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	m3Start := time.Date(now.Year(), now.Month()+2, 1, 0, 0, 0, 0, time.UTC)

	applyAllowances(t, w.alpha, `schema_version: 1
meters:
  m1: {event_type: m1_ev, aggregation: sum, value_property: units}
  m2: {event_type: m2_ev, aggregation: sum, value_property: units}
products:
  metered:
    display_name: Metered Services
    prices:
      m1_usage: {kind: metered, currency: USD, metered: {meter: m1, pricing: {model: per_unit, per_unit: {unit_amount: '1 USD'}}}}
      m2_usage: {kind: metered, currency: USD, metered: {meter: m2, pricing: {model: per_unit, per_unit: {unit_amount: '1 USD'}}}}
`)

	customer := billing.CustomerID(uuid.New())
	require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{customer}))

	commit, err := w.alpha.Commits().Create(ctx, billing.CreateCommitParams{
		CustomerID:          customer,
		Kind:                billing.CommitKindPostpaid,
		Currency:            "USD",
		TotalAmount:         decUSD(200_000_000),
		ApplicableMeterKeys: []string{"m1"},
		CollectionMethod:    billing.CollectSendInvoice,
		NetTermsDays:        ptr(30),
		StartsAt:            m1Start,
		EndsAt:              m3Start,
		Installments: []billing.CreateCommitInstallmentParams{
			{
				PeriodStartsAt: m1Start,
				PeriodEndsAt:   m2Start,
				DueAt:          ptr(m2Start.Add(time.Hour)),
				InvoiceAmount:  decUSD(100_000_000),
			},
			{
				PeriodStartsAt: m2Start,
				PeriodEndsAt:   m3Start,
				DueAt:          ptr(m3Start.Add(time.Hour)),
				InvoiceAmount:  decUSD(100_000_000),
			},
		},
	}, openrails.WithIdempotencyKey("s318-postpaid-commit"))
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusScheduled, commit.Status)
	require.Len(t, commit.Installments, 2)
	require.Equal(t, billing.CommitInstallmentScheduled, commit.Installments[0].Status)
	require.Equal(t, billing.CommitInstallmentScheduled, commit.Installments[1].Status)

	fleet := quietFleet(t, w)

	// Period 1: $60 qualifying usage on m1 plus $25 non-qualifying usage on m2.
	require.Empty(t, createEvents(t, w.alpha,
		billing.UsageEvent{
			CustomerID: customer, Invoker: customer.String(), Currency: "USD",
			EventType: "m1_ev", Properties: billing.UsageProperties{"units": 60}, Source: "critical", ID: "s318-p1-m1",
		},
		billing.UsageEvent{
			CustomerID: customer, Invoker: customer.String(), Currency: "USD",
			EventType: "m2_ev", Properties: billing.UsageProperties{"units": 25}, Source: "critical", ID: "s318-p1-m2",
		},
	).Refused)

	nextMonth(w)
	postDays(t, fleet)

	usageInvs := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, usageInvs, 1)
	require.Equal(t, decUSD(125_000_000), usageInvs[0].Total, "Period 1 usage invoice must consolidate $85 usage + $40 MARC shortfall true-up")

	commit, err = w.alpha.Commits().Get(ctx, commit.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusActive, commit.Status)
	inst1 := commit.Installments[0]
	require.Equal(t, billing.CommitInstallmentInvoiced, inst1.Status)
	require.NotNil(t, inst1.QualifiedSpend)
	require.Equal(t, decUSD(60_000_000), *inst1.QualifiedSpend, "non-qualifying m2 usage must not count toward m1-scoped MARC")
	require.NotNil(t, inst1.ShortfallAmount)
	require.Equal(t, decUSD(40_000_000), *inst1.ShortfallAmount)
	require.NotNil(t, inst1.InvoiceID)
	require.Equal(t, usageInvs[0].ID, *inst1.InvoiceID, "shortfall true-up must attach to the Period 1 usage invoice")
	require.Equal(t, billing.CommitInstallmentScheduled, commit.Installments[1].Status)

	trueupInv, err := w.alpha.Invoices().Get(ctx, *inst1.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceOpen, trueupInv.Status)
	require.Equal(t, billing.InvoiceOriginUsage, trueupInv.Origin)
	require.Equal(t, decUSD(125_000_000), trueupInv.Total)
	hasTrueupLine := false
	for _, line := range trueupInv.Lines {
		if line.Amount == decUSD(40_000_000) {
			hasTrueupLine = true
		}
	}
	require.True(t, hasTrueupLine, "consolidated Period 1 usage invoice must carry the $40 shortfall true-up line")

	// Settle Period 1 consolidated invoice so Installment 1 completes cleanly.
	payTrueup, err := w.alpha.Payments().Create(ctx, billing.RecordExternalPaymentParams{
		InvoiceID:     *inst1.InvoiceID,
		Amount:        decUSD(125_000_000),
		TransactionID: "s318-p1-trueup-wire",
	})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, payTrueup.Status)

	commit, err = w.alpha.Commits().Get(ctx, commit.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitInstallmentCompleted, commit.Installments[0].Status)
	require.Equal(t, billing.CommitStatusActive, commit.Status)

	// Period 2: $125 qualifying usage on m1 (>= $100 minimum) -> zero shortfall, no true-up line.
	w.clock.Advance(24 * time.Hour)
	require.Empty(t, createEvents(t, w.alpha, billing.UsageEvent{
		CustomerID: customer, Invoker: customer.String(), Currency: "USD",
		EventType: "m1_ev", Properties: billing.UsageProperties{"units": 125}, Source: "critical", ID: "s318-p2-m1",
	}).Refused)

	nextMonth(w)
	postDays(t, fleet)

	usageInvs = periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, usageInvs, 2)
	require.Equal(t, decUSD(125_000_000), usageInvs[1].Total)

	commit, err = w.alpha.Commits().Get(ctx, commit.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusCompleted, commit.Status)
	inst2 := commit.Installments[1]
	require.Equal(t, billing.CommitInstallmentCompleted, inst2.Status)
	require.NotNil(t, inst2.QualifiedSpend)
	require.Equal(t, decUSD(125_000_000), *inst2.QualifiedSpend)
	require.NotNil(t, inst2.ShortfallAmount)
	require.Equal(t, decUSD(0), *inst2.ShortfallAmount)
	require.Nil(t, inst2.InvoiceID, "met minimum must not emit a true-up invoice")

	merchantInvs, err := invoke[*billing.ListPage[billing.Invoice]](ctx, w.alpha, "ListInvoices", billing.InvoiceListParams{
		CustomerID: customer,
		Origin:     billing.InvoiceOriginMerchant,
	})
	require.NoError(t, err)
	require.Empty(t, merchantInvs.Items, "consolidated Period 1 shortfall and met Period 2 must not emit separate merchant invoices")

	booksAudited(t, w)
}
