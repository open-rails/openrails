package stripeapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/providerposture"
)

// WriteDisarmed answers what the transport would, without asking Stripe: a
// live key never writes to an injected provider, a test key writes there,
// and through Stripe a key writes unless no loaded PSP declares it or its
// recorded verdict refuses it; one still being checked is left to the gate.
func TestWriteDisarmedFollowsTheTransportGate(t *testing.T) {
	ctx := context.Background()
	fake := NewFactory(http.DefaultTransport, controls.Fixed(controls.Full))
	if err := fake.WriteDisarmed(ctx, "sk_live_fixture"); !errors.Is(err, providerposture.ErrDisarmed) {
		t.Fatalf("a live key to a fake provider: %v", err)
	}
	if err := fake.WriteDisarmed(ctx, "sk_test_fixture"); err != nil {
		t.Fatalf("a test key to a fake provider: %v", err)
	}
	direct := NewFactory(nil, controls.Fixed(controls.Full))
	name := strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := direct.WriteDisarmed(ctx, "sk_test_undeclared"+name); !errors.Is(err, providerposture.ErrPending) {
		t.Fatalf("a key no loaded PSP declares: %v", err)
	}
	checking, release := "sk_test_checking"+name, make(chan struct{})
	defer close(release)
	providerposture.Process().Register("checking/"+name, PostureKey(uuid.New(), uuid.New(), "acct_checking", checking), func(context.Context) (providerposture.Verdict, error) {
		<-release
		return providerposture.Simulated, nil
	})
	if err := direct.WriteDisarmed(ctx, checking); err != nil {
		t.Fatalf("a key still being checked is left to its write's gate: %v", err)
	}
	refused := "sk_test_refused" + name
	key := PostureKey(uuid.New(), uuid.New(), "acct_declared", refused)
	providerposture.Process().Register("refused/"+name, key, func(context.Context) (providerposture.Verdict, error) {
		return providerposture.Mismatched, errors.New("the key belongs to another account")
	})
	_ = providerposture.Process().RequireCredential(ctx, key.Rail, key.Endpoint, key.Credential, uuid.Nil) // waits for the check
	if err := direct.WriteDisarmed(ctx, refused); !errors.Is(err, providerposture.ErrDisarmed) {
		t.Fatalf("a key whose verdict refuses writes: %v", err)
	}
}

type stubPostureTransport func(*http.Request) (*http.Response, error)

func (f stubPostureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPostureCheckClassifiesPermanent4xxAsRefused(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		status int
		want   providerposture.Verdict
	}{
		{status: http.StatusUnauthorized, want: providerposture.Refused},
		{status: http.StatusForbidden, want: providerposture.Refused},
		{status: http.StatusBadRequest, want: providerposture.Refused},
		{status: http.StatusNotFound, want: providerposture.Refused},
		{status: http.StatusUnprocessableEntity, want: providerposture.Refused},
		{status: http.StatusRequestTimeout, want: providerposture.Unknown},
		{status: http.StatusTooManyRequests, want: providerposture.Unknown},
		{status: http.StatusInternalServerError, want: providerposture.Unknown},
		{status: http.StatusServiceUnavailable, want: providerposture.Unknown},
	}

	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			check := PostureCheck(stubPostureTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     make(http.Header),
					Body:       http.NoBody,
				}, nil
			}), "sk_live_testkey123456", "acct_123")
			verdict, err := check(ctx)
			if err == nil {
				t.Fatalf("status %d: expected error, got nil", tc.status)
			}
			if verdict != tc.want {
				t.Fatalf("status %d: verdict = %v, want %v (err=%v)", tc.status, verdict, tc.want, err)
			}
		})
	}
}
