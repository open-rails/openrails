package ccbill_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
)

// statusReads answers each subscription-management call with the next
// answer, or holds it until release when the answer is "hold".
type statusReads struct {
	mu      sync.Mutex
	answers []string
	calls   int
	arrived chan struct{}
	release chan struct{}
}

func (s *statusReads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.calls++
	answer := "<results>-3</results>"
	if len(s.answers) > 0 {
		answer, s.answers = s.answers[0], s.answers[1:]
	}
	s.mu.Unlock()
	switch answer {
	case "hold":
		s.arrived <- struct{}{}
		<-s.release
		answer = "<results>-3</results>"
	case "503":
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	_, _ = io.WriteString(w, answer)
}

func (s *statusReads) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func probeWorld(t *testing.T, answers ...string) (*statusReads, func(username string) *ccbill.DataLinkClient, *time.Time) {
	t.Helper()
	reads := &statusReads{answers: answers, arrived: make(chan struct{}, 1), release: make(chan struct{})}
	server := httptest.NewServer(reads)
	t.Cleanup(server.Close)
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	shared := &slots{next: map[string]time.Time{}}
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	client := func(username string) *ccbill.DataLinkClient {
		c := ccbill.NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{ClientAccNum: "945280", ClientSubAcc: "0001", DataLinkUsername: username, DataLinkPassword: "p"})
		c.BaseURL, c.Pacing = server.URL, ccbill.Pacing{Slots: shared, Now: clock}
		return c
	}
	return reads, client, &now
}

// CCBill locks a login after three refused logins in an hour: two refused
// probes hold that login, and only it.
func TestProbeHoldsALoginAfterTwoRefusals(t *testing.T) {
	reads, client, _ := probeWorld(t, "<results>-1</results>", "<results>-1</results>")
	stranger := client("stranger")
	for range 2 {
		if err := stranger.ProbeCredentials(t.Context()); !errors.Is(err, ccbill.ErrDataLinkAuth) {
			t.Fatalf("a refused login probed = %v", err)
		}
	}
	var limited *ccbill.ProbeLimitedError
	if err := stranger.ProbeCredentials(t.Context()); !errors.As(err, &limited) || limited.Wait != ccbill.ProbeInterval {
		t.Fatalf("a third probe of a twice refused login = %v", err)
	}
	if reads.count() != 2 {
		t.Fatalf("the held probe reached CCBill: %d calls", reads.count())
	}
	if err := client("owner").ProbeCredentials(t.Context()); err != nil {
		t.Fatalf("another login of the account was held: %v", err)
	}
}

// No answer, a 5xx and a -7 are no refusal: they count nothing.
func TestProbeCountsOnlyRefusals(t *testing.T) {
	_, client, _ := probeWorld(t, "<results>-7</results>", "503", "<results>-1</results>", "<results>-1</results>")
	owner := client("owner")
	if err := owner.ProbeCredentials(t.Context()); !errors.Is(err, ccbill.ErrDataLinkIndeterminate) {
		t.Fatalf("a -7 = %v", err)
	}
	if err := owner.ProbeCredentials(t.Context()); err == nil || errors.Is(err, ccbill.ErrDataLinkAuth) {
		t.Fatalf("a 503 = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := owner.ProbeCredentials(ctx); err == nil {
		t.Fatal("a canceled probe succeeded")
	}
	for range 2 {
		if err := owner.ProbeCredentials(t.Context()); !errors.Is(err, ccbill.ErrDataLinkAuth) {
			t.Fatalf("after answers that count nothing, a refusal = %v", err)
		}
	}
}

// A probe in flight leases its login for ProbeTimeout: another waits that
// long at most, and one killed in flight holds it no longer.
func TestProbeInFlightLeasesItsLogin(t *testing.T) {
	reads, client, now := probeWorld(t, "hold")
	done := make(chan error, 1)
	go func() { done <- client("owner").ProbeCredentials(context.Background()) }()
	<-reads.arrived
	var limited *ccbill.ProbeLimitedError
	if err := client("owner").ProbeCredentials(t.Context()); !errors.As(err, &limited) || limited.Wait != ccbill.ProbeTimeout {
		t.Fatalf("a probe beside one in flight = %v", err)
	}
	// The first never returns in time, as a killed one never does.
	*now = now.Add(ccbill.ProbeTimeout)
	if err := client("owner").ProbeCredentials(t.Context()); err != nil {
		t.Fatalf("a lease outlived its timeout: %v", err)
	}
	close(reads.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestProbeAcceptsMinus2AndSends18DigitSubscriptionID(t *testing.T) {
	var gotSubID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotSubID = r.FormValue("subscriptionId")
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte("<results>-2</results>"))
	}))
	t.Cleanup(server.Close)

	client := ccbill.NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
		ClientAccNum:     "945280",
		ClientSubAcc:     "0000",
		DataLinkUsername: "owner",
		DataLinkPassword: "secret",
	})
	client.BaseURL = server.URL
	if err := client.ProbeCredentials(t.Context()); err != nil {
		t.Fatalf("probe with results=-2 failed: %v", err)
	}
	if gotSubID != "100000000000000001" || len(gotSubID) != 18 {
		t.Fatalf("probe subscriptionId = %q (len %d), want 18-digit 100000000000000001", gotSubID, len(gotSubID))
	}
}

func TestProbeAccountLevelSendsUsingSubacc(t *testing.T) {
	var gotClientSubacc, gotUsingSubacc string
	var hasClientSubacc bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		_, hasClientSubacc = r.PostForm["clientSubacc"]
		gotClientSubacc = r.PostForm.Get("clientSubacc")
		gotUsingSubacc = r.PostForm.Get("usingSubacc")
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte("<results>-3</results>"))
	}))
	t.Cleanup(server.Close)

	client := ccbill.NewDataLinkClient(slog.New(slog.DiscardHandler), &config.CCBillConfig{
		ClientAccNum:         "945280",
		ClientSubAcc:         "0002",
		DataLinkUsername:     "all-user",
		DataLinkPassword:     "secret",
		DataLinkAccountLevel: true,
	})
	client.BaseURL = server.URL
	if err := client.ProbeCredentials(t.Context()); err != nil {
		t.Fatalf("account-level probe failed: %v", err)
	}
	if hasClientSubacc || gotClientSubacc != "" {
		t.Fatalf("account-level probe unexpectedly sent clientSubacc=%q", gotClientSubacc)
	}
	if gotUsingSubacc != "0002" {
		t.Fatalf("account-level probe usingSubacc = %q, want 0002", gotUsingSubacc)
	}
}

func TestProbeRejectsUnexpectedCodes(t *testing.T) {
	for _, tc := range []struct {
		code   string
		reason string
	}{
		{"-5", "invalid or missing arguments"},
		{"-6", "unknown subscription management action"},
	} {
		t.Run("results="+tc.code, func(t *testing.T) {
			_, client, _ := probeWorld(t, "<results>"+tc.code+"</results>")
			err := client("owner").ProbeCredentials(t.Context())
			if err == nil || errors.Is(err, ccbill.ErrDataLinkAuth) || errors.Is(err, ccbill.ErrDataLinkIndeterminate) {
				t.Fatalf("unexpected error for %s = %v", tc.code, err)
			}
			if !strings.Contains(err.Error(), `results="`+tc.code+`"`) || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("error for %s = %v, want code and %q", tc.code, err, tc.reason)
			}
		})
	}
}

func TestProbeRefusalCodesReturnAuthErrorAndCountTowardLockout(t *testing.T) {
	for _, tc := range []struct {
		code       string
		wantText   string
		locksAfter int
	}{
		{"-1", "CCBill rejected the DataLink username or password", 2},
		{"-8", "Valid IPs in CCBill DataLink Services Suite", 2},
		{"-9", "viewSubscriptionStatus", 2},
		{"-10", "CCBill DataLink is not enabled for this account or subaccount", 2},
		{"-12", "temporarily locked this DataLink login", 1},
	} {
		t.Run("results="+tc.code, func(t *testing.T) {
			answers := make([]string, tc.locksAfter+1)
			for i := range answers {
				answers[i] = "<results>" + tc.code + "</results>"
			}
			reads, client, _ := probeWorld(t, answers...)
			c := client("user-" + tc.code)
			for i := range tc.locksAfter {
				err := c.ProbeCredentials(t.Context())
				if !errors.Is(err, ccbill.ErrDataLinkAuth) {
					t.Fatalf("attempt %d for %s = %v, want ErrDataLinkAuth", i+1, tc.code, err)
				}
				var refusal *ccbill.DataLinkRefusalError
				if !errors.As(err, &refusal) || refusal.Code != tc.code || !strings.Contains(refusal.Error(), tc.wantText) {
					t.Fatalf("attempt %d for %s refusal = %v, want %q", i+1, tc.code, err, tc.wantText)
				}
			}
			var limited *ccbill.ProbeLimitedError
			if err := c.ProbeCredentials(t.Context()); !errors.As(err, &limited) {
				t.Fatalf("probe after %d refusals for %s = %v, want ProbeLimitedError", tc.locksAfter, tc.code, err)
			}
			if reads.count() != tc.locksAfter {
				t.Fatalf("expected %d wire calls for %s, got %d", tc.locksAfter, tc.code, reads.count())
			}
		})
	}
}
