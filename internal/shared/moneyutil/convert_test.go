package moneyutil

import (
	"math"
	"testing"
)

func TestConvertAtRate(t *testing.T) {
	tests := []struct {
		name    string
		from    string
		to      string
		amount  int64
		rate    float64
		want    int64
		wantErr bool
	}{
		{name: "same currency", from: "usd", to: "USD", amount: 12345, rate: 0, want: 12345},
		{name: "zero amount", from: "EUR", to: "USD", amount: 0, rate: 1.08, want: 0},
		{name: "exact decimal no phantom ceil", from: "EUR", to: "USD", amount: 10_000_000, rate: 1.08, want: 10_800_000},
		{name: "fractional rounds up", from: "EUR", to: "USD", amount: 1, rate: 1.08, want: 2},
		{name: "scale shift USD to JPY", from: "USD", to: "JPY", amount: 1_000_000, rate: 150, want: 1_500_000},
		{name: "scale shift JPY to USD", from: "JPY", to: "USD", amount: 1_500_000, rate: 0.0067, want: 1_005_000},
		{name: "negative amount", from: "EUR", to: "USD", amount: -1, rate: 1.08, wantErr: true},
		{name: "unknown from", from: "ZZZ", to: "USD", amount: 100, rate: 1.0, wantErr: true},
		{name: "unknown to", from: "USD", to: "ZZZ", amount: 100, rate: 1.0, wantErr: true},
		{name: "zero rate", from: "EUR", to: "USD", amount: 100, rate: 0, wantErr: true},
		{name: "negative rate", from: "EUR", to: "USD", amount: 100, rate: -1.2, wantErr: true},
		{name: "NaN rate", from: "EUR", to: "USD", amount: 100, rate: math.NaN(), wantErr: true},
		{name: "Inf rate", from: "EUR", to: "USD", amount: 100, rate: math.Inf(1), wantErr: true},
		{name: "overflow", from: "EUR", to: "USD", amount: math.MaxInt64, rate: 2.0, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ConvertAtRate(tc.from, tc.to, tc.amount, tc.rate)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ConvertAtRate(%q, %q, %d, %v) = %d, want error", tc.from, tc.to, tc.amount, tc.rate, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ConvertAtRate(%q, %q, %d, %v) unexpected error: %v", tc.from, tc.to, tc.amount, tc.rate, err)
			}
			if got != tc.want {
				t.Fatalf("ConvertAtRate(%q, %q, %d, %v) = %d, want %d", tc.from, tc.to, tc.amount, tc.rate, got, tc.want)
			}
		})
	}
}
