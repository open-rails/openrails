package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestWriteBalanceAudit(t *testing.T) {
	for _, drifted := range []int{0, 1} {
		var out bytes.Buffer
		err := writeBalanceAudit(&out, "json", []balanceAuditResult{{MerchantSlug: "shop"}}, drifted)
		if (err != nil) != (drifted > 0) {
			t.Fatalf("drifted %d: unexpected error %v", drifted, err)
		}
		var report struct {
			Merchants []balanceAuditResult `json:"merchants"`
			Unhealthy int                  `json:"unhealthy"`
		}
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("decode report %q: %v", out.String(), err)
		}
		if len(report.Merchants) != 1 || report.Merchants[0].MerchantSlug != "shop" || report.Unhealthy != drifted {
			t.Fatalf("unexpected report %q", out.String())
		}
	}

	var out bytes.Buffer
	if err := writeBalanceAudit(&out, "table", []balanceAuditResult{{MerchantSlug: "shop"}}, 0); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Balance integrity OK across 1 merchant(s).") {
		t.Fatalf("table lost its summary: %q", out.String())
	}
}
