package configdocument

import (
	"reflect"
	"testing"
)

func TestNearMiss(t *testing.T) {
	known := []string{"disabled", "takes_new_payments", "publishable_key", "display_name", "url"}
	for key, want := range map[string]string{
		"disabel":           "disabled",
		"takes_new_payment": "takes_new_payments",
		"publishable_kye":   "publishable_key",
		"Display-Name":      "display_name",
		"urls":              "url",
		"monthly_floor":     "",
		"legacy_note":       "",
		"display_name":      "",
	} {
		if got := NearMiss(key, known); got != want {
			t.Errorf("NearMiss(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestAGuardedObjectEmptiedByADropRefuses(t *testing.T) {
	type match struct {
		Currency string `json:"currency"`
	}
	type rule struct {
		Match  match    `json:"match"`
		Prefer []string `json:"prefer"`
	}
	type doc struct {
		Rules []rule `json:"rules"`
	}
	w := Walker{Tag: "json", Guarded: []reflect.Type{reflect.TypeFor[match]()}}
	tree := map[string]any{"rules": []any{
		map[string]any{"match": map[string]any{"region": "eu"}, "prefer": []any{"a"}},
		map[string]any{"match": map[string]any{"currency": "USD", "region": "eu"}, "prefer": []any{"b"}},
	}}
	got := w.Strip(tree, reflect.TypeFor[doc]())
	want := []Ignored{{Path: "rules[0].match.region", Empties: "rules[0].match"}, {Path: "rules[1].match.region"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Strip = %+v, want %+v", got, want)
	}
	if Refusal(got) == nil || len(Stale(got)) != 1 {
		t.Fatalf("refusal %v, stale %+v", Refusal(got), Stale(got))
	}
}
