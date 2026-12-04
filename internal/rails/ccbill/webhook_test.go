package ccbill

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
)

// The source gate reads the merchants service's answer as it is: a live
// account stays live through the gate, so a declared source is never one of
// its senders.
func TestDeclaredSourceAdmitsOnlyAnAccountProvenNotLive(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sources := []string{"127.0.0.1/32"}
	answer := func(presence merchants.LiveRailPresence, err error) liveProbe {
		return func(context.Context) (merchants.LiveRailPresence, error) { return presence, err }
	}
	for name, tc := range map[string]struct {
		ip    string
		probe liveProbe
		want  bool
	}{
		"live account":             {"127.0.0.1", answer(merchants.LiveRailPresent, nil), false},
		"unknown":                  {"127.0.0.1", answer(merchants.LiveRailUnknown, nil), false},
		"probe failed":             {"127.0.0.1", answer(merchants.LiveRailAbsent, errors.New("store down")), false},
		"no probe":                 {"127.0.0.1", nil, false},
		"proven not live":          {"127.0.0.1", answer(merchants.LiveRailAbsent, nil), true},
		"undeclared source":        {"203.0.113.5", answer(merchants.LiveRailAbsent, nil), false},
		"ccbill's range, live":     {"64.38.212.10", answer(merchants.LiveRailPresent, nil), true},
		"ccbill's range, no probe": {"64.38.212.10", nil, true},
		"unparseable":              {"not-an-ip", answer(merchants.LiveRailAbsent, nil), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := sourceAllowed(t.Context(), logger, sources, tc.probe, tc.ip); got != tc.want {
				t.Fatalf("sourceAllowed = %v, want %v", got, tc.want)
			}
		})
	}
}

// Without a merchants service no account can be proven not live: the gate
// refuses every declared source and still admits CCBill's own ranges.
func TestSourceGateFailsClosedWithoutMerchants(t *testing.T) {
	r := New(Deps{WebhookSources: []string{"127.0.0.1/32"}})
	refusal := r.AllowSource(t.Context(), rails.WebhookRequest{RouteAccountID: "999999-0000", ClientIP: "127.0.0.1"})
	if refusal == nil || refusal.Code != billing.CodeResourceAccessDenied {
		t.Fatalf("declared source admitted without a probe: %+v", refusal)
	}
	if refusal := r.AllowSource(t.Context(), rails.WebhookRequest{RouteAccountID: "999999-0000", ClientIP: "64.38.212.10"}); refusal != nil {
		t.Fatalf("CCBill's range refused: %+v", refusal)
	}
}
