package catalog

import (
	"math"
	"testing"
)

func TestFormatDecimal(t *testing.T) {
	tests := []struct {
		native int64
		scale  int
		want   Decimal
	}{
		{0, 0, "0"},
		{0, 6, "0"},
		{0, 9, "0"},
		{1, 0, "1"},
		{-1, 0, "-1"},
		{100, 0, "100"},
		{-100, 0, "-100"},
		{9_990_000, 6, "9.99"},
		{10_000_000, 6, "10"},
		{100, 6, "0.0001"},
		{1, 6, "0.000001"},
		{-1, 6, "-0.000001"},
		{-5_500_000, 6, "-5.5"},
		{250_000, 6, "0.25"},
		{5_000_000, 4, "500"},
		{1, 4, "0.0001"},
		{1_500_000_000, 9, "1.5"},
		{1, 9, "0.000000001"},
		{-1, 9, "-0.000000001"},
		{math.MaxInt64, 0, "9223372036854775807"},
		{math.MinInt64, 0, "-9223372036854775808"},
		{math.MaxInt64, 2, "92233720368547758.07"},
		{math.MinInt64, 2, "-92233720368547758.08"},
		{math.MaxInt64, 4, "922337203685477.5807"},
		{math.MinInt64, 4, "-922337203685477.5808"},
		{math.MaxInt64, 6, "9223372036854.775807"},
		{math.MinInt64, 6, "-9223372036854.775808"},
		{math.MaxInt64, 9, "9223372036.854775807"},
		{math.MinInt64, 9, "-9223372036.854775808"},
	}
	for _, tc := range tests {
		got := FormatDecimal(tc.native, tc.scale)
		if got != tc.want {
			t.Errorf("FormatDecimal(%d, %d) = %q, want %q", tc.native, tc.scale, got, tc.want)
		}
		back, err := got.ParseInt64(tc.scale)
		if err != nil || back != tc.native {
			t.Errorf("Decimal(%q).ParseInt64(%d) = %d, %v; want %d", got, tc.scale, back, err, tc.native)
		}
	}
}

func TestDecimalRoundTripScales(t *testing.T) {
	values := []int64{
		math.MinInt64,
		math.MinInt64 + 1,
		-1_000_000_001,
		-1_000_000,
		-10,
		-1,
		0,
		1,
		10,
		250_000,
		1_000_000,
		9_990_000,
		math.MaxInt64 - 1,
		math.MaxInt64,
	}
	for scale := 0; scale <= 9; scale++ {
		for _, v := range values {
			d := FormatDecimal(v, scale)
			if !d.Valid() {
				t.Fatalf("FormatDecimal(%d, %d) = %q is not Valid()", v, scale, d)
			}
			got, err := d.ParseInt64(scale)
			if err != nil || got != v {
				t.Fatalf("roundtrip (%d, scale=%d) -> %q -> (%d, %v)", v, scale, d, got, err)
			}
		}
	}
}

func TestDecimalParseInt64(t *testing.T) {
	valid := []struct {
		in    Decimal
		scale int
		want  int64
	}{
		{"0", 0, 0},
		{"-0", 0, 0},
		{"0.00", 0, 0},
		{"-0.000000", 6, 0},
		{"0000", 6, 0},
		{"0000.000000000", 6, 0},
		{"100.00", 0, 100},
		{"-100.000", 0, -100},
		{"9.99", 6, 9_990_000},
		{"9.9900000000", 6, 9_990_000},
		{"-5.50000000", 6, -5_500_000},
		{"00012.3400", 2, 1234},
		{"9223372036854.775807", 6, math.MaxInt64},
		{"-9223372036854.775808", 6, math.MinInt64},
		{"9223372036854.7758070000", 6, math.MaxInt64},
		{"-9223372036854.7758080000", 6, math.MinInt64},
		{"0.000000001", 9, 1},
		{"-0.000000001", 9, -1},
	}
	for _, tc := range valid {
		got, err := tc.in.ParseInt64(tc.scale)
		if err != nil || got != tc.want {
			t.Errorf("Decimal(%q).ParseInt64(%d) = %d, %v; want %d", tc.in, tc.scale, got, err, tc.want)
		}
	}

	invalid := []struct {
		in    Decimal
		scale int
	}{
		{"", 6},
		{" ", 6},
		{" 1", 6},
		{"1 ", 6},
		{"+1", 6},
		{"+0", 6},
		{".5", 6},
		{"5.", 6},
		{"-", 6},
		{"-.", 6},
		{"-.5", 6},
		{"-5.", 6},
		{"--1", 6},
		{"1.2.3", 6},
		{"1e3", 6},
		{"1E3", 6},
		{"1e-3", 6},
		{"1,000", 6},
		{"1_000", 6},
		{"NaN", 6},
		{"Inf", 6},
		{"abc", 6},
		{"100.5", 0},
		{"0.1", 0},
		{"9.9900001", 6},
		{"-0.0000001", 6},
		{"0.0000000001", 9},
		{"9223372036854.775808", 6},
		{"-9223372036854.775809", 6},
		{"9223372036854775808", 0},
		{"-9223372036854775809", 0},
		{"99999999999999999999", 0},
		{"1", -1},
	}
	for _, tc := range invalid {
		if got, err := tc.in.ParseInt64(tc.scale); err == nil {
			t.Errorf("Decimal(%q).ParseInt64(%d) = %d, want error", tc.in, tc.scale, got)
		}
	}
}

func TestDecimalMethods(t *testing.T) {
	if got := FormatQuantity(250_000); got != "0.25" {
		t.Fatalf("FormatQuantity(250000) = %q, want 0.25", got)
	}
	if got, err := Decimal("0.25").ParseQuantity(); err != nil || got != 250_000 {
		t.Fatalf("Decimal(0.25).ParseQuantity() = %d, %v", got, err)
	}
	if got, err := Decimal("-1.5").ParseQuantity(); err != nil || got != -1_500_000 {
		t.Fatalf("Decimal(-1.5).ParseQuantity() = %d, %v", got, err)
	}

	cases := []struct {
		d      Decimal
		valid  bool
		isZero bool
		sign   int
	}{
		{"", false, false, 0},
		{"abc", false, false, 0},
		{"+1", false, false, 0},
		{".5", false, false, 0},
		{"5.", false, false, 0},
		{"0", true, true, 0},
		{"-0", true, true, 0},
		{"0.000", true, true, 0},
		{"-0.000", true, true, 0},
		{"0.0001", true, false, 1},
		{"10", true, false, 1},
		{"-0.0001", true, false, -1},
		{"-10", true, false, -1},
	}
	for _, tc := range cases {
		if got := tc.d.Valid(); got != tc.valid {
			t.Errorf("Decimal(%q).Valid() = %v, want %v", tc.d, got, tc.valid)
		}
		if got := tc.d.IsZero(); got != tc.isZero {
			t.Errorf("Decimal(%q).IsZero() = %v, want %v", tc.d, got, tc.isZero)
		}
		if got := tc.d.Sign(); got != tc.sign {
			t.Errorf("Decimal(%q).Sign() = %d, want %d", tc.d, got, tc.sign)
		}
		if got := tc.d.String(); got != string(tc.d) {
			t.Errorf("Decimal(%q).String() = %q", tc.d, got)
		}
	}
}
