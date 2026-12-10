package logx

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

func TestRedact(t *testing.T) {
	for in, want := range map[string]string{
		"card 4111 1111 1111 1111 declined":               "card [card] declined",
		"pan=4111111111111111&cvv=867":                    "pan=[card]&cvv=[redacted]",
		`{"cvc":"867","card_number":"5555555555554444"}`:  `{"cvc":"[redacted]","card_number":"[redacted]"}`,
		"invoice 20251123000001 for 29970000 micros":      "invoice 20251123000001 for 29970000 micros",
		"stripe key sk_test_critical refused":             "stripe key [redacted] refused",
		"Authorization: Bearer eyJhbGciOi.x.y":            "Authorization: [redacted]",
		"dial postgres://billing:hunter2@db:5432/x":       "dial postgres://[redacted]@db:5432/x",
		"security_key=abc123 gateway refused":             "security_key=[redacted] gateway refused",
		"whsec_critical_fixture did not verify":           "[redacted] did not verify",
		"whsec_aB3+cD4/eF5= did not verify":               "[redacted] did not verify",
		"mywhsec_value and campus_plan stayed intact":     "mywhsec_value and campus_plan stayed intact",
		"access_level process_id success_code intact":     "access_level process_id success_code intact",
		"pay url pus_AbCdEf0123_-99 leaked":               "pay url [redacted] leaked",
		"session csess_AbCdEf0123_-99 leaked":             "session [redacted] leaked",
		"bt key key_prod_abc123_XYZ rejected":             "bt key [redacted] rejected",
		"bt test key_test_abc123-XYZ rejected":            "bt test [redacted] rejected",
		"vault batch hvb.AAAAAQJ1234_-x expired":          "vault batch [redacted] expired",
		"GET https://x.test/v1?signature=abc&id=7 failed": "GET https://x.test/v1?signature=REDACTED&id=7 failed",
	} {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
	if !Err(nil).Equal(slog.Attr{}) {
		t.Error("Err(nil) adds an attribute")
	}
	for _, word := range []string{"access_level", "process_id", "success_code", "campus_plan"} {
		if ContainsSecretKey(word) {
			t.Errorf("ContainsSecretKey(%q) = true, want false", word)
		}
	}
	if !ContainsSecretKey("Bearer csess_abc123_-XYZ") {
		t.Error("ContainsSecretKey missed csess_ token")
	}
}

func TestWith(t *testing.T) {
	var out bytes.Buffer
	l := New(slog.New(slog.NewTextHandler(&out, nil)))
	if New(l) != l {
		t.Error("New wraps twice")
	}
	ctx := With(With(context.Background(), "request_id", "a", "route", "/v1/x"), "request_id", "b")
	l.With("svc", "s").InfoContext(ctx, "hello", Err(errors.New("pan 4111111111111111")), "route", "/v1/y")
	line := out.String()
	for _, want := range []string{"svc=s", "request_id=b", "route=/v1/y", `error="pan [card]"`} {
		if !strings.Contains(line, want) {
			t.Errorf("%q lacks %s", line, want)
		}
	}
	if strings.Contains(line, "request_id=a") || strings.Contains(line, "route=/v1/x") {
		t.Errorf("%q kept a replaced attribute", line)
	}
}

type leaf struct{ Log *slog.Logger }

type tree struct {
	Leaf   *leaf
	Leaves []leaf
	ByName map[string]any
	self   *tree
}

func TestUnset(t *testing.T) {
	root := &tree{Leaf: &leaf{Log: slog.Default()}, Leaves: []leaf{{Log: nil}}, ByName: map[string]any{"x": &leaf{Log: nil}}}
	root.self = root
	got := Unset(root)
	if len(got) != 2 {
		t.Fatalf("Unset = %v, want the slice's and the map's leaf", got)
	}
	root.Leaves[0].Log, root.ByName["x"] = slog.Default(), &leaf{Log: slog.Default()}
	if got := Unset(root); len(got) != 0 {
		t.Fatalf("Unset = %v, want none", got)
	}
}

func TestStatesBoundedLRU(t *testing.T) {
	var s States
	if !s.Changed("hot", "a") {
		t.Fatal("first Changed for unseen key returned false")
	}
	if s.Changed("hot", "a") {
		t.Fatal("repeated Changed with same state returned true")
	}
	if !s.Changed("hot", "b") {
		t.Fatal("Changed with different state returned false")
	}

	// Insert well beyond maxStates while touching "hot" periodically; the map
	// must never exceed maxStates and the hot key must stay resident.
	for i := range maxStates * 2 {
		if i%(maxStates/2) == 0 {
			if s.Changed("hot", "b") {
				t.Fatalf("hot steady-state key was prematurely evicted at i=%d", i)
			}
		}
		s.Changed(i, "seen")
	}
	s.mu.Lock()
	gotLen := len(s.m)
	gotOrder := s.order.Len()
	s.mu.Unlock()
	if gotLen > maxStates || gotOrder > maxStates || gotLen != gotOrder {
		t.Fatalf("States exceeded bound: map=%d list=%d max=%d", gotLen, gotOrder, maxStates)
	}
	if s.Changed("hot", "b") {
		t.Fatal("hot key should still be retained after LRU eviction")
	}
	if !s.Clear("hot") || s.Clear("hot") {
		t.Fatal("Clear should report true once and false thereafter")
	}

	// Concurrent safety under -race.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				key := id*1000 + i
				s.Changed(key, "s1")
				s.Changed(key, "s2")
				if i%3 == 0 {
					s.Clear(key)
				}
			}
		}(g)
	}
	wg.Wait()
	s.mu.Lock()
	if len(s.m) > maxStates || s.order.Len() != len(s.m) {
		t.Fatalf("after concurrent writes: map=%d list=%d max=%d", len(s.m), s.order.Len(), maxStates)
	}
	s.mu.Unlock()
}
