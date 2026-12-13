package server

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/user-intelligence/outbox"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
)

func TestDirectEmailSchema(t *testing.T) {
	if got := directEmailSchema(&embedded.Config{}); got != "billing_messages" {
		t.Fatalf("directEmailSchema(default) = %q, want %q", got, "billing_messages")
	}
	cfg := &embedded.Config{Database: billing.DatabaseConfig{Schema: "acme"}}
	if got := directEmailSchema(cfg); got != "acme_messages" {
		t.Fatalf("directEmailSchema(acme) = %q, want %q", got, "acme_messages")
	}
}

func TestDirectEmailGreeting(t *testing.T) {
	if got := directEmailGreeting("", "en"); got != "" {
		t.Fatalf("directEmailGreeting(empty) = %q, want empty", got)
	}
	if got := directEmailGreeting("   ", "en"); got != "" {
		t.Fatalf("directEmailGreeting(spaces) = %q, want empty", got)
	}
	if got := directEmailGreeting("  Ada ", "en"); got != "Hi Ada," {
		t.Fatalf("directEmailGreeting(Ada) = %q, want %q", got, "Hi Ada,")
	}
}

func TestInitDirectEmailNilSender(t *testing.T) {
	s := &Server{}
	if err := s.initDirectEmail(context.Background(), nil, nil, nil); err != nil {
		t.Fatalf("initDirectEmail(nil) = %v, want nil", err)
	}
	if s.DirectEmail() != nil {
		t.Fatal("DirectEmail() != nil when sender is nil")
	}
}

func TestDirectEmailDeliveryModeInvalidScopeFailsClosed(t *testing.T) {
	s := &Server{}
	mode, err := s.directEmailDeliveryMode(context.Background(), "not-a-merchant-id")
	if err == nil {
		t.Fatal("directEmailDeliveryMode(invalid) err = nil, want error")
	}
	if mode != outbox.DeliveryModeHold {
		t.Fatalf("directEmailDeliveryMode(invalid) = %q, want %q", mode, outbox.DeliveryModeHold)
	}
}

func TestServerNotificationsFallbackAndPrecedence(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	s := &Server{}

	// Without host channels or DirectEmail, Channel returns nil cleanly.
	n := &serverNotifications{s: s}
	if ch := n.Channel(mid); ch != nil {
		t.Fatalf("Channel without host or DirectEmail = %v, want nil", ch)
	}

	// Host channels take precedence when present.
	hostCh := &embedded.NotificationChannel{Merchant: mid, Issuers: []string{"https://app.example"}}
	n = &serverNotifications{
		s: s,
		host: stubNotificationChannels(func(id billing.MerchantID) *embedded.NotificationChannel {
			if id == mid {
				return hostCh
			}
			return nil
		}),
	}
	if got := n.Channel(mid); got != hostCh {
		t.Fatalf("Channel with host = %v, want host channel", got)
	}
}

type stubNotificationChannels func(billing.MerchantID) *embedded.NotificationChannel

func (f stubNotificationChannels) Channel(mid billing.MerchantID) *embedded.NotificationChannel {
	return f(mid)
}
