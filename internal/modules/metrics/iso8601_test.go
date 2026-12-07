package metrics

import (
	"testing"
	"time"
	_ "time/tzdata"
)

func TestISO8601RelativeRanges(t *testing.T) {
	now := time.Date(2026, 11, 24, 15, 30, 45, 0, time.UTC)
	santiago, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}

	// Parity with legacy relative windows for both last and next.
	pairs := [][2]string{
		{"1h", "PT1H"},
		{"24h", "PT24H"},
		{"7d", "P7D"},
		{"30d", "P30D"},
		{"1w", "P1W"},
		{"12w", "P12W"},
		{"1m", "P1M"},
		{"3m", "P3M"},
		{"6m", "P6M"},
		{"1y", "P1Y"},
		{"18m", "P1Y6M"},
	}
	for _, zone := range []*time.Location{time.UTC, santiago} {
		for _, pair := range pairs {
			legacy, iso := pair[0], pair[1]
			lf, lt, lok := resolveLast(legacy, now, zone)
			if !lok {
				t.Fatalf("resolveLast(%q) failed", legacy)
			}
			isf, ist, isok := resolveLast(iso, now, zone)
			if !isok {
				t.Fatalf("resolveLast(%q) failed", iso)
			}
			if !lf.Equal(isf) || !lt.Equal(ist) {
				t.Errorf("last %s vs %s in %s: [%s, %s) != [%s, %s)", legacy, iso, zone, lf, lt, isf, ist)
			}

			nf, nt, nok := resolveNext(legacy, now, zone)
			if !nok {
				t.Fatalf("resolveNext(%q) failed", legacy)
			}
			inf, intTo, inok := resolveNext(iso, now, zone)
			if !inok {
				t.Fatalf("resolveNext(%q) failed", iso)
			}
			if !nf.Equal(inf) || !nt.Equal(intTo) {
				t.Errorf("next %s vs %s in %s: [%s, %s) != [%s, %s)", legacy, iso, zone, nf, nt, inf, intTo)
			}
		}
	}

	// Sub-hour ISO 8601 time durations offset exact instants from now.
	for _, tc := range []struct {
		window string
		delta  time.Duration
	}{
		{"PT15M", 15 * time.Minute},
		{"PT30S", 30 * time.Second},
		{"PT1H30M", 90 * time.Minute},
		{"PT1H0M30S", time.Hour + 30*time.Second},
	} {
		from, to, ok := resolveLast(tc.window, now, time.UTC)
		if !ok || !from.Equal(now.Add(-tc.delta)) || !to.Equal(now) {
			t.Errorf("resolveLast(%q) = [%s, %s), ok=%v; want [%s, %s)", tc.window, from, to, ok, now.Add(-tc.delta), now)
		}
		nfrom, nto, nok := resolveNext(tc.window, now, time.UTC)
		if !nok || !nfrom.Equal(now) || !nto.Equal(now.Add(tc.delta)) {
			t.Errorf("resolveNext(%q) = [%s, %s), ok=%v; want [%s, %s)", tc.window, nfrom, nto, nok, now, now.Add(tc.delta))
		}
	}

	// DST midnight transition parity in America/Santiago.
	dstNow := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	from, to, ok := resolveLast("P3D", dstNow, santiago)
	if !ok || from.In(santiago).Format("2006-01-02 15:04") != "2026-09-04 00:00" || to.In(santiago).Format("2006-01-02 15:04") != "2026-09-07 00:00" {
		t.Errorf("last P3D on 2026-09-06 in Santiago = [%s, %s)", from.In(santiago), to.In(santiago))
	}

	// Full ValidateAt end-to-end with ISO 8601 windows.
	for _, tc := range []struct{ last, grain string }{
		{"P45D", "day"},
		{"P46D", "week"},
		{"P26W", "week"},
		{"P27W", "month"},
		{"P1Y", "month"},
		{"PT24H", "day"},
		{"PT15M", "day"},
	} {
		plan, verr := ValidateAt(&Query{Measures: []string{"rebills"}, By: []string{"time"}, Grain: "auto", Range: &QueryRange{Last: tc.last}}, now)
		if verr != nil {
			t.Fatalf("%s: %v", tc.last, verr)
		}
		if plan.Grain != tc.grain {
			t.Errorf("%s: grain %s, want %s", tc.last, plan.Grain, tc.grain)
		}
	}

	// Overflowing ISO 8601 ranges hit the year 1-9999 bound cleanly.
	for _, r := range []QueryRange{
		{Last: "P300000Y"},
		{Last: "PT9223372036854775807H"},
		{Next: "PT9223372036854775807H"},
		{Last: "P9223372036854775807Y"},
		{Next: "P9223372036854775807D"},
	} {
		_, verr := ValidateAt(&Query{Measures: []string{"cash"}, Range: &r}, now)
		if verr == nil || len(verr.Errors) != 1 || verr.Errors[0].Message != "range must fall within years 1 to 9999" {
			t.Errorf("range %+v: got %v, want years 1 to 9999 error", r, verr)
		}
	}

	// Invalid ISO 8601 strings are rejected cleanly.
	for _, bad := range []string{
		"P",
		"PT",
		"P1DT",
		"P0D",
		"P0M",
		"PT0H",
		"PT0S",
		"-P1D",
		"+P1D",
		"P-1D",
		"P1.5D",
		"PT1.5H",
		"P1M2D",
		"P1Y1D",
		"P1DT12H",
		"P0DT1H",
		"P1MT1H",
		"P1W2D",
		"p7d",
		"pt1h",
		" P7D",
		"P7D ",
		"P999999999999999999999999D",
	} {
		if _, _, ok := resolveLast(bad, now, time.UTC); ok {
			t.Errorf("resolveLast(%q) unexpectedly succeeded", bad)
		}
		if _, _, ok := resolveNext(bad, now, time.UTC); ok {
			t.Errorf("resolveNext(%q) unexpectedly succeeded", bad)
		}
		if _, verr := ValidateAt(&Query{Measures: []string{"cash"}, Range: &QueryRange{Last: bad}}, now); verr == nil {
			t.Errorf("ValidateAt(last=%q) unexpectedly succeeded", bad)
		}
	}
}
