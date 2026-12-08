package subscriptions

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestRenewalReminderPolicy(t *testing.T) {
	on, off := true, false
	days14, days45 := 14, 45
	kind := string(models.NotificationSubscriptionRenewalUpcoming)

	cases := []struct {
		name        string
		settings    billing.MessageSettings
		wantAnnual  time.Duration
		wantGeneral time.Duration
	}{
		{
			name:        "default enables annual only at 30 days",
			settings:    billing.MessageSettings{},
			wantAnnual:  30 * 24 * time.Hour,
			wantGeneral: 0,
		},
		{
			name: "explicitly disabled turns off all renewal reminders",
			settings: billing.MessageSettings{Events: map[string]billing.MessageEventSettings{
				kind: {Enabled: &off},
			}},
			wantAnnual:  0,
			wantGeneral: 0,
		},
		{
			name: "enabled without lead days uses 30d annual and 7d general",
			settings: billing.MessageSettings{Events: map[string]billing.MessageEventSettings{
				kind: {Enabled: &on},
			}},
			wantAnnual:  30 * 24 * time.Hour,
			wantGeneral: 7 * 24 * time.Hour,
		},
		{
			name: "enabled with lead days applies configured lead to both",
			settings: billing.MessageSettings{Events: map[string]billing.MessageEventSettings{
				kind: {Enabled: &on, LeadDays: &days14},
			}},
			wantAnnual:  14 * 24 * time.Hour,
			wantGeneral: 14 * 24 * time.Hour,
		},
		{
			name: "lead days without enabled customizes annual only",
			settings: billing.MessageSettings{Events: map[string]billing.MessageEventSettings{
				kind: {LeadDays: &days45},
			}},
			wantAnnual:  45 * 24 * time.Hour,
			wantGeneral: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			annual, general := RenewalReminderPolicy(tc.settings)
			if annual != tc.wantAnnual || general != tc.wantGeneral {
				t.Fatalf("got (%v, %v), want (%v, %v)", annual, general, tc.wantAnnual, tc.wantGeneral)
			}
		})
	}
}

func TestIsAnnualRenewalCadence(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	endYear := start.AddDate(1, 0, 0)
	endMonth := start.AddDate(0, 1, 0)

	if !IsAnnualRenewalCadence(intPtr(12), nil, nil, nil) {
		t.Error("12 calendar months is annual")
	}
	if !IsAnnualRenewalCadence(intPtr(24), nil, nil, nil) {
		t.Error("24 calendar months is annual+")
	}
	if IsAnnualRenewalCadence(intPtr(6), nil, nil, nil) {
		t.Error("6 calendar months is not annual")
	}
	if !IsAnnualRenewalCadence(nil, intPtr(365*24), nil, nil) {
		t.Error("365 days is annual")
	}
	if IsAnnualRenewalCadence(nil, intPtr(30*24), nil, nil) {
		t.Error("30 days is not annual")
	}
	if !IsAnnualRenewalCadence(nil, nil, &start, &endYear) {
		t.Error("365-day observed period falls back to annual")
	}
	if IsAnnualRenewalCadence(nil, nil, &start, &endMonth) {
		t.Error("1-month observed period is not annual")
	}
}

func TestRenewalReminderNoticeIDStablePerPeriod(t *testing.T) {
	subID := uuid.MustParse("019a0000-0000-7000-8000-000000000010")
	p1 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	p2 := time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)

	id1a := RenewalReminderNoticeID(subID, p1)
	id1b := RenewalReminderNoticeID(subID, p1.In(time.FixedZone("MST", -7*3600)))
	id2 := RenewalReminderNoticeID(subID, p2)

	if id1a != id1b {
		t.Fatalf("same period in different timezones must produce identical ID: %s vs %s", id1a, id1b)
	}
	if id1a == id2 {
		t.Fatalf("distinct periods must produce distinct IDs: %s", id1a)
	}
}
