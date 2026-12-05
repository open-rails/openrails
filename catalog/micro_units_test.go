package catalog

import "testing"

func TestParseQuantity(t *testing.T) {
	for text, want := range map[string]int64{
		"0": 0, "-0": 0, "0.25": 250_000, "1": 1_000_000, " 2.123456 ": 2_123_456, "3.5000000": 3_500_000, "1e3": 1_000_000_000,
		"2.5E-1": 250_000, "1e-6": 1, "100e-8": 1, "9223372036854.775807": maxQuantity, "9007199254.740992": 1 << 53,
	} {
		if got, err := ParseQuantity(text); err != nil || got != want {
			t.Errorf("ParseQuantity(%q) = %d, %v; want %d", text, got, err, want)
		}
	}
	for _, text := range []string{"", ".5", "5.", "0x10", "1/2", "NaN", "Inf", "1e", "1e+-2", "--1", "+1", "1.0000001", "1e-7", "-0.5", "9223372036854.775808", "1e13", "1e99999999"} {
		if got, err := ParseQuantity(text); err == nil {
			t.Errorf("ParseQuantity(%q) = %d, want an error", text, got)
		}
	}
}

func TestFormatQuantity(t *testing.T) {
	for micro, want := range map[int64]Decimal{0: "0", 1: "0.000001", 250_000: "0.25", 1_000_000: "1", 2_123_456: "2.123456", -1_500_000: "-1.5", maxQuantity: "9223372036854.775807"} {
		if got := FormatQuantity(micro); got != want {
			t.Errorf("FormatQuantity(%d) = %q, want %q", micro, got, want)
		}
		if micro >= 0 {
			if back, err := ParseQuantity(string(FormatQuantity(micro))); err != nil || back != micro {
				t.Errorf("ParseQuantity(FormatQuantity(%d)) = %d, %v", micro, back, err)
			}
		}
	}
}
