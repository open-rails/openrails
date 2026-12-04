package solana

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A watch ends only after a read past its end succeeded and paged through
// every signature; a subscribe is watched until one landed at its deadline is
// final.
func TestWatchStepEndsOnlyAfterACompleteReadPastItsEnd(t *testing.T) {
	created := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	deadline := created.Add(15 * time.Minute)
	purchase := Watch{ID: uuid.New(), Kind: ReferencePurchase, CreatedAt: created, ExpiresAt: deadline, EndsAt: deadline}
	subscribe := Watch{ID: uuid.New(), Kind: ReferenceSubscribe, CreatedAt: created, ExpiresAt: deadline, EndsAt: deadline.Add(subscribeFinality)}
	past := deadline.Add(time.Minute)

	if _, end := watchStep(purchase, past, errors.New("rpc timeout")); end {
		t.Fatal("a failed read past the end ended the watch")
	}
	paging := purchase
	paging.ScanStack = []string{"cursor"}
	if next, end := watchStep(paging, past, nil); end || next != pendingRecheck {
		t.Fatalf("a read past the end with pages left: next %s, end %v", next, end)
	}
	if _, end := watchStep(purchase, past, nil); !end {
		t.Fatal("a complete read past the end kept the watch")
	}
	if next, end := watchStep(subscribe, deadline.Add(30*time.Second), nil); end || next > 30*time.Second {
		t.Fatalf("a subscribe awaiting finality past its deadline: next %s, end %v", next, end)
	}
	if _, end := watchStep(subscribe, subscribe.EndsAt, nil); !end {
		t.Fatal("a subscribe past its finality window kept the watch")
	}
	paid := subscribe
	paid.Signature = "paid"
	if _, end := watchStep(paid, created.Add(time.Minute), errors.New("rpc timeout")); !end {
		t.Fatal("a paid subscribe kept its watch")
	}
}
