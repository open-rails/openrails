package notificationinbox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/helpers/notify/webhook"

	"github.com/open-rails/openrails/billing"
)

// A customer's issuer picks its endpoint, else the default; the host's own
// users take the default.
func TestTheCustomersIssuerPicksItsEndpoint(t *testing.T) {
	n := &billing.NotificationsConfig{URL: "https://default.example", Issuers: []billing.NotificationsIssuer{
		{Issuer: "https://one.example", URL: "https://one.example/inbox"}, {Issuer: "https://two.example", URL: "https://two.example/inbox"}}}
	for issuer, want := range map[string]string{"https://two.example": "issuer:https://two.example", "": "default", "https://other.example": "default"} {
		if e, ok := endpointOf(n, issuer); !ok || e.name != want {
			t.Errorf("issuer %q: %q %v, want %q", issuer, e.name, ok, want)
		}
	}
	n.URL = ""
	if _, ok := endpointOf(n, "https://other.example"); ok {
		t.Error("without a default an unnamed issuer has no endpoint")
	}
}

// What an endpoint answers decides whether a notice waits for a person's fix
// (ErrBroken), is refused (notify.ErrInvalid) or is tried again.
func TestAnEndpointsAnswerClassifiesItsFailure(t *testing.T) {
	var status int
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		_, _ = rw.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	publisher := func(base string) notify.Publisher {
		p, err := webhook.NewPublisher(webhook.Config{BaseURL: base, Producer: DefaultProducer, Secret: webhook.NewSecret(), HTTPClient: endpointClient()})
		if err != nil {
			t.Fatal(err)
		}
		return classified{p}
	}
	publish := func(p notify.Publisher) error {
		return p.Publish(context.Background(), []notify.Publication{{RecipientID: uuid.NewString(), ID: "m:event:1", Sequence: 1, Kind: "openrails.receipt", CreatedAt: time.Now()}})
	}
	for _, c := range []struct {
		status        int
		body          string
		broken, final bool
	}{
		{http.StatusNoContent, "", false, false},
		{http.StatusUnauthorized, `{"error":{"code":"invalid_signature"}}`, true, false},
		{http.StatusNotFound, `{"error":{"code":"not_found"}}`, true, false},
		{http.StatusForbidden, `{"error":{"code":"forbidden"}}`, true, false},
		{http.StatusBadRequest, `{"error":{"code":"invalid_request","message":"no title"}}`, false, true},
		{http.StatusTooManyRequests, ``, false, false},
		{http.StatusServiceUnavailable, ``, false, false},
		{http.StatusInternalServerError, `{"error":{"code":"misconfigured"}}`, true, false},
		{http.StatusInternalServerError, `{"error":{"code":"internal_error"}}`, false, false},
	} {
		status, body = c.status, c.body
		err := publish(publisher(server.URL))
		if errors.Is(err, ErrBroken) != c.broken || errors.Is(err, notify.ErrInvalid) != c.final || c.status < 300 && err != nil {
			t.Errorf("HTTP %d %s: %v", c.status, c.body, err)
		}
	}
	if err := publish(publisher("http://10.255.255.1")); !errors.Is(err, ErrBroken) {
		t.Errorf("a private address is a broken endpoint: %v", err)
	}
}
