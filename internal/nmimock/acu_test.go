package nmimock

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// shape is every key path of a JSON document; an array's elements share one.
func shape(t *testing.T, raw []byte) []string {
	t.Helper()
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				out = append(out, prefix+"."+k)
				walk(prefix+"."+k, child)
			}
		case []any:
			for _, child := range x {
				walk(prefix+"[]", child)
			}
		}
	}
	walk("", doc)
	slices.Sort(out)
	return slices.Compact(out)
}

// The updater's summaries carry NMI's documented shape (testdata holds
// docs.nmi.com's samples), and a run changes the gateway as NMI's does.
func TestAccountUpdaterSummaries(t *testing.T) {
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		result  ACUResult
		fixture string
	}{
		{ACUUpdated, "acu_automaticallyupdated.json"},
		{ACUClosedAccount, "acu_closedaccount.json"},
		{ACUContactCustomer, "acu_contactcustomer.json"},
	} {
		m := NewUnstarted(Options{Clock: func() time.Time { return now }})
		reissued, expiring := m.AddVault(Card{Brand: "visa", Last4: "4242"}), m.AddVault(Card{Brand: "visa", Last4: "1111"})
		byNumber := m.AddSchedule(Schedule{Vault: m.AddVault(Card{Brand: "visa", Last4: "5100"}), Amount: "10.00", NextBilling: now})
		byExpiry := m.AddSchedule(Schedule{Vault: m.AddVault(Card{Brand: "visa", Last4: "0002"}), Amount: "10.00", NextBilling: now})
		got := m.RunAccountUpdater("123456", "event", tc.result,
			ACUCard{Vault: reissued, Last4: "1881", Exp: "0931"}, ACUCard{Vault: expiring, Exp: "0931"},
			ACUCard{Schedule: byNumber, Last4: "1882"}, ACUCard{Schedule: byExpiry, Exp: "0931"})
		want, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
		if err != nil {
			t.Fatal(err)
		}
		if g, w := shape(t, got), shape(t, want); !slices.Equal(g, w) {
			t.Errorf("%s: shape\n%v\nwant NMI's\n%v", tc.result, g, w)
		}
		if tc.result == ACUUpdated {
			if c := m.Vault(reissued).Card; c.Last4 != "1881" || c.Exp != "0931" {
				t.Errorf("updated card: %+v", c)
			}
			if m.Schedule(byNumber).Paused {
				t.Error("an update pauses nothing")
			}
			continue
		}
		if !m.Schedule(byNumber).Paused || !m.Schedule(byExpiry).Paused {
			t.Errorf("%s pauses the schedules it names", tc.result)
		}
	}
}
