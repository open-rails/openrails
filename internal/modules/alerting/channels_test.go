package alerting

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type countingBody struct {
	read   int64
	closed bool
}

func (b *countingBody) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	b.read += int64(len(p))
	return len(p), nil
}

func (b *countingBody) Close() error {
	b.closed = true
	return nil
}

func TestDelivererPostCapsResponseBodyDrain(t *testing.T) {
	body := &countingBody{}
	d := &deliverer{
		http: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       body,
				}, nil
			}),
		},
	}

	status, err := d.post(context.Background(), "https://hooks.example.com/alerts", []byte(`{}`), "key-1")
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !body.closed {
		t.Fatal("expected response body to be closed")
	}
	if body.read > maxAlertResponseDrain {
		t.Fatalf("drained %d bytes, want at most %d", body.read, maxAlertResponseDrain)
	}
	if body.read != maxAlertResponseDrain {
		t.Fatalf("drained %d bytes, want %d from unbounded stream", body.read, maxAlertResponseDrain)
	}
}

func TestGenericWebhookBodyStatesFiredAtInUTC(t *testing.T) {
	// opened_at as pgx reads it: the session's zone, not UTC.
	fired := time.Date(2026, 11, 23, 9, 30, 0, 123456000, time.FixedZone("UTC+2", 2*60*60))
	body, err := shapeWebhookBody(FormatGeneric, Alert{Title: "held", Severity: SeverityCritical, Summary: "held", FiredAt: fired})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		FiredAt string `json:"fired_at"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.FiredAt != "2026-11-23T07:30:00.123456Z" {
		t.Fatalf("fired_at %q, want the same instant in UTC", got.FiredAt)
	}
}
