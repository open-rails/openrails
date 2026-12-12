package intents

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestValidateRebillPreparation_MonthAndDayCadences(t *testing.T) {
	base := func(start, end time.Time, months *int) subscriptions.ManualRebillPayload {
		return subscriptions.ManualRebillPayload{
			Rail:               "nmi",
			RailSubscriptionID: "rsub-1",
			Instrument:         payments.FrozenInstrument{RailCustomerRef: "vault-1"},
			Renewal: subscriptions.RenewalTerms{
				Currency:                "USD",
				PeriodStart:             start,
				PeriodEnd:               end,
				RecurringIntervalMonths: months,
			},
		}
	}

	t.Run("monthly_nmi_plan_accepted", func(t *testing.T) {
		m := 1
		p := base(
			time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
			&m,
		)
		facts := RebillPreparation{
			SubscriptionID:  "rsub-1",
			CustomerVaultID: "vault-1",
			Amount:          "23.00",
			NextBillingDate: "2026-11-15",
			Plan: RebillPlanSnapshot{
				ID:             "plan-monthly-23",
				PlanAmount:     "23.00",
				PlanPayments:   "0",
				DayFrequency:   "",
				MonthFrequency: "1",
				DayOfMonth:     "15",
			},
		}
		require.NoError(t, ValidateRebillPreparation(p, facts))
	})

	t.Run("annual_nmi_plan_accepted", func(t *testing.T) {
		m := 12
		p := base(
			time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC),
			time.Date(2027, 10, 20, 0, 0, 0, 0, time.UTC),
			&m,
		)
		facts := RebillPreparation{
			SubscriptionID:  "rsub-1",
			CustomerVaultID: "vault-1",
			Amount:          "199.00",
			NextBillingDate: "2027-10-20",
			Plan: RebillPlanSnapshot{
				ID:             "plan-annual-199",
				PlanAmount:     "199.00",
				PlanPayments:   "0",
				DayFrequency:   "0",
				MonthFrequency: "12",
				DayOfMonth:     "20",
			},
		}
		require.NoError(t, ValidateRebillPreparation(p, facts))
	})

	t.Run("month_mismatch_rejected", func(t *testing.T) {
		m := 12
		p := base(
			time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC),
			time.Date(2027, 10, 20, 0, 0, 0, 0, time.UTC),
			&m,
		)
		facts := RebillPreparation{
			SubscriptionID:  "rsub-1",
			CustomerVaultID: "vault-1",
			Amount:          "199.00",
			NextBillingDate: "2027-10-20",
			Plan: RebillPlanSnapshot{
				ID:             "plan-monthly-23",
				PlanAmount:     "199.00",
				PlanPayments:   "0",
				MonthFrequency: "1",
			},
		}
		require.Error(t, ValidateRebillPreparation(p, facts))
	})

	t.Run("fixed_day_nmi_plan_accepted_and_rejects_month_plan", func(t *testing.T) {
		p := base(
			time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC),
			nil,
		)
		facts := RebillPreparation{
			SubscriptionID:  "rsub-1",
			CustomerVaultID: "vault-1",
			Amount:          "10.00",
			NextBillingDate: "2026-10-31",
			Plan: RebillPlanSnapshot{
				ID:           "plan-30d",
				PlanAmount:   "10.00",
				PlanPayments: "0",
				DayFrequency: "30",
			},
		}
		require.NoError(t, ValidateRebillPreparation(p, facts))

		facts.Plan.MonthFrequency = "1"
		require.Error(t, ValidateRebillPreparation(p, facts))
	})
}
