package syntax

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseISO8601Duration(t *testing.T) {
	valid := []struct {
		in   string
		want ISO8601Duration
	}{
		{"P1Y", ISO8601Duration{Years: 1, HasDate: true}},
		{"P1M", ISO8601Duration{Months: 1, HasDate: true}},
		{"P3M", ISO8601Duration{Months: 3, HasDate: true}},
		{"P1Y6M", ISO8601Duration{Years: 1, Months: 6, HasDate: true}},
		{"P1W", ISO8601Duration{Weeks: 1, HasDate: true}},
		{"P2W", ISO8601Duration{Weeks: 2, HasDate: true}},
		{"P7D", ISO8601Duration{Days: 7, HasDate: true}},
		{"P30D", ISO8601Duration{Days: 30, HasDate: true}},
		{"P1DT12H", ISO8601Duration{Days: 1, Hours: 12, HasDate: true, HasTime: true}},
		{"PT1H", ISO8601Duration{Hours: 1, HasTime: true}},
		{"PT15M", ISO8601Duration{Minutes: 15, HasTime: true}},
		{"PT30S", ISO8601Duration{Seconds: 30, HasTime: true}},
		{"PT1H30M", ISO8601Duration{Hours: 1, Minutes: 30, HasTime: true}},
		{"PT1H0M0S", ISO8601Duration{Hours: 1, HasTime: true}},
	}
	for _, tc := range valid {
		got, err := ParseISO8601Duration(tc.in)
		require.NoError(t, err, tc.in)
		require.Equal(t, tc.want, got, tc.in)
	}

	invalid := []string{
		"",
		"P",
		"PT",
		"P1DT",
		"P0Y",
		"P0M",
		"P0W",
		"P0D",
		"PT0H",
		"PT0M",
		"PT0S",
		"P0Y0M",
		"-P1M",
		"+P1M",
		"P-1M",
		"P+1M",
		"PT-1H",
		"P1.5M",
		"PT1.5H",
		"P1,5D",
		"P1M2D",
		"P1Y1D",
		"P1MT1H",
		"P1YT1H",
		"P0M1D",
		"P1W2D",
		"P1WT1H",
		"P1D1M",
		"P1D2D",
		"PT30S1H",
		"PT1H2H",
		"PT1HT2M",
		"p1m",
		"pt1h",
		"P1m",
		"P1H",
		"PT1D",
		"1M",
		" P1M",
		"P1M ",
		"P999999999999999999999999D",
	}
	for _, bad := range invalid {
		_, err := ParseISO8601Duration(bad)
		require.Error(t, err, bad)
	}
}

func TestParseIntervalISO8601AndLegacy(t *testing.T) {
	cases := []struct {
		in      string
		want    Interval
		canon   string
		hours   int
		months  int
		hourErr bool
		billErr bool
	}{
		{"P1M", Interval{Months: 1}, "1 month", 0, 1, true, false},
		{"P3M", Interval{Months: 3}, "3 months", 0, 3, true, false},
		{"P1Y", Interval{Months: 12}, "12 months", 0, 12, true, false},
		{"P1Y6M", Interval{Months: 18}, "18 months", 0, 18, true, false},
		{"P1W", Interval{Seconds: 7 * 24 * 3600}, "1 week", 168, 0, false, false},
		{"P7D", Interval{Seconds: 7 * 24 * 3600}, "1 week", 168, 0, false, false},
		{"P30D", Interval{Seconds: 30 * 24 * 3600}, "30 days", 720, 0, false, false},
		{"P1DT12H", Interval{Seconds: 36 * 3600}, "36 hours", 36, 0, false, false},
		{"PT1H", Interval{Seconds: 3600}, "1 hour", 1, 0, false, false},
		{"PT120M", Interval{Seconds: 7200}, "2 hours", 2, 0, false, false},
		{"PT3600S", Interval{Seconds: 3600}, "1 hour", 1, 0, false, false},
		{"PT60S", Interval{Seconds: 60}, "1 minute", 0, 0, true, true},
		{"PT120S", Interval{Seconds: 120}, "2 minutes", 0, 0, true, true},
		{"PT15M", Interval{Seconds: 900}, "15 minutes", 0, 0, true, true},
		{"PT1H30M", Interval{Seconds: 5400}, "90 minutes", 0, 0, true, true},
		{"1 month", Interval{Months: 1}, "1 month", 0, 1, true, false},
		{"30 days", Interval{Seconds: 30 * 24 * 3600}, "30 days", 720, 0, false, false},
	}
	for _, tc := range cases {
		got, err := ParseInterval(tc.in)
		require.NoError(t, err, tc.in)
		require.Equal(t, tc.want, got, tc.in)
		require.Equal(t, tc.canon, got.String(), tc.in)

		// Canonical rendering round-trips back to the exact same Interval.
		back, err := ParseInterval(got.String())
		require.NoError(t, err, tc.in)
		require.Equal(t, got, back, tc.in)

		h, err := ParseDurationHours(tc.in)
		if tc.hourErr {
			require.Error(t, err, "ParseDurationHours(%q)", tc.in)
		} else {
			require.NoError(t, err, "ParseDurationHours(%q)", tc.in)
			require.Equal(t, tc.hours, h, tc.in)
		}

		bh, bm, err := ParseBillingInterval(tc.in)
		if tc.billErr {
			require.Error(t, err, "ParseBillingInterval(%q)", tc.in)
		} else {
			require.NoError(t, err, "ParseBillingInterval(%q)", tc.in)
			require.Equal(t, tc.hours, bh, tc.in)
			require.Equal(t, tc.months, bm, tc.in)
		}
	}

	for _, bad := range []string{
		"P", "PT", "P0D", "P0M", "PT0S", "-P1M", "P-1D", "P1.5M", "PT1.5H",
		"P1M2D", "P1Y1D", "P1MT1H", "P1W2D", "P101Y", "P1201M", "P999999999D",
		"PT30S", "PT90S", "PT1M30S", "30 seconds", "1 second",
		"p1m", "pt1h", "1m", "24h", "0 seconds", "-5 seconds",
	} {
		_, err := ParseInterval(bad)
		require.Error(t, err, bad)
	}
}
