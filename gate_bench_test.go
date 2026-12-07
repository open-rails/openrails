package openrails

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/merchant"
)

// benchViews answers syncs as a server that funds every customer, after
// latency: each view asked with its customer's balance, allowance set and
// pricing, encoded once a customer, so the process spends its time as a
// gate's does.
type benchViews struct {
	merchant billing.MerchantID
	latency  time.Duration
	mu       sync.Mutex
	parts    map[billing.CustomerID][3]json.RawMessage
	syncs    int
}

func (f *benchViews) RoundTrip(r *http.Request) (*http.Response, error) {
	var p struct {
		SessionID billing.GateSessionID `json:"session_id"`
		Views     []billing.ViewParams  `json:"views"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		return nil, err
	}
	time.Sleep(f.latency)
	var sets, views, pricing bytes.Buffer
	seen := map[billing.CustomerID]bool{}
	f.mu.Lock()
	f.syncs++
	for i, vp := range p.Views {
		parts := f.partsLocked(vp.CustomerID)
		if i > 0 {
			sets.WriteByte(',')
		}
		sets.Write(parts[0])
		if !seen[vp.CustomerID] {
			seen[vp.CustomerID] = true
			if views.Len() > 0 {
				views.WriteByte(',')
				pricing.WriteByte(',')
			}
			views.Write(parts[1])
			pricing.Write(parts[2])
		}
	}
	f.mu.Unlock()
	stream, err := json.Marshal(billing.GateSession{ID: p.SessionID, ExpiresAt: time.Now().Add(10 * time.Second).UTC()})
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	body.WriteString(`{"session":` + string(stream) + `,"gates":1,"refused":[],"views":[`)
	body.Write(views.Bytes())
	body.WriteString(`],"allowance_sets":[`)
	body.Write(sets.Bytes())
	body.WriteString(`],"refused_views":[],"pricing":[`)
	body.Write(pricing.Bytes())
	body.WriteString(`]}`)
	h := http.Header{"Content-Type": {"application/json"}}
	h.Set(merchant.BoundHeader, f.merchant.String())
	return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(&body), ContentLength: int64(body.Len()), Request: r}, nil
}

func (f *benchViews) partsLocked(c billing.CustomerID) [3]json.RawMessage {
	if parts, ok := f.parts[c]; ok {
		return parts
	}
	big := catalog.FormatDecimal(1_000_000_000_000, 6)
	set, _ := json.Marshal(billing.AllowanceSet{CustomerID: c, Currency: "USD", Allowances: []string{catalog.BalanceAllowance}, SpendRates: map[string]float64{},
		CreditLine: "0", BalanceDenyCode: billing.DenyInsufficientBalance})
	view, _ := json.Marshal(billing.View{CustomerID: c, Currency: "USD", AsOf: time.Now().UTC(), Allowances: []billing.ViewAllowance{{Allowance: catalog.BalanceAllowance, Unit: "USD",
		Overage: catalog.OverageRefuse, Overrun: catalog.OverrunRequireEstimate, Capacity: big, Used: "0", Held: "0", Remaining: big, DrainPerHour: "0"}}})
	pricing, _ := json.Marshal(billing.ViewPricing{CustomerID: c, Currency: "USD", EventType: "work", Counts: []billing.ViewCount{},
		MeteredPrices: []billing.ViewMeteredPrice{{Currency: "USD", Meter: "work", EventType: "work", ValueProperty: "units", Aggregation: catalog.AggregationSum,
			Price: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: catalog.FormatDecimal(1000, 6), DivideBy: 1}}}},
		PriceBounds: []billing.PriceBound{{Meter: "work", UnitAmount: catalog.FormatDecimal(1000, 6), DivideBy: catalog.FormatQuantity(catalog.Unit), PackageSize: catalog.FormatQuantity(1)}}})
	parts := [3]json.RawMessage{set, view, pricing}
	f.parts[c] = parts
	return parts
}

// BenchmarkGateWarmDecisions offers warm decisions at a hot gate process's
// rate (each one captured after its work) while syncs answer up to a
// thousand views each, and reports their latency. Run it with GOMAXPROCS=2,
// as the load world's gate processes.
func BenchmarkGateWarmDecisions(b *testing.B) {
	const (
		customers = 2500
		rate      = 4000
		workMean  = 100 * time.Millisecond
	)
	f := &benchViews{merchant: billing.MerchantID(uuid.New()), latency: 200 * time.Millisecond, parts: map[billing.CustomerID][3]json.RawMessage{}}
	remote, err := NewRemote("https://openrails.test", RemoteOptions{Credentials: map[billing.MerchantID]RemoteCredential{f.merchant: {APIKey: "bench-key"}}, HTTPClient: &http.Client{Transport: f}})
	if err != nil {
		b.Fatal(err)
	}
	c, err := remote.Merchant(f.merchant)
	if err != nil {
		b.Fatal(err)
	}
	gate, err := NewGate(c, GateDeps{})
	if err != nil {
		b.Fatal(err)
	}
	defer closeBenchGate(b, gate)
	ids := make([]billing.CustomerID, customers)
	var wg sync.WaitGroup
	for i := range ids {
		ids[i] = billing.CustomerID(uuid.New())
		wg.Go(func() {
			t, err := gate.Admit(b.Context(), work(ids[i], "warm-"+uuid.NewString(), 1))
			if err != nil {
				b.Error(err)
				return
			}
			_ = t.Release(b.Context())
		})
	}
	wg.Wait()

	lat := make([]time.Duration, b.N)
	interval := time.Second / rate
	b.ResetTimer()
	next := time.Now()
	for i := range b.N {
		next = next.Add(interval)
		if d := time.Until(next); d > 0 {
			time.Sleep(d)
		}
		wg.Go(func() {
			customer := ids[rand.IntN(len(ids))]
			start := time.Now()
			t, err := gate.Admit(b.Context(), work(customer, uuid.NewString(), 1+rand.Int64N(300)))
			lat[i] = time.Since(start)
			if err != nil || !t.Allowed() {
				b.Errorf("admit: %v %v", err, t.Refusal())
				return
			}
			time.Sleep(min(time.Duration(rand.ExpFloat64()*float64(workMean)), 10*workMean))
			if err := t.Capture(b.Context(), nil); err != nil {
				b.Error(err)
			}
		})
	}
	wg.Wait()
	b.StopTimer()
	slices.Sort(lat)
	at := func(q float64) float64 {
		return float64(lat[min(len(lat)-1, int(q*float64(len(lat))))]) / float64(time.Microsecond)
	}
	b.ReportMetric(at(0.5), "p50-µs")
	b.ReportMetric(at(0.99), "p99-µs")
	b.ReportMetric(at(0.999), "p99.9-µs")
	b.ReportMetric(float64(lat[len(lat)-1])/float64(time.Microsecond), "max-µs")
	f.mu.Lock()
	b.ReportMetric(float64(f.syncs), "syncs")
	f.mu.Unlock()
}

func closeBenchGate(b *testing.B, g *Gate) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := g.Close(ctx); err != nil {
		b.Log(err)
	}
}
