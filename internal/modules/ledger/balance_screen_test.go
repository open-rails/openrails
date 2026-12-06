package ledger

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/ratecard"
)

func TestNeedsAlertVerification(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		cap        AdmissionCapacity
		state      gen.ListUsageBalanceAlertStateRow
		found      bool
		defaultLow int64
		expired    bool
		want       bool
	}{
		{
			name:       "healthy prepaid well above merchant default low line",
			cap:        AdmissionCapacity{Balance: 1000, Pending: 100},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      true,
			defaultLow: 500,
			want:       false,
		},
		{
			name:       "healthy prepaid with no low line configured",
			cap:        AdmissionCapacity{Balance: 100, Pending: 50},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      true,
			defaultLow: 0,
			want:       false,
		},
		{
			name:       "customer zero override disables merchant default low line",
			cap:        AdmissionCapacity{Balance: 200, Pending: 100},
			state:      gen.ListUsageBalanceAlertStateRow{OwnLowAmount: "0"},
			found:      true,
			defaultLow: 500,
			want:       false,
		},
		{
			name:       "customer higher override crosses low line even though above merchant default",
			cap:        AdmissionCapacity{Balance: 400, Pending: 100},
			state:      gen.ListUsageBalanceAlertStateRow{OwnLowAmount: "300"},
			found:      true,
			defaultLow: 100,
			want:       true,
		},
		{
			name:       "exact merchant default low line boundary triggers Stage 2",
			cap:        AdmissionCapacity{Balance: 600, Pending: 100},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      true,
			defaultLow: 500,
			want:       true,
		},
		{
			name:       "depleted boundary available == 0 triggers Stage 2",
			cap:        AdmissionCapacity{Balance: 100, Pending: 100},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      true,
			defaultLow: 0,
			want:       true,
		},
		{
			name:       "overdraft reduces available to zero and triggers Stage 2",
			cap:        AdmissionCapacity{Balance: 200, Overdraft: 150, Pending: 50},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      true,
			defaultLow: 0,
			want:       true,
		},
		{
			name:       "accrued running charge reduces available below low line",
			cap:        AdmissionCapacity{Balance: 500, Pending: 100, Accrued: 250},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      true,
			defaultLow: 200,
			want:       true,
		},
		{
			name:       "outstanding owed raises floor and spend floor",
			cap:        AdmissionCapacity{Balance: 500, Pending: 100, OutstandingOwed: 300},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      true,
			defaultLow: 100,
			want:       true,
		},
		{
			name:       "active running charge always verified for BalanceDeadlineArgs",
			cap:        AdmissionCapacity{Balance: 10_000, Pending: 1},
			state:      gen.ListUsageBalanceAlertStateRow{HasRunningCharge: true},
			found:      true,
			defaultLow: 100,
			want:       true,
		},
		{
			name:       "expiring grant always verified for BalanceDeadlineArgs",
			cap:        AdmissionCapacity{Balance: 10_000, Pending: 1},
			state:      gen.ListUsageBalanceAlertStateRow{HasExpiringGrant: true},
			found:      true,
			defaultLow: 100,
			want:       true,
		},
		{
			name:       "previously low alerted always verified for re-arm check",
			cap:        AdmissionCapacity{Balance: 10_000, Pending: 1},
			state:      gen.ListUsageBalanceAlertStateRow{LowAlertedAt: &now},
			found:      true,
			defaultLow: 100,
			want:       true,
		},
		{
			name:       "previously depleted alerted always verified for re-arm check",
			cap:        AdmissionCapacity{Balance: 10_000, Pending: 1},
			state:      gen.ListUsageBalanceAlertStateRow{DepletedAlertedAt: &now},
			found:      true,
			defaultLow: 100,
			want:       true,
		},
		{
			name:       "missing wallet row defensively falls through to Stage 2",
			cap:        AdmissionCapacity{Balance: 10_000, Pending: 1},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      false,
			defaultLow: 100,
			want:       true,
		},
		{
			name:       "expired flag defensively falls through to Stage 2",
			cap:        AdmissionCapacity{Balance: 10_000, Pending: 1},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      true,
			defaultLow: 100,
			expired:    true,
			want:       true,
		},
		{
			name:       "unparseable own low amount defensively falls through to Stage 2",
			cap:        AdmissionCapacity{Balance: 10_000, Pending: 1},
			state:      gen.ListUsageBalanceAlertStateRow{OwnLowAmount: "not-a-number"},
			found:      true,
			defaultLow: 100,
			want:       true,
		},
		{
			name: "stored arrears account with negative available stays conservative",
			cap: AdmissionCapacity{
				Balance:     0,
				Pending:     50,
				BillingMode: BillingModeArrears,
				CreditLimit: 1000,
			},
			state:      gen.ListUsageBalanceAlertStateRow{},
			found:      true,
			defaultLow: 0,
			want:       true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := needsAlertVerification(tc.cap, tc.state, tc.found, tc.defaultLow, tc.expired)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestNeedsBillingVerification(t *testing.T) {
	nextBill := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	merchantThresh := int64(500)
	ownThresh := int64(200)
	ownMin := int64(300)
	cur := &models.UsageBillingCurrencyConfiguration{
		CreditLimit:          1000,
		CollectionThreshold:  &merchantThresh,
		MinimumInvoiceAmount: 100,
	}

	tests := []struct {
		name  string
		cap   AdmissionCapacity
		row   gen.BillingReceivable
		found bool
		cur   *models.UsageBillingCurrencyConfiguration
		want  bool
	}{
		{
			name:  "no currency usage billing config",
			cap:   AdmissionCapacity{Pending: 1000},
			row:   gen.BillingReceivable{UsageNextBillAt: &nextBill},
			found: true,
			cur:   nil,
			want:  false,
		},
		{
			name:  "zero pending usage",
			cap:   AdmissionCapacity{Pending: 0, OutstandingOwed: 1000},
			row:   gen.BillingReceivable{UsageNextBillAt: &nextBill, AmountDue: 1000},
			found: true,
			cur:   cur,
			want:  false,
		},
		{
			name:  "missing receivable row needs enrollment in Stage 2",
			cap:   AdmissionCapacity{Pending: 10},
			row:   gen.BillingReceivable{},
			found: false,
			cur:   cur,
			want:  true,
		},
		{
			name:  "receivable without next bill date needs enrollment in Stage 2",
			cap:   AdmissionCapacity{Pending: 10},
			row:   gen.BillingReceivable{UsageNextBillAt: nil},
			found: true,
			cur:   cur,
			want:  true,
		},
		{
			name:  "wallet covers pending usage and amount due below threshold",
			cap:   AdmissionCapacity{Balance: 500, Pending: 400},
			row:   gen.BillingReceivable{UsageNextBillAt: &nextBill, AmountDue: 100},
			found: true,
			cur:   cur,
			want:  false,
		},
		{
			name:  "uncovered pending plus amount due below threshold",
			cap:   AdmissionCapacity{Balance: 100, Pending: 400},
			row:   gen.BillingReceivable{UsageNextBillAt: &nextBill, AmountDue: 199},
			found: true,
			cur:   cur,
			want:  false,
		},
		{
			name:  "uncovered pending plus amount due reaches merchant threshold",
			cap:   AdmissionCapacity{Balance: 100, Pending: 400},
			row:   gen.BillingReceivable{UsageNextBillAt: &nextBill, AmountDue: 200},
			found: true,
			cur:   cur,
			want:  true,
		},
		{
			name:  "reaches customer threshold but below customer minimum invoice",
			cap:   AdmissionCapacity{Balance: 0, Pending: 250},
			row:   gen.BillingReceivable{UsageNextBillAt: &nextBill, UsageCollectionThreshold: &ownThresh, UsageMinimumInvoiceAmount: &ownMin},
			found: true,
			cur:   cur,
			want:  false,
		},
		{
			name:  "reaches both customer threshold and customer minimum invoice",
			cap:   AdmissionCapacity{Balance: 0, Pending: 300},
			row:   gen.BillingReceivable{UsageNextBillAt: &nextBill, UsageCollectionThreshold: &ownThresh, UsageMinimumInvoiceAmount: &ownMin},
			found: true,
			cur:   cur,
			want:  true,
		},
		{
			name:  "higher standings OutstandingOwed conservatively triggers Stage 2",
			cap:   AdmissionCapacity{Balance: 0, Pending: 100, OutstandingOwed: 400},
			row:   gen.BillingReceivable{UsageNextBillAt: &nextBill, AmountDue: 0},
			found: true,
			cur:   cur,
			want:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := needsBillingVerification(tc.cap, tc.row, tc.found, tc.cur)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestHasNonMonotonicUnposted(t *testing.T) {
	period := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	vPerUnit := uuid.New()
	vGraduated := uuid.New()
	vVolume := uuid.New()
	vDynamic := uuid.New()
	vUnknown := uuid.New()

	versions := priceVersions{
		vPerUnit: {
			card: ratingCard{Price: ratecard.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &ratecard.PerUnitPrice{UnitAmount: 100}}},
		},
		vGraduated: {
			card: ratingCard{Price: ratecard.RatePrice{Model: catalog.ModelTiered, Tiered: &ratecard.TieredPrice{Mode: catalog.TierModeGraduated}}},
		},
		vVolume: {
			card: ratingCard{Price: ratecard.RatePrice{Model: catalog.ModelTiered, Tiered: &ratecard.TieredPrice{Mode: catalog.TierModeVolume}}},
		},
		vDynamic: {
			card: ratingCard{Price: ratecard.RatePrice{Model: catalog.ModelDynamic}},
		},
	}

	t.Run("per_unit unposted stays screened", func(t *testing.T) {
		u := newCustomerUsage()
		u.total.add(period, lineKey{meter: "tokens", version: vPerUnit}, 10, 0)
		require.False(t, u.hasNonMonotonicUnposted(versions))
	})

	t.Run("graduated tiered unposted stays screened", func(t *testing.T) {
		u := newCustomerUsage()
		u.total.add(period, lineKey{meter: "tokens", version: vGraduated}, 10, 0)
		require.False(t, u.hasNonMonotonicUnposted(versions))
	})

	t.Run("volume tiered unposted forces Stage 2 exact verification", func(t *testing.T) {
		u := newCustomerUsage()
		u.total.add(period, lineKey{meter: "tokens", version: vVolume}, 12, 0)
		u.posted.add(period, lineKey{meter: "tokens", version: vVolume}, 8, 0)
		require.True(t, u.hasNonMonotonicUnposted(versions))
	})

	t.Run("volume tiered fully posted does not force Stage 2", func(t *testing.T) {
		u := newCustomerUsage()
		u.total.add(period, lineKey{meter: "tokens", version: vVolume}, 8, 0)
		u.posted.add(period, lineKey{meter: "tokens", version: vVolume}, 8, 0)
		require.False(t, u.hasNonMonotonicUnposted(versions))
	})

	t.Run("dynamic on uncharged meter stays screened", func(t *testing.T) {
		u := newCustomerUsage()
		u.total.add(period, lineKey{meter: "tokens", version: vDynamic}, 5, 500)
		require.False(t, u.hasNonMonotonicUnposted(versions))
	})

	t.Run("dynamic on charged allowance meter forces Stage 2 exact verification", func(t *testing.T) {
		u := newCustomerUsage()
		u.charged = map[string]bool{"tokens": true}
		u.total.add(period, lineKey{meter: "tokens", version: vDynamic}, 5, 500)
		require.True(t, u.hasNonMonotonicUnposted(versions))
	})

	t.Run("missing price version defensively forces Stage 2", func(t *testing.T) {
		u := newCustomerUsage()
		u.total.add(period, lineKey{meter: "tokens", version: vUnknown}, 5, 0)
		require.True(t, u.hasNonMonotonicUnposted(versions))
	})
}
