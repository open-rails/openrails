package stripeapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/merchant"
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

func TestFactoryRequireWrite(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	ctx := merchant.WithID(context.Background(), mid)

	var nilFactory *Factory
	if err := nilFactory.RequireWrite(ctx, "sk_test_nil"); !errors.Is(err, ErrProviderReadOnly) {
		t.Fatalf("nil factory: %v, want ErrProviderReadOnly", err)
	}
	noMerchant := NewFactory(http.DefaultTransport, controls.Fixed(controls.Full))
	if err := noMerchant.RequireWrite(context.Background(), "sk_test_fixture"); !errors.Is(err, ErrProviderReadOnly) {
		t.Fatalf("no merchant in ctx: %v, want ErrProviderReadOnly", err)
	}
	readOnly := NewFactory(http.DefaultTransport, controls.Fixed(controls.ReadOnly))
	if err := readOnly.RequireWrite(ctx, "sk_test_fixture"); !errors.Is(err, ErrProviderReadOnly) {
		t.Fatalf("readonly merchant: %v, want ErrProviderReadOnly", err)
	}
	fake := NewFactory(http.DefaultTransport, controls.Fixed(controls.Full))
	if err := fake.RequireWrite(ctx, "sk_live_fixture"); !errors.Is(err, providerposture.ErrDisarmed) {
		t.Fatalf("live key to fake provider: %v, want ErrDisarmed", err)
	}
	if err := fake.RequireWrite(ctx, "sk_test_fixture"); err != nil {
		t.Fatalf("test key to fake provider: %v, want nil", err)
	}
	wired := NewWiredFactory(http.DefaultTransport, controls.Fixed(controls.Full))
	if err := wired.RequireWrite(ctx, "sk_test_undeclared_"+uuid.NewString()); !errors.Is(err, providerposture.ErrDisarmed) {
		t.Fatalf("undeclared key on wired factory: %v, want ErrDisarmed", err)
	}
}
