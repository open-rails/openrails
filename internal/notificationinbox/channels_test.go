package notificationinbox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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

// What an endpoint answers decides whether it is misconfigured, raising its
// incident at once (ErrMisconfigured: a refused credential, a wrong route or
// method/media type — 404/405/415 — a 3xx redirect, or a blocked address),
// refuses the notice (notify.ErrInvalid), or failed for now; and what a person
// may read of it, an endpoint's own code only when it is a short code.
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
		status               int
		body                 string
		misconfigured, final bool
		detail               string
	}{
		{http.StatusNoContent, "", false, false, ""},
		{http.StatusUnauthorized, `{"error":{"code":"invalid_signature"}}`, true, false, "the endpoint answered HTTP 401 invalid_signature"},
		{http.StatusForbidden, `{"error":{"code":"forbidden"}}`, true, false, "the endpoint answered HTTP 403 forbidden"},
		{http.StatusUnauthorized, `{"error":{"code":"stale_timestamp"}}`, false, false, "the endpoint answered HTTP 401 stale_timestamp"},
		{http.StatusBadRequest, `{"error":{"code":"malformed_batch"}}`, false, false, "the endpoint answered HTTP 400 malformed_batch"},
		{http.StatusNotFound, `{"error":{"code":"not_found"}}`, true, false, "the endpoint answered HTTP 404 not_found"},
		{http.StatusMethodNotAllowed, ``, true, false, "the endpoint answered HTTP 405"},
		{http.StatusUnsupportedMediaType, ``, true, false, "the endpoint answered HTTP 415"},
		{http.StatusMovedPermanently, ``, true, false, "the endpoint answered HTTP 301"},
		{http.StatusFound, ``, true, false, "the endpoint answered HTTP 302"},
		{http.StatusTemporaryRedirect, ``, true, false, "the endpoint answered HTTP 307"},
		{http.StatusBadRequest, `{"error":{"code":"invalid_request","message":"no title"}}`, false, true, ""},
		{http.StatusTooManyRequests, ``, false, false, "the endpoint answered HTTP 429"},
		{http.StatusServiceUnavailable, ``, false, false, "the endpoint answered HTTP 503"},
		{http.StatusInternalServerError, `{"error":{"code":"internal_error"}}`, false, false, "the endpoint answered HTTP 500 internal_error"},
		{http.StatusInternalServerError, `{"error":{"code":"Call <script> now"}}`, false, false, "the endpoint answered HTTP 500"},
		{http.StatusInternalServerError, `{"error":{"code":"` + strings.Repeat("x", 65) + `"}}`, false, false, "the endpoint answered HTTP 500"},
		{http.StatusUnauthorized, `{"error":{"code":"INVALID_SIGNATURE"}}`, false, false, "the endpoint answered HTTP 401"},
	} {
		status, body = c.status, c.body
		err := publish(publisher(server.URL))
		if errors.Is(err, ErrMisconfigured) != c.misconfigured || errors.Is(err, notify.ErrInvalid) != c.final || c.status < 300 && err != nil {
			t.Errorf("HTTP %d %s: %v", c.status, c.body, err)
		}
		if c.detail != "" && FailureDetail(err) != c.detail {
			t.Errorf("HTTP %d %s: detail %q, want %q", c.status, c.body, FailureDetail(err), c.detail)
		}
	}
	err := publish(publisher("http://10.255.255.1"))
	if !errors.Is(err, ErrMisconfigured) {
		t.Errorf("a private address is a misconfigured endpoint: %v", err)
	}
	if got := FailureDetail(err); got != "destination address is not publicly routable" {
		t.Errorf("a blocked address's detail: %q", got)
	}
	if got := FailureDetail(publish(publisher("http://localhost:1"))); got != "delivery failed: the destination could not be reached" {
		t.Errorf("a refused connection's detail names no network: %q", got)
	}
}

// Each endpoint's configuration digest is its own: a change to one issuer's
// endpoint leaves the default's.
func TestEachEndpointHasItsOwnDigest(t *testing.T) {
	n := &billing.NotificationsConfig{URL: "https://default.example", Issuers: []billing.NotificationsIssuer{{Issuer: "https://one.example", URL: "https://one.example/inbox"}}}
	before := digests(n)
	if len(before) != 2 || before["default"] == "" || before["issuer:https://one.example"] == "" {
		t.Fatalf("digests: %v", before)
	}
	n.Issuers[0].Secrets.SigningSecret = "rotated"
	after := digests(n)
	if after["default"] != before["default"] || after["issuer:https://one.example"] == before["issuer:https://one.example"] {
		t.Errorf("a secret's rotation changes its endpoint's digest only: %v %v", before, after)
	}
}

type noopPublisher struct{}

func (noopPublisher) Publish(context.Context, []notify.Publication, ...pgx.Tx) error { return nil }
func (noopPublisher) Withdraw(context.Context, []notify.Withdrawal, ...pgx.Tx) error { return nil }

func TestChannelsOperatorsResolvesDynamically(t *testing.T) {
	roster := []string{"  op-a ", "op-b", "op-a", "  "}
	var resolveErr error
	deployment := HostChannel(noopPublisher{}, nil, func(context.Context) ([]string, error) {
		if resolveErr != nil {
			return nil, resolveErr
		}
		return roster, nil
	})
	channels := NewChannels(nil, deployment, nil)

	box, _, ops, err := channels.Operators(context.Background(), nil)
	if err != nil || box == nil || len(ops) != 2 || ops[0] != "op-a" || ops[1] != "op-b" {
		t.Fatalf("first resolve = (%v, %v, %v), want [op-a op-b]", box, ops, err)
	}

	// Updating the live roster takes effect on the next delivery without rebuilding Channels.
	roster = []string{"op-c"}
	box, _, ops, err = channels.Operators(context.Background(), nil)
	if err != nil || box == nil || len(ops) != 1 || ops[0] != "op-c" {
		t.Fatalf("updated resolve = (%v, %v, %v), want [op-c]", box, ops, err)
	}

	// Empty or blank rosters name no operator; the inbox stays, to withdraw
	// from those who held a notice.
	roster = []string{"  ", ""}
	box, _, ops, err = channels.Operators(context.Background(), nil)
	if err != nil || box == nil || len(ops) != 0 {
		t.Fatalf("blank resolve = (%v, %v, %v), want an inbox and no operator", box, ops, err)
	}

	// Resolver errors propagate.
	resolveErr = errors.New("directory unavailable")
	if _, _, _, err := channels.Operators(context.Background(), nil); !errors.Is(err, resolveErr) {
		t.Fatalf("error resolve = %v, want %v", err, resolveErr)
	}
}
