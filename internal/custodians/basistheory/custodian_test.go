package basistheory

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/open-rails/openrails/internal/rails"
)

// A tenant in both money classes has a candidate per class: one whose key
// does not verify is no failure, so only an event no candidate verifies is
// logged as one.
func TestOnlyAnEventNoCandidateVerifiesIsLoggedAsFailed(t *testing.T) {
	var logs bytes.Buffer
	c := New(Deps{Log: slog.New(slog.NewTextHandler(&logs, nil))})
	req := rails.WebhookRequest{Headers: http.Header{}, Body: []byte(`{"id":"evt","tenant_id":"tenant","type":"token.updated"}`)}
	for _, environment := range []string{"live", "test"} {
		check, err := c.CheckCandidate(t.Context(), req, rails.WebhookCandidate{Environment: environment})
		if err != nil || check.Err == nil {
			t.Fatalf("%s: an unsigned event verified (%v, %v)", environment, check.Err, err)
		}
	}
	if logs.Len() != 0 {
		t.Fatalf("a candidate's check logged: %s", logs.String())
	}
	refusal := c.MapRefusal(t.Context(), nil)
	if !refusal.Rejected || refusal.Message != "Invalid webhook signature" {
		t.Fatalf("refusal %+v", refusal)
	}
	if n := strings.Count(logs.String(), "basistheory webhook signature verification failed"); n != 1 {
		t.Fatalf("logged %d failures: %s", n, logs.String())
	}
}
