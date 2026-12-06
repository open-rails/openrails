package nmi

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
)

type recordedRequest struct {
	Method     string
	URL        string
	Path       string
	ReportType string
}

type probeStubTransport struct {
	mu             sync.Mutex
	requests       []recordedRequest
	testMode       bool
	sandboxApprove bool
	rejectKey      string
	voided         chan struct{}
}

func (s *probeStubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()

	rec := recordedRequest{
		Method: req.Method,
		URL:    req.URL.String(),
		Path:   req.URL.Path,
	}
	var form url.Values
	if strings.HasSuffix(req.URL.Path, "/query.php") {
		form, _ = url.ParseQuery(string(body))
		rec.ReportType = form.Get("report_type")
	}

	s.mu.Lock()
	s.requests = append(s.requests, rec)
	testMode := s.testMode
	sandboxApprove := s.sandboxApprove
	rejectKey := s.rejectKey
	voided := s.voided
	s.mu.Unlock()

	header := make(http.Header)
	switch {
	case strings.HasSuffix(req.URL.Path, "/query.php"):
		header.Set("Content-Type", "application/xml")
		if rejectKey != "" && form.Get("security_key") == rejectKey {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader("<nm_response><error_response>Authentication Failed</error_response></nm_response>")),
			}, nil
		}
		if rec.ReportType == "test_mode_status" {
			val := "false"
			if testMode {
				val = "true"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader("<nm_response><test_mode_enabled>" + val + "</test_mode_enabled></nm_response>")),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader("<nm_response></nm_response>")),
		}, nil

	case strings.HasSuffix(req.URL.Path, "/payments/auth"):
		header.Set("Content-Type", "application/json")
		if sandboxApprove {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(`{"object":"transaction","id":"probe-1","response":"1","response_code":"100","response_text":"SUCCESS"}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(`{"object":"transaction","id":"probe-2","response":"2","response_code":"200","response_text":"DECLINED"}`)),
		}, nil

	case strings.HasSuffix(req.URL.Path, "/void"):
		header.Set("Content-Type", "application/json")
		if voided != nil {
			select {
			case voided <- struct{}{}:
			default:
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(`{"object":"transaction","id":"probe-1","response":"1","response_code":"100","response_text":"Transaction Void Successful"}`)),
		}, nil

	default:
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader("unexpected path: " + req.URL.Path)),
		}, nil
	}
}

func (s *probeStubTransport) snapshot() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

func newProbeTestRail(postures controls.Reader, transport http.RoundTripper) *Rail {
	logger := slog.New(slog.DiscardHandler)
	return New(Deps{
		NMIClients: &NMIFactory{
			Postures:  postures,
			Transport: transport,
			Log:       logger,
		},
		Log: logger,
	})
}

func TestProbeCredentialsReadOnlySandboxSkipsAuthMutation(t *testing.T) {
	cases := []struct {
		name     string
		postures controls.Reader
	}{
		{name: "explicit readonly posture", postures: controls.Fixed(controls.ReadOnly)},
		{name: "unknown posture fails closed", postures: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &probeStubTransport{sandboxApprove: true, rejectKey: "bad-sandbox-key"}
			rail := newProbeTestRail(tc.postures, stub)
			mid := billing.MerchantID(uuid.New())
			pspID := uuid.New()

			probed, err := rail.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
				MerchantID:  mid,
				PSPID:       pspID,
				Environment: config.EnvironmentSandbox,
				AccountID:   "sandbox-gw",
				Secrets:     map[string]string{"security_key": "good-sandbox-key"},
			})
			require.NoError(t, err)
			require.True(t, probed)

			reqs := stub.snapshot()
			require.Len(t, reqs, 1, "only the read-only query.php probe should run")
			require.Equal(t, nmiint.SandboxQueryAPIURL, reqs[0].URL)
			require.Equal(t, "transaction", reqs[0].ReportType)

			// Sandbox posture must remain unarmed until writes are enabled.
			client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), pspID, "sandbox-gw", &config.NMIProviderSettings{
				SecurityKey: "good-sandbox-key",
				Environment: config.EnvironmentSandbox,
			})
			require.NoError(t, err)
			_, known := providerposture.Process().Lookup(client.PostureKey())
			require.False(t, known, "sandbox qualification must not be marked armed while read-only")

			// Invalid key is still rejected via query.php without calling /payments/auth.
			probed, err = rail.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
				MerchantID:  mid,
				PSPID:       pspID,
				Environment: config.EnvironmentSandbox,
				AccountID:   "sandbox-gw",
				Secrets:     map[string]string{"security_key": "bad-sandbox-key"},
			})
			require.False(t, probed)
			var probeErr *rails.ProbeError
			require.True(t, errors.As(err, &probeErr) && probeErr.Rejected, "expected rejected credentials error, got %v", err)

			for _, r := range stub.snapshot() {
				require.NotContains(t, r.Path, "/payments/auth", "read-only sandbox probe must never call /payments/auth")
				require.NotContains(t, r.Path, "/void", "read-only sandbox probe must never call /void")
				require.NotContains(t, r.Path, "transact.php", "read-only sandbox probe must never call transact.php")
			}
		})
	}
}

func TestProbeCredentialsReadOnlyLiveAndTestRunReadOnlyChecks(t *testing.T) {
	t.Run("live matching", func(t *testing.T) {
		stub := &probeStubTransport{testMode: false}
		rail := newProbeTestRail(controls.Fixed(controls.ReadOnly), stub)

		probed, err := rail.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
			MerchantID:  billing.MerchantID(uuid.New()),
			PSPID:       uuid.New(),
			Environment: config.EnvironmentLive,
			AccountID:   "live-gw",
			Secrets:     map[string]string{"security_key": "live-key-" + uuid.NewString()},
		})
		require.NoError(t, err)
		require.True(t, probed)

		reqs := stub.snapshot()
		require.Len(t, reqs, 2)
		require.Equal(t, nmiint.DefaultQueryAPIURL, reqs[0].URL)
		require.Equal(t, "test_mode_status", reqs[0].ReportType)
		require.Equal(t, nmiint.DefaultQueryAPIURL, reqs[1].URL)
		require.Equal(t, "transaction", reqs[1].ReportType)
	})

	t.Run("live mismatch rejected read-only", func(t *testing.T) {
		stub := &probeStubTransport{testMode: true}
		rail := newProbeTestRail(controls.Fixed(controls.ReadOnly), stub)

		probed, err := rail.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
			MerchantID:  billing.MerchantID(uuid.New()),
			PSPID:       uuid.New(),
			Environment: config.EnvironmentLive,
			AccountID:   "live-gw",
			Secrets:     map[string]string{"security_key": "live-mismatch-" + uuid.NewString()},
		})
		require.False(t, probed)
		var probeErr *rails.ProbeError
		require.True(t, errors.As(err, &probeErr) && probeErr.Rejected, "expected rejected credentials error, got %v", err)
		require.ErrorIs(t, err, nmiint.ErrEnvironmentMismatch)
	})

	t.Run("test matching", func(t *testing.T) {
		stub := &probeStubTransport{testMode: true}
		rail := newProbeTestRail(controls.Fixed(controls.ReadOnly), stub)

		probed, err := rail.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
			MerchantID:  billing.MerchantID(uuid.New()),
			PSPID:       uuid.New(),
			Environment: config.EnvironmentTest,
			AccountID:   "test-gw",
			Secrets:     map[string]string{"security_key": "test-key-" + uuid.NewString()},
		})
		require.NoError(t, err)
		require.True(t, probed)

		reqs := stub.snapshot()
		require.Len(t, reqs, 2)
		require.Equal(t, "test_mode_status", reqs[0].ReportType)
		require.Equal(t, "transaction", reqs[1].ReportType)
	})
}

func TestProbeCredentialsWritableSandboxRunsQualificationProbe(t *testing.T) {
	for _, mode := range []controls.Mode{controls.Full, controls.Limited} {
		t.Run("simulated/"+mode.String(), func(t *testing.T) {
			voided := make(chan struct{}, 1)
			stub := &probeStubTransport{sandboxApprove: true, voided: voided}
			rail := newProbeTestRail(controls.Fixed(mode), stub)

			probed, err := rail.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
				MerchantID:  billing.MerchantID(uuid.New()),
				PSPID:       uuid.New(),
				Environment: config.EnvironmentSandbox,
				AccountID:   "sandbox-gw",
				Secrets:     map[string]string{"security_key": "writable-sandbox-" + uuid.NewString()},
			})
			require.NoError(t, err)
			require.True(t, probed)

			select {
			case <-voided:
			case <-time.After(5 * time.Second):
				t.Fatal("expected sandbox qualification auth to be voided")
			}

			var sawAuth, sawQuery bool
			for _, r := range stub.snapshot() {
				if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/payments/auth") {
					sawAuth = true
				}
				if strings.HasSuffix(r.Path, "/query.php") && r.ReportType == "transaction" {
					sawQuery = true
				}
			}
			require.True(t, sawAuth, "writable sandbox probe must run /payments/auth qualification")
			require.True(t, sawQuery, "writable sandbox probe must run query.php credential probe")
		})
	}

	t.Run("declined test card rejected as environment mismatch", func(t *testing.T) {
		stub := &probeStubTransport{sandboxApprove: false}
		rail := newProbeTestRail(controls.Fixed(controls.Full), stub)

		probed, err := rail.ProbeCredentials(t.Context(), rails.CredentialProbeRequest{
			MerchantID:  billing.MerchantID(uuid.New()),
			PSPID:       uuid.New(),
			Environment: config.EnvironmentSandbox,
			AccountID:   "sandbox-gw",
			Secrets:     map[string]string{"security_key": "declined-sandbox-" + uuid.NewString()},
		})
		require.False(t, probed)
		var probeErr *rails.ProbeError
		require.True(t, errors.As(err, &probeErr) && probeErr.Rejected, "expected rejected credentials error, got %v", err)
		require.ErrorIs(t, err, nmiint.ErrEnvironmentMismatch)
	})
}

func TestReadOnlyPostureResolutionAndClientGuard(t *testing.T) {
	mid := billing.MerchantID(uuid.New())

	require.True(t, newProbeTestRail(controls.Fixed(controls.ReadOnly), nil).readOnly(t.Context(), mid))
	require.True(t, newProbeTestRail(nil, nil).readOnly(t.Context(), mid), "unwired posture must fail closed")
	require.True(t, newProbeTestRail(controls.Fixed(controls.Full), nil).readOnly(t.Context(), billing.MerchantID{}), "zero merchant id must fail closed")
	require.False(t, newProbeTestRail(controls.Fixed(controls.Full), nil).readOnly(t.Context(), mid))
	require.False(t, newProbeTestRail(controls.Fixed(controls.Limited), nil).readOnly(t.Context(), mid))

	// Defense-in-depth: even if CheckEnvironmentArm is invoked directly on a
	// read-only sandbox client, NMIClient blocks POST /payments/auth before any
	// bytes leave the process.
	stub := &probeStubTransport{sandboxApprove: true}
	client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), uuid.New(), "sandbox-gw", &config.NMIProviderSettings{
		SecurityKey: "readonly-direct-" + uuid.NewString(),
		Environment: config.EnvironmentSandbox,
	})
	require.NoError(t, err)
	client.UseTransport(stub)
	client.ReadOnly = true

	err = nmiint.CheckEnvironmentArm(t.Context(), client)
	require.ErrorIs(t, err, nmiint.ErrProviderReadOnly)
	require.Empty(t, stub.snapshot(), "read-only NMI client must not send any request on sandbox qualification")
}
