//go:build integration

package critical_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

// pricedPlan prices inference per compute unit in USD and gives every
// customer two monthly allowances of it: a view of its balance, two
// allowance lines and one metered price is about 2.6 KB, so a thousand views
// answer about 2.5 MiB, past the client's general 1 MiB and within one reply.
const pricedPlan = `schema_version: 1
meters:
  inference-compute: {event_type: inference.request, value_property: compute_units, aggregation: sum}
  inference-monthly-1: {event_type: inference.request, value_property: compute_units, aggregation: sum}
  inference-monthly-2: {event_type: inference.request, value_property: compute_units, aggregation: sum}
allowances:
  inference-monthly-1: {meter: inference-monthly-1, amount: "1000000", usage_period: {interval: "1 month"}}
  inference-monthly-2: {meter: inference-monthly-2, amount: "1000000", usage_period: {interval: "1 month"}}
products:
  usage-inference:
    display_name: Usage inference
    prices:
      inference-compute:
        kind: metered
        currency: USD
        metered:
          meter: inference-compute
          pricing: {model: per_unit, per_unit: {unit_amount: '0.001 USD'}}
`

// linesPlan gives every customer twelve allowances on the work its gate
// admits, each on a meter of its own: a view of about 9 KB, so fewer than
// billing.MaxSyncViews fit in one reply.
func linesPlan() string {
	var meters, allowances strings.Builder
	for i := 1; i <= 12; i++ {
		interval := "1 week"
		if i > 6 {
			interval = "1 month"
		}
		fmt.Fprintf(&meters, "  work-%02d: {event_type: work, value_property: units, aggregation: sum}\n", i)
		fmt.Fprintf(&allowances, "  allowance-%02d: {meter: work-%02d, amount: \"1000000\", usage_period: {interval: %q}}\n", i, i, interval)
	}
	return "schema_version: 1\nmeters:\n" + meters.String() + "allowances:\n" + allowances.String() + `products:
  metered:
    display_name: Metered
    prices:
      work:
        kind: metered
        currency: USD
        metered:
          meter: work-01
          pricing: {model: dynamic}
`
}

// syncSeen is what one sync asked for and what its reply answered.
type syncSeen struct {
	asked, answered, bytes int
}

// watchReplies records every sync of wire.
func watchReplies(wire *gateWire) func() []syncSeen {
	var mu sync.Mutex
	var seen []syncSeen
	wire.watch = func(p billing.SyncUsageParams, out *billing.SyncUsageResult, bytes int) bool {
		s := syncSeen{asked: len(p.Views), bytes: bytes}
		for _, set := range out.AllowanceSets {
			if set != nil {
				s.answered++
			}
		}
		mu.Lock()
		seen = append(seen, s)
		mu.Unlock()
		return false
	}
	return func() []syncSeen {
		mu.Lock()
		defer mu.Unlock()
		return append([]syncSeen(nil), seen...)
	}
}

// admitCold admits one request of each customer at once, all asking for
// their views while a remote gate's first sync is held (wire, nil for an
// embedded gate), and fails the test on any that is not allowed.
func admitCold(t *testing.T, g *openrails.Gate, wire *gateWire, customers []billing.CustomerID, params func(billing.CustomerID, int) billing.AdmitParams) {
	t.Helper()
	var hold *syncHold
	if wire != nil {
		hold = wire.holdSync(t)
	}
	errs := make(chan error, len(customers))
	admit := func(i int) {
		ticket, err := g.Admit(t.Context(), params(customers[i], i))
		switch {
		case err != nil:
			errs <- fmt.Errorf("request %d: %w", i, err)
		case !ticket.Allowed():
			errs <- fmt.Errorf("request %d refused: %+v", i, ticket.Refusal())
		default:
			errs <- ticket.Release(t.Context())
		}
	}
	go admit(0)
	if hold != nil {
		hold.wait(t)
	}
	for i := 1; i < len(customers); i++ {
		go admit(i)
	}
	if hold != nil {
		hold.free()
	}
	for range customers {
		require.NoError(t, <-errs)
	}
}

func TestGateSyncReply(t *testing.T) {
	t.Run("OR-J23-S182/a-sync-answering-a-thousand-priced-views-past-1-MiB-is-read-whole", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, pricedPlan)
		customers := make([]billing.CustomerID, billing.MaxSyncViews)
		var grants []billing.CreateWalletGrantParams
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
			grants = append(grants, billing.CreateWalletGrantParams{CustomerID: customers[i], Currency: "USD", Amount: decUSD(1_000_000), Source: "critical", SourceID: "fund-" + customers[i].String()})
		}
		for i := 0; i < len(grants); i += billing.MaxBatchItems {
			_, err := a.alpha.Customers().Credit(t.Context(), grants[i:min(i+billing.MaxBatchItems, len(grants))])
			require.NoError(t, err)
		}
		client, wire := gateRemote(t, a)
		seen := watchReplies(wire)
		g := newGate(t, client, openrails.GateDeps{})
		admitCold(t, g, wire, customers, func(c billing.CustomerID, i int) billing.AdmitParams {
			return billing.AdmitParams{RequestID: fmt.Sprintf("priced-%d", i), CustomerID: c, Invoker: c.String(), Currency: "USD",
				Usage: &billing.UsageEstimate{EventType: "inference.request", Properties: billing.UsageProperties{"compute_units": 1}}}
		})
		largest := 0
		for _, s := range seen() {
			require.LessOrEqual(t, s.bytes, billing.MaxSyncResponseBytes)
			largest = max(largest, s.bytes)
		}
		require.Greater(t, largest, 1<<20, "the views one sync asked for answered past the client's general 1 MiB")
	})

	t.Run("OR-J23-S183/views-past-the-reply-bound-arrive-over-the-next-syncs", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, linesPlan())
		customers := make([]billing.CustomerID, billing.MaxSyncViews)
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
		}
		client, wire := gateRemote(t, a)
		seen := watchReplies(wire)
		g := newGate(t, client, openrails.GateDeps{})
		admitCold(t, g, wire, customers, func(c billing.CustomerID, i int) billing.AdmitParams {
			return gateWork(c, fmt.Sprintf("lines-%d", i), 1)
		})
		bounded := false
		for _, s := range seen() {
			require.LessOrEqual(t, s.bytes, billing.MaxSyncResponseBytes)
			// A view that did not fit left the reply within one view of
			// the bound.
			bounded = bounded || s.answered < s.asked && s.bytes > billing.MaxSyncResponseBytes-(64<<10)
		}
		require.True(t, bounded, "a sync's views outgrew one reply: %+v", seen())

		// An embedded gate is answered the same views, never past a bound
		// it does not read through.
		embedded := newGate(t, a.alpha, openrails.GateDeps{})
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
		}
		admitCold(t, embedded, nil, customers, func(c billing.CustomerID, i int) billing.AdmitParams {
			return gateWork(c, fmt.Sprintf("embedded-%d", i), 1)
		})
	})
}
