package openrails

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
)

// padded answers every request with body padded with spaces to size bytes.
type padded struct {
	merchant billing.MerchantID
	body     string
	size     int
}

func (p *padded) RoundTrip(req *http.Request) (*http.Response, error) {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set(merchant.BoundHeader, p.merchant.String())
	body := p.body + strings.Repeat(" ", max(0, p.size-len(p.body)))
	return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func paddedClient(t *testing.T, p *padded) *Client {
	t.Helper()
	p.merchant = billing.MerchantID(uuid.New())
	remote, err := NewRemote("https://openrails.test", RemoteOptions{Credentials: map[billing.MerchantID]RemoteCredential{p.merchant: {APIKey: "key"}},
		HTTPClient: &http.Client{Transport: p}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := remote.Merchant(p.merchant)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A stream's sync is read up to billing.MaxSyncResponseBytes, every other
// route up to 1 MiB; a longer answer is ErrResponseTooLarge, never
// ErrUnreachable.
func TestRemoteReadsEachRouteUpToItsLimit(t *testing.T) {
	sync := `{"stream":{"id":"ust_01938f3e-6d6c-7b2a-9a4e-0c5f0e6f7a81","expires_at":"2026-01-01T00:00:00Z"},"refused":[],"views":[],"allowance_sets":[],"refused_views":[],"pricing":[],"gates":1}`
	for _, c := range []struct {
		name   string
		size   int
		call   func(*Client) error
		tooBig bool
	}{
		{"a sync past 1 MiB", 2 << 20, syncCall, false},
		{"a sync at its limit", billing.MaxSyncResponseBytes, syncCall, false},
		{"a sync past its limit", billing.MaxSyncResponseBytes + 1, syncCall, true},
		{"another route at 1 MiB", 1 << 20, allowancesCall, false},
		{"another route past 1 MiB", 1<<20 + 1, allowancesCall, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := sync
			if strings.HasPrefix(c.name, "another") {
				body = `{"data":[],"next_cursor":null}`
			}
			err := c.call(paddedClient(t, &padded{body: body, size: c.size}))
			switch {
			case !c.tooBig && err != nil:
				t.Fatalf("read %d bytes: %v", c.size, err)
			case c.tooBig && !errors.Is(err, billing.ErrResponseTooLarge):
				t.Fatalf("read %d bytes: %v, want ErrResponseTooLarge", c.size, err)
			case c.tooBig && errors.Is(err, billing.ErrUnreachable):
				t.Fatalf("an answer too long to read is %v, not unreachable", err)
			}
		})
	}
}

func syncCall(c *Client) error {
	_, err := c.syncUsage(context.Background(), billing.SyncUsageParams{SessionID: billing.GateSessionID(uuid.Must(uuid.NewV7()))})
	return err
}

func allowancesCall(c *Client) error {
	_, err := c.customerAllowances(context.Background(), billing.CustomerID(uuid.New()))
	return err
}
