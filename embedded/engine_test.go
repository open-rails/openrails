package embedded

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

func TestWithTxAndActingForRejectNonEmbeddedHandles(t *testing.T) {
	if _, err := WithTx(nil, nil); err == nil {
		t.Fatal("WithTx(nil, nil) expected error")
	}
	if _, err := ActingFor(nil, auth.Invoker{}); err == nil {
		t.Fatal("ActingFor(nil, ...) expected error")
	}

	mid := billing.MerchantID(uuid.New())
	remote, err := openrails.NewRemote("https://openrails.test", openrails.RemoteOptions{
		Credentials: map[billing.MerchantID]openrails.RemoteCredential{mid: {APIKey: "test-key"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close(t.Context()) })
	c, err := remote.Merchant(mid)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := WithTx(c, nil); err == nil {
		t.Fatal("WithTx on remote handle expected error")
	}
	if _, err := ActingFor(c, auth.Invoker{Issuer: "https://issuer.test", ID: uuid.NewString()}); err == nil {
		t.Fatal("ActingFor on remote handle expected error")
	}
}

func TestRedisEntitlementStoreNilSafe(t *testing.T) {
	if got := RedisEntitlementStore(nil); got != nil {
		t.Fatalf("RedisEntitlementStore(nil) = %v, want nil", got)
	}
}

func TestNilEngineRefusals(t *testing.T) {
	var e *Engine
	if _, err := e.BookStatus(t.Context()); !errors.Is(err, billing.ErrUnreachable) {
		t.Fatalf("nil Engine BookStatus = %v, want ErrUnreachable", err)
	}
	if err := e.ArmBook(t.Context(), billing.ArmBookParams{By: "op"}); !errors.Is(err, billing.ErrUnreachable) {
		t.Fatalf("nil Engine ArmBook = %v, want ErrUnreachable", err)
	}
	if _, err := e.CustomerRoutes(CustomerRoutes{}); err == nil {
		t.Fatal("nil Engine CustomerRoutes expected error")
	}
	if _, err := e.ResolveCustomer(t.Context(), nil, nil); !errors.Is(err, billing.ErrUnreachable) {
		t.Fatalf("nil Engine ResolveCustomer = %v, want ErrUnreachable", err)
	}
}
