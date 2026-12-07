package openrails

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/merchant"
)

func work(customer billing.CustomerID, id string, units int64) billing.AdmitParams {
	return billing.AdmitParams{
		RequestID:  id,
		CustomerID: customer,
		Invoker:    customer.String(),
		Currency:   "USD",
		Usage:      &billing.UsageEstimate{EventType: "work", Properties: billing.UsageProperties{"units": units}},
	}
}

func TestGatePublicContractOverHTTP(t *testing.T) {
	if _, err := NewGate(nil, GateDeps{}); err == nil {
		t.Fatal("NewGate(nil) expected error")
	}

	mid := billing.MerchantID(uuid.New())
	customer := billing.CustomerID(uuid.New())
	var syncCalls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(merchant.BoundHeader, mid.String())
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/usage/sync":
			syncCalls++
			var p billing.SyncUsageParams
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			res := billing.SyncUsageResult{
				Session:       billing.GateSession{ID: p.SessionID, ExpiresAt: time.Now().Add(10 * time.Second).UTC()},
				Gates:         1,
				Refused:       []billing.UsageEventRefusal{},
				Views:         []billing.View{},
				AllowanceSets: []*billing.AllowanceSet{},
				Pricing:       []billing.ViewPricing{},
			}
			for _, vp := range p.Views {
				res.AllowanceSets = append(res.AllowanceSets, &billing.AllowanceSet{
					CustomerID:      vp.CustomerID,
					Currency:        vp.Currency,
					Allowances:      []string{"quota"},
					BalanceDenyCode: billing.DenyInsufficientBalance,
				})
				res.Views = append(res.Views, billing.View{
					CustomerID: vp.CustomerID,
					Currency:   vp.Currency,
					AsOf:       time.Now().UTC(),
					Allowances: []billing.ViewAllowance{{
						Allowance: "quota",
						Meter:     "work",
						Unit:      "units",
						Overage:   catalog.OverageRefuse,
						Overrun:   catalog.OverrunRequireEstimate,
						Capacity:  catalog.FormatDecimal(100*catalog.Unit, catalog.UnitScale),
						Used:      "0",
						Held:      "0",
						Remaining: catalog.FormatDecimal(100*catalog.Unit, catalog.UnitScale),
					}},
				})
				res.Pricing = append(res.Pricing, billing.ViewPricing{
					CustomerID: vp.CustomerID,
					Currency:   vp.Currency,
					EventType:  "work",
					Unpriced:   true,
					Counts: []billing.ViewCount{{
						Allowance:     "quota",
						Meter:         "work",
						EventType:     "work",
						ValueProperty: "units",
						Aggregation:   catalog.AggregationSum,
					}},
				})
			}
			_ = json.NewEncoder(w).Encode(res)
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	remote, err := NewRemote(srv.URL, RemoteOptions{
		Credentials: map[billing.MerchantID]RemoteCredential{mid: {APIKey: "test-key"}},
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}
	defer func() { _ = remote.Close(t.Context()) }()

	client, err := remote.Merchant(mid)
	if err != nil {
		t.Fatalf("Merchant: %v", err)
	}

	g, err := NewGate(client, GateDeps{})
	if err != nil {
		t.Fatalf("NewGate: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	ticket, err := g.Admit(t.Context(), work(customer, "req-1", 10))
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if !ticket.Allowed() || ticket.Refusal() != nil {
		t.Fatalf("expected allowed ticket, got refusal %+v", ticket.Refusal())
	}
	if err := ticket.Capture(t.Context(), &billing.CaptureUsage{Properties: billing.UsageProperties{"units": int64(10)}}); err != nil {
		t.Fatalf("Capture: %v", err)
	}

	refused, err := g.Admit(t.Context(), work(customer, "req-too-big", 1000))
	if err != nil {
		t.Fatalf("Admit oversized: %v", err)
	}
	if refused.Allowed() || refused.Refusal() == nil || refused.Refusal().DenyCode != billing.DenyAllowanceExhausted {
		t.Fatalf("expected allowance_exhausted refusal, got allowed=%v refusal=%+v", refused.Allowed(), refused.Refusal())
	}

	lines, err := g.Allowances(t.Context(), customer)
	if err != nil {
		t.Fatalf("Allowances: %v", err)
	}
	if len(lines) != 1 || lines[0].Allowance != "quota" {
		t.Fatalf("Allowances = %+v, want quota line", lines)
	}

	if err := g.Record(t.Context(), billing.UsageEvent{CustomerID: customer, EventType: "work", Properties: billing.UsageProperties{"units": int64(1)}}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := g.Flush(t.Context()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if syncCalls == 0 {
		t.Fatal("expected sync calls over HTTP")
	}
	if !errors.Is(ErrUnavailable, billing.ErrUnreachable) {
		t.Fatal("ErrUnavailable must wrap billing.ErrUnreachable")
	}

	// Verify unreachable gate calls wrap both openrails.ErrUnavailable and billing.ErrUnreachable.
	downSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(merchant.BoundHeader, mid.String())
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer downSrv.Close()
	downRemote, err := NewRemote(downSrv.URL, RemoteOptions{
		Credentials: map[billing.MerchantID]RemoteCredential{mid: {APIKey: "test-key"}},
		HTTPClient:  downSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewRemote down: %v", err)
	}
	defer func() { _ = downRemote.Close(t.Context()) }()
	downClient, err := downRemote.Merchant(mid)
	if err != nil {
		t.Fatalf("Merchant down: %v", err)
	}
	downGate, err := NewGate(downClient, GateDeps{})
	if err != nil {
		t.Fatalf("NewGate down: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = downGate.Close(ctx)
	}()
	_, err = downGate.Admit(t.Context(), work(customer, "req-down", 1))
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, billing.ErrUnreachable) {
		t.Fatalf("downGate.Admit err = %v, want ErrUnavailable + ErrUnreachable", err)
	}
}

func TestNilTicketCaptureReturnsInvalidParamWithoutPanic(t *testing.T) {
	var nilTicket *Ticket
	for _, tc := range []struct {
		name  string
		usage *billing.CaptureUsage
	}{
		{name: "nil usage", usage: nil},
		{name: "non-nil usage", usage: &billing.CaptureUsage{EventType: "work", Properties: billing.UsageProperties{"units": int64(5)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := nilTicket.Capture(t.Context(), tc.usage)
			var se *billing.StatusError
			if !errors.As(err, &se) {
				t.Fatalf("(*Ticket)(nil).Capture err = %v, want *billing.StatusError", err)
			}
			if se.Code != billing.CodeInvalidParam || se.Param == nil || *se.Param != "request_id" {
				t.Fatalf("(*Ticket)(nil).Capture status = %+v, want code=%q param=%q", se, billing.CodeInvalidParam, "request_id")
			}
		})
	}
}
