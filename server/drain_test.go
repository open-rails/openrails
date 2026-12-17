package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/open-rails/openrails/server/internal/lifecycle"
)

func TestEffectiveDrainDelay(t *testing.T) {
	if got := effectiveDrainDelay(true); got != 0 {
		t.Fatalf("effectiveDrainDelay(true) = %v, want 0", got)
	}
	if got := effectiveDrainDelay(false); got != 5*time.Second {
		t.Fatalf("effectiveDrainDelay(false) = %v, want 5s", got)
	}
}

func TestShutdownSharesTheCommandDeadline(t *testing.T) {
	ctx, signal := context.WithCancel(t.Context())
	ctx, shutdownStarted := lifecycle.WithShutdownDeadline(ctx)
	signal()

	command, cancelCommand := lifecycle.ShutdownContext(ctx)
	defer cancelCommand()
	select {
	case <-shutdownStarted:
	default:
		t.Fatal("shutdown started without notifying the command")
	}
	server, cancelServer := lifecycle.ShutdownContext(ctx)
	defer cancelServer()
	if err := server.Err(); err != nil {
		t.Fatalf("shutdown context ended on signal: %v", err)
	}
	commandDeadline, _ := command.Deadline()
	serverDeadline, _ := server.Deadline()
	if !commandDeadline.Equal(serverDeadline) {
		t.Fatalf("command and server deadlines differ: %v and %v", commandDeadline, serverDeadline)
	}
}

func TestShutdownHTTPWaitsForAdmittedRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release, finish := context.WithCancel(ctx)
	admitted := make(chan struct{})
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(admitted)
		<-release.Done()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hs.Close()
	defer finish()
	stopping := make(chan struct{})
	hs.Config.RegisterOnShutdown(func() { close(stopping) })
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	reply := make(chan error, 1)
	go func() {
		res, err := hs.Client().Do(req)
		if err == nil {
			err = res.Body.Close()
			if res.StatusCode != http.StatusNoContent {
				err = fmt.Errorf("admitted request returned HTTP %d", res.StatusCode)
			}
		}
		reply <- err
	}()
	select {
	case <-admitted:
	case <-ctx.Done():
		t.Fatalf("request did not enter the handler: %v", ctx.Err())
	}
	closed := make(chan error, 1)
	go func() { closed <- shutdownHTTP(ctx, hs.Config) }()
	select {
	case <-stopping:
	case <-ctx.Done():
		t.Fatalf("listener did not stop: %v", ctx.Err())
	}
	select {
	case err := <-closed:
		t.Fatalf("HTTP shutdown returned before the handler finished: %v", err)
	default:
	}
	finish()
	if err := <-reply; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}
