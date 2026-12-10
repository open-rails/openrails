package messages

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

func TestFailedEndpointCarriesEndpointNameInWaiting(t *testing.T) {
	svc := &Service{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	err := svc.failed(
		context.Background(),
		notice.Args{MerchantID: uuid.New(), EventID: "ntf_1"},
		notice.Change{Kind: "one_off_purchase_completed"},
		uuid.New(),
		&notificationinbox.EndpointError{
			Endpoint: "issuer:https://one.example",
			Digest:   "abc123",
			Wait:     2 * time.Minute,
			Err:      errors.New("not due"),
		},
	)
	var waiting *Waiting
	if !errors.As(err, &waiting) {
		t.Fatalf("expected *Waiting, got %v", err)
	}
	if waiting.Endpoint != "issuer:https://one.example" {
		t.Fatalf("Waiting.Endpoint = %q, want %q", waiting.Endpoint, "issuer:https://one.example")
	}
	if waiting.For != 2*time.Minute {
		t.Fatalf("Waiting.For = %v, want 2m", waiting.For)
	}
}
