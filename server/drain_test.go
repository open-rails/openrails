package server

import (
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"
)

func TestEffectiveDrainDelay(t *testing.T) {
	if got := effectiveDrainDelay(true); got != 0 {
		t.Fatalf("effectiveDrainDelay(true) = %v, want 0", got)
	}
	if got := effectiveDrainDelay(false); got != 5*time.Second {
		t.Fatalf("effectiveDrainDelay(false) = %v, want 5s", got)
	}
}

func TestDrainZeroReturnsImmediately(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	unreadyCalled := false
	served := make(chan error)
	hs := &http.Server{}

	start := time.Now()
	err := drain(logger, func() { unreadyCalled = true }, 0, served, hs)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("drain(..., 0, ...) = %v, want nil", err)
	}
	if unreadyCalled {
		t.Fatal("drain(..., 0, ...) called unready, want skipped")
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("drain(..., 0, ...) took %v, want immediate return", elapsed)
	}
}
