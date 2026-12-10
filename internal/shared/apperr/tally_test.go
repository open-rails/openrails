package apperr

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestTallyBoundsItsError(t *testing.T) {
	timeout := errors.New("read timeout")
	tally := NewTally("subscriptions")
	for i := range 1000 {
		tally.Add(fmt.Sprintf("sub_%d", i), fmt.Errorf("nmi schedule read: %w", timeout))
	}
	for i := range 8 {
		tally.Add(fmt.Sprintf("odd_%d", i), fmt.Errorf("record: cause %d (*jsonrpc.RPCError)(0x2b8828c4bdd0)({\n Code: 429\n})", i))
	}
	err := tally.Err()
	text := err.Error()
	if !strings.HasPrefix(text, "1008 subscriptions failed: 1000 × nmi schedule read: read timeout (e.g. sub_0); 1 × record: cause 0 (*jsonrpc.RPCError)(0x…)({ Code: 429 }) (e.g. odd_0)") {
		t.Fatal(text)
	}
	if !strings.HasSuffix(text, "; and 4 more causes") || len(text) > 2000 {
		t.Fatal(text)
	}
	if !errors.Is(err, timeout) {
		t.Fatal("a cause is still matched")
	}
	if NewTally("rows").Err() != nil {
		t.Fatal("no failure is no error")
	}
}
