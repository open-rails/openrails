package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
)

// A live Stripe key is proven at load like a test one: its mode and its
// declared account (OR-J06-S09 drives the check itself).
func TestEveryStripeKeyIsProvenAtLoad(t *testing.T) {
	r := &Runtime{Log: slog.Default()}
	r.WireRails()
	for _, environment := range []string{config.EnvironmentLive, config.EnvironmentTest} {
		require.True(t, r.verifiesPosture(merchants.PSPScope{Rail: "stripe", Environment: environment}), environment)
	}
}

func TestPosturePassRechecksOnlyUnansweredPSPs(t *testing.T) {
	armed, ccbill, silent := uuid.New(), uuid.New(), uuid.New()
	statuses := map[uuid.UUID]providerposture.Status{armed: {Verdict: providerposture.Simulated}}
	status := func(id uuid.UUID) (providerposture.Status, bool) { s, ok := statuses[id]; return s, ok }
	var mu sync.Mutex
	calls := map[uuid.UUID]int{}
	verify := func(id uuid.UUID) bool {
		mu.Lock()
		defer mu.Unlock()
		calls[id]++
		// CCBill answers without a cached verdict; silent never answers.
		return id == ccbill
	}
	known := map[uuid.UUID]bool{}
	ids := []uuid.UUID{armed, ccbill, silent}
	for range 3 {
		require.Equal(t, []uuid.UUID{silent}, posturePass(ids, known, status, verify))
	}
	require.Equal(t, map[uuid.UUID]int{ccbill: 1, silent: 3}, calls, "a settled PSP is checked at most once; an unanswered one every pass")
}

func TestPostureBackoffIsCappedAtFiveMinutes(t *testing.T) {
	require.LessOrEqual(t, postureBackoff(0), time.Second)
	var longest time.Duration
	for range 200 {
		d := postureBackoff(40)
		require.LessOrEqual(t, d, 5*time.Minute)
		longest = max(longest, d)
	}
	require.Greater(t, longest, 30*time.Second, "the cap is the posture cap, not the 30 second default")
}

func TestPostureStateReadsArmingAtOnce(t *testing.T) {
	ctx := context.Background()
	registry := providerposture.Process()
	merchant, psp, untracked := uuid.New(), uuid.New(), uuid.New()
	key := providerposture.Key{Rail: "nmi", MerchantID: merchant, PSPID: psp}
	silent := func(context.Context) (providerposture.Verdict, error) {
		return providerposture.Unknown, errors.New("no answer")
	}
	registry.Verify(ctx, key, silent)
	r := &Runtime{Log: slog.Default()}
	r.postureWait.Store(&postureWait{first: true})
	require.ErrorContains(t, r.postureState(), "first verification pending")
	r.providerPosture.AddPSP(merchant, psp, key, silent)
	r.postureWait.Store(&postureWait{psps: []uuid.UUID{psp, untracked}})
	require.ErrorContains(t, r.postureState(), "2 awaiting a provider answer")

	// A mutation's Require records the provider's answer in the registry.
	registry.Verify(ctx, key, func(context.Context) (providerposture.Verdict, error) { return providerposture.Simulated, nil })
	err := r.postureState()
	require.ErrorContains(t, err, "1 awaiting a provider answer", "a PSP never verified still waits")
	require.NotContains(t, err.Error(), key.String())

	r.postureWait.Store(&postureWait{psps: []uuid.UUID{psp}})
	require.NoError(t, r.postureState())

	registry.Verify(ctx, key, func(context.Context) (providerposture.Verdict, error) { return providerposture.Live, nil })
	err = r.postureState()
	require.Error(t, err, "an answer that does not arm is never read as armed")
	require.NotContains(t, err.Error(), "awaiting")
}

func TestNMISandboxProbeVoidOutlivesThePostureDeadline(t *testing.T) {
	voided := make(chan error, 1)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/payments/auth":
			_, _ = w.Write([]byte(`{"object":"transaction","id":"probe-1","response":"1","response_code":"100","response_text":"SUCCESS"}`))
		case "/payments/probe-1/void":
			_, _ = io.Copy(io.Discard, r.Body) // lets the server see the caller hang up
			time.Sleep(300 * time.Millisecond) // past the posture check's deadline
			voided <- r.Context().Err()
			_, _ = w.Write([]byte(`{"object":"transaction","id":"probe-1","response":"1","response_code":"100","response_text":"Transaction Void Successful"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gateway.Close)
	client := &nmi.NMIClient{SecurityKey: "sandbox-fixture", Environment: config.EnvironmentSandbox, V5BaseURL: gateway.URL, Log: slog.Default()}
	registry := providerposture.NewRegistry(nil)
	registry.Timeout = 100 * time.Millisecond

	started := time.Now()
	status := registry.Verify(t.Context(), client.PostureKey(), client.CheckPosture)
	require.Equal(t, providerposture.Simulated, status.Verdict, status.Err)
	require.Less(t, time.Since(started), 300*time.Millisecond, "the verdict does not wait for the void")
	select {
	case err := <-voided:
		require.NoError(t, err, "the void is not cut short by the posture deadline")
	case <-time.After(5 * time.Second):
		t.Fatal("the probe authorization was never voided")
	}
}

func TestNMIGatewayTestModeAnswersClassify(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   providerposture.Verdict
	}{
		{"documented-answer", http.StatusOK, "<nm_response><test_mode_enabled>true</test_mode_enabled></nm_response>", providerposture.Simulated},
		{"documented-answer-as-a-document", http.StatusOK, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<nm_response>\n  <test_mode_enabled>true</test_mode_enabled>\n</nm_response>\n", providerposture.Simulated},
		{"gateway-error-is-a-failed-read", http.StatusOK, "<nm_response><error_response>Temporary error</error_response></nm_response>", providerposture.Unknown},
		// Owner decision (2026-12-06): rejected credentials return Refused
		// instead of Unknown so dead keys stop being polled every 5 min forever.
		{"rejected-credentials", http.StatusOK, "<nm_response><error_response>Authentication Failed</error_response></nm_response>", providerposture.Refused},
		{"provider-unavailable", http.StatusServiceUnavailable, "", providerposture.Unknown},
		{"unreadable", http.StatusOK, "<nm_response><test_mode", providerposture.Unknown},
		// The gateway's own response with an unexpected value: asking again gets the same.
		{"extra-element", http.StatusOK, "<nm_response><test_mode_enabled>true</test_mode_enabled><note>x</note></nm_response>", providerposture.Unsupported},
		{"unknown-value", http.StatusOK, "<nm_response><test_mode_enabled>maybe</test_mode_enabled></nm_response>", providerposture.Unsupported},
		{"no-result", http.StatusOK, "<nm_response></nm_response>", providerposture.Unsupported},
		{"two-results", http.StatusOK, "<nm_response><test_mode_enabled>true</test_mode_enabled><test_mode_enabled>true</test_mode_enabled></nm_response>", providerposture.Unsupported},
		{"nested-result", http.StatusOK, "<nm_response><test_mode_enabled><test_mode_enabled>true</test_mode_enabled></test_mode_enabled></nm_response>", providerposture.Unsupported},
		{"result-with-attribute", http.StatusOK, "<nm_response><test_mode_enabled a=\"1\">true</test_mode_enabled></nm_response>", providerposture.Unsupported},
		{"text-beside-the-result", http.StatusOK, "<nm_response>note<test_mode_enabled>true</test_mode_enabled></nm_response>", providerposture.Unsupported},
		// A body that is not the gateway's: something in front of it answered.
		{"html-with-doctype", http.StatusOK, "<!DOCTYPE html><html><head><title>Maintenance</title></head><body>Back soon</body></html>", providerposture.Unknown},
		{"html-with-lowercase-doctype", http.StatusOK, "<!doctype html>\n<html lang=\"en\"><body>Back soon</body></html>", providerposture.Unknown},
		{"html-without-doctype", http.StatusOK, "<html><head><title>Maintenance</title></head><body>Back soon</body></html>", providerposture.Unknown},
		{"another-root", http.StatusOK, "<response><test_mode_enabled>true</test_mode_enabled></response>", providerposture.Unknown},
		{"not-xml", http.StatusOK, "Service temporarily unavailable", providerposture.Unknown},
		{"json", http.StatusOK, "{\"status\":\"maintenance\"}", providerposture.Unknown},
		{"empty", http.StatusOK, "", providerposture.Unknown},
		{"doctype-before-the-gateway-root", http.StatusOK, "<!DOCTYPE nm_response><nm_response><test_mode_enabled>true</test_mode_enabled></nm_response>", providerposture.Unknown},
		{"namespaced-root", http.StatusOK, "<nm_response xmlns=\"urn:edge\"><test_mode_enabled>true</test_mode_enabled></nm_response>", providerposture.Unknown},
		{"root-with-attribute", http.StatusOK, "<nm_response id=\"1\"><test_mode_enabled>true</test_mode_enabled></nm_response>", providerposture.Unknown},
		{"second-root", http.StatusOK, "<nm_response><test_mode_enabled>true</test_mode_enabled></nm_response><html></html>", providerposture.Unknown},
		{"text-after-the-root", http.StatusOK, "<nm_response><test_mode_enabled>true</test_mode_enabled></nm_response>retry later", providerposture.Unknown},
		{"second-root-after-an-unexpected-value", http.StatusOK, "<nm_response><note>x</note></nm_response><html></html>", providerposture.Unknown},
		{"truncated-after-an-unexpected-value", http.StatusOK, "<nm_response><note>x", providerposture.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(gateway.Close)
			client := &nmi.NMIClient{SecurityKey: "test-fixture", Environment: config.EnvironmentTest, QueryURL: gateway.URL, Log: slog.Default()}
			verdict, err := client.CheckPosture(t.Context())
			require.Equal(t, tc.want, verdict, err)
			if tc.want == providerposture.Unsupported {
				require.ErrorContains(t, err, "unexpected test_mode_status answer")
			}
			if tc.name == "rejected-credentials" {
				require.ErrorIs(t, err, nmi.ErrCredentialsRejected)
			}
		})
	}
}

// A live PSP behind a maintenance page arms once the page lifts, without a
// restart or a credential reload.
func TestNMIMaintenancePageArmsOnceItLifts(t *testing.T) {
	var body atomic.Value
	body.Store("<!DOCTYPE html><html><body>Back soon</body></html>")
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	t.Cleanup(gateway.Close)
	client := &nmi.NMIClient{SecurityKey: "test-fixture", Environment: config.EnvironmentLive, QueryURL: gateway.URL, Log: slog.Default()}
	registry := providerposture.NewRegistry(func(int) time.Duration { return 0 })
	require.Equal(t, providerposture.Unknown, registry.Verify(t.Context(), client.PostureKey(), client.CheckPosture).Verdict)
	body.Store("<nm_response><test_mode_enabled>false</test_mode_enabled></nm_response>")
	status := registry.Refresh(t.Context(), client.PostureKey(), client.CheckPosture)
	require.Equal(t, providerposture.Live, status.Verdict, status.Err)
	require.True(t, status.Armed())
}

type stubPostureRail struct {
	id       models.Rail
	verifies bool
	writes   bool
	check    func(context.Context, rails.PSPTarget) (rails.PostureResult, error)
	calls    atomic.Int32
}

func (s *stubPostureRail) ID() models.Rail              { return s.id }
func (s *stubPostureRail) Descriptor() rails.Descriptor { return rails.Descriptor{} }
func (s *stubPostureRail) VerifiesPosture(string) bool  { return s.verifies }
func (s *stubPostureRail) ProbeWrites(string) bool      { return s.writes }
func (s *stubPostureRail) CheckHeld(context.Context, rails.PSPTarget) (bool, error) {
	return false, nil
}
func (s *stubPostureRail) VerifyPosture(ctx context.Context, target rails.PSPTarget) (rails.PostureResult, error) {
	s.calls.Add(1)
	return s.check(ctx, target)
}

func TestPSPHeldFailsClosedUntilProvenArmed(t *testing.T) {
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	registry := providerposture.Process()

	t.Run("unprobed PSP with unknown verdict probes and stays held", func(t *testing.T) {
		psp := uuid.New()
		key := providerposture.Key{Rail: "stripe", MerchantID: mid.UUID(), PSPID: psp, AccountID: "acct_unknown", Expect: providerposture.Simulated}
		stub := &stubPostureRail{
			id:       models.RailStripe,
			verifies: true,
			check: func(ctx context.Context, _ rails.PSPTarget) (rails.PostureResult, error) {
				fn := func(context.Context) (providerposture.Verdict, error) {
					return providerposture.Unknown, errors.New("provider timeout")
				}
				return rails.PostureResult{Tracked: true, Status: registry.Verify(ctx, key, fn), Check: fn}, nil
			},
		}
		reg := rails.NewRegistry(stub)
		r := &Runtime{Rails: reg, Log: slog.New(slog.DiscardHandler)}
		scope := merchants.PSPScope{ID: psp, Key: "stripe", Rail: string(models.RailStripe), Environment: config.EnvironmentTest, AccountID: "acct_unknown"}

		held, err := r.pspScopeHeld(ctx, mid, scope)
		require.NoError(t, err)
		require.True(t, held, "an unprobed or Unknown PSP must fail closed so Recheck never releases its hold")
		require.EqualValues(t, 1, stub.calls.Load())
	})

	t.Run("unprobed PSP that verifies armed releases the hold", func(t *testing.T) {
		psp := uuid.New()
		key := providerposture.Key{Rail: "stripe", MerchantID: mid.UUID(), PSPID: psp, AccountID: "acct_armed", Expect: providerposture.Simulated}
		stub := &stubPostureRail{
			id:       models.RailStripe,
			verifies: true,
			check: func(ctx context.Context, _ rails.PSPTarget) (rails.PostureResult, error) {
				fn := func(context.Context) (providerposture.Verdict, error) {
					return providerposture.Simulated, nil
				}
				return rails.PostureResult{Tracked: true, Status: registry.Verify(ctx, key, fn), Check: fn}, nil
			},
		}
		reg := rails.NewRegistry(stub)
		r := &Runtime{Rails: reg, Log: slog.New(slog.DiscardHandler)}
		scope := merchants.PSPScope{ID: psp, Key: "stripe", Rail: string(models.RailStripe), Environment: config.EnvironmentTest, AccountID: "acct_armed"}

		held, err := r.pspScopeHeld(ctx, mid, scope)
		require.NoError(t, err)
		require.False(t, held, "a PSP proven armed releases its hold")
		require.EqualValues(t, 1, stub.calls.Load())

		// Second call uses cached armed verdict without re-probing.
		held, err = r.pspScopeHeld(ctx, mid, scope)
		require.NoError(t, err)
		require.False(t, held)
		require.EqualValues(t, 1, stub.calls.Load())
	})

	t.Run("unprobed PSP that verifies mismatched stays held", func(t *testing.T) {
		psp := uuid.New()
		key := providerposture.Key{Rail: "stripe", MerchantID: mid.UUID(), PSPID: psp, AccountID: "acct_mismatch", Expect: providerposture.Simulated}
		stub := &stubPostureRail{
			id:       models.RailStripe,
			verifies: true,
			check: func(ctx context.Context, _ rails.PSPTarget) (rails.PostureResult, error) {
				fn := func(context.Context) (providerposture.Verdict, error) {
					return providerposture.Live, nil
				}
				return rails.PostureResult{Tracked: true, Status: registry.Verify(ctx, key, fn), Check: fn}, nil
			},
		}
		reg := rails.NewRegistry(stub)
		r := &Runtime{Rails: reg, Log: slog.New(slog.DiscardHandler)}
		scope := merchants.PSPScope{ID: psp, Key: "stripe", Rail: string(models.RailStripe), Environment: config.EnvironmentTest, AccountID: "acct_mismatch"}

		held, err := r.pspScopeHeld(ctx, mid, scope)
		require.NoError(t, err)
		require.True(t, held)
		require.EqualValues(t, 1, stub.calls.Load())
	})

	t.Run("unprobed write-probing PSP under readonly skips probe and releases hold", func(t *testing.T) {
		psp := uuid.New()
		stub := &stubPostureRail{
			id:       models.RailNMI,
			verifies: true,
			writes:   true,
			check: func(context.Context, rails.PSPTarget) (rails.PostureResult, error) {
				t.Fatal("VerifyPosture must not write-probe while merchant is readonly")
				return rails.PostureResult{}, nil
			},
		}
		reg := rails.NewRegistry(stub)
		// r.DB == nil causes controls.View.Posture to fail closed to ReadOnly.
		r := &Runtime{Rails: reg, Log: slog.New(slog.DiscardHandler)}
		scope := merchants.PSPScope{ID: psp, Key: "nmi", Rail: string(models.RailNMI), Environment: config.EnvironmentSandbox, AccountID: "acct_nmi"}

		held, err := r.pspScopeHeld(ctx, mid, scope)
		require.NoError(t, err)
		require.False(t, held, "unprobed write-probing PSP must release under readonly so hold.psp_credentials does not deadlock")
		require.Zero(t, stub.calls.Load())
	})

	t.Run("cached disarmed or unknown write-probing PSP under readonly skips probe and stays held", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			verdict providerposture.Verdict
		}{
			{"unknown", providerposture.Unknown},
			{"mismatched", providerposture.Live},
		} {
			t.Run(tc.name, func(t *testing.T) {
				psp := uuid.New()
				key := providerposture.Key{Rail: "nmi", MerchantID: mid.UUID(), PSPID: psp, AccountID: "acct_nmi_" + tc.name, Expect: providerposture.Simulated}
				fn := func(context.Context) (providerposture.Verdict, error) {
					return tc.verdict, errors.New("prior posture failure")
				}
				registry.Verify(ctx, key, fn)
				stub := &stubPostureRail{
					id:       models.RailNMI,
					verifies: true,
					writes:   true,
					check: func(context.Context, rails.PSPTarget) (rails.PostureResult, error) {
						t.Fatal("VerifyPosture must not write-probe while merchant is readonly")
						return rails.PostureResult{}, nil
					},
				}
				reg := rails.NewRegistry(stub)
				r := &Runtime{Rails: reg, Log: slog.New(slog.DiscardHandler)}
				r.providerPosture.AddPSP(mid.UUID(), psp, key, fn)
				scope := merchants.PSPScope{ID: psp, Key: "nmi", Rail: string(models.RailNMI), Environment: config.EnvironmentSandbox, AccountID: "acct_nmi_" + tc.name}

				held, err := r.pspScopeHeld(ctx, mid, scope)
				require.NoError(t, err)
				require.True(t, held, "prior disarmed/unknown verdict must stay held under readonly")
				require.Zero(t, stub.calls.Load())
			})
		}
	})

	t.Run("untracked settled armed PSP (loopback NMI or nil-RPC Solana) releases hold", func(t *testing.T) {
		psp := uuid.New()
		stub := &stubPostureRail{
			id:       models.RailNMI,
			verifies: true,
			check: func(context.Context, rails.PSPTarget) (rails.PostureResult, error) {
				return rails.PostureResult{Settled: true, Armed: true}, nil
			},
		}
		reg := rails.NewRegistry(stub)
		r := &Runtime{Rails: reg, Log: slog.New(slog.DiscardHandler)}
		scope := merchants.PSPScope{ID: psp, Key: "nmi", Rail: string(models.RailNMI), Environment: config.EnvironmentTest, AccountID: "acct_loopback"}

		held, err := r.pspScopeHeld(ctx, mid, scope)
		require.NoError(t, err)
		require.False(t, held, "untracked settled armed PSP must release hold")
		require.EqualValues(t, 1, stub.calls.Load())
	})

	t.Run("untracked settled disarmed PSP (CCBill sandbox) stays held", func(t *testing.T) {
		psp := uuid.New()
		stub := &stubPostureRail{
			id:       models.RailCCBill,
			verifies: true,
			check: func(context.Context, rails.PSPTarget) (rails.PostureResult, error) {
				return rails.PostureResult{Settled: true, Armed: false, Notice: "sandbox refused"}, nil
			},
		}
		reg := rails.NewRegistry(stub)
		r := &Runtime{Rails: reg, Log: slog.New(slog.DiscardHandler)}
		scope := merchants.PSPScope{ID: psp, Key: "ccbill", Rail: string(models.RailCCBill), Environment: config.EnvironmentSandbox, AccountID: "900000-0000"}

		held, err := r.pspScopeHeld(ctx, mid, scope)
		require.NoError(t, err)
		require.True(t, held, "untracked settled disarmed PSP must stay held")
		require.EqualValues(t, 1, stub.calls.Load())
	})

	t.Run("rail without posture verification is not held", func(t *testing.T) {
		psp := uuid.New()
		stub := &stubPostureRail{
			id:       models.RailCCBill,
			verifies: false,
		}
		reg := rails.NewRegistry(stub)
		r := &Runtime{Rails: reg, Log: slog.New(slog.DiscardHandler)}
		scope := merchants.PSPScope{ID: psp, Key: "ccbill", Rail: string(models.RailCCBill), Environment: config.EnvironmentLive, AccountID: "900000-0000"}

		held, err := r.pspScopeHeld(ctx, mid, scope)
		require.NoError(t, err)
		require.False(t, held)
		require.Zero(t, stub.calls.Load())
	})
}
