package openrails

import (
	"context"
	"iter"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/sdktransport"
)

// UsageSessions is usage billed by time: sessions that run at a rate until
// stopped, named by the host's reference.
type UsageSessions struct{ c *Client }

// UsageSessions is the handle's usage-session operations.
func (c *Client) UsageSessions() UsageSessions { return UsageSessions{c} }

// Start starts a usage session, or answers the one its reference names with the
// same terms. On a handle derived with embedded.WithTx it joins the host's
// transaction.
func (g UsageSessions) Start(ctx context.Context, params billing.StartUsageSessionParams) (*billing.UsageSession, error) {
	return call[*billing.UsageSession](ctx, g.c, sdktransport.RouteStartCharge, nil, "", params)
}

// Stop stops a usage session and posts the rest of it. On a handle derived with
// embedded.WithTx it joins the host's transaction.
func (g UsageSessions) Stop(ctx context.Context, reference string, params billing.StopUsageSessionParams) (*billing.UsageSession, error) {
	return call[*billing.UsageSession](ctx, g.c, sdktransport.RouteStopCharge, []string{reference}, "", params)
}

// Get reads a usage session: what it has charged so far.
func (g UsageSessions) Get(ctx context.Context, reference string) (*billing.UsageSession, error) {
	return call[*billing.UsageSession](ctx, g.c, "GET /v1/usage-sessions/{reference}", []string{reference}, "", nil)
}

// List lists usage sessions, newest first: params.Depleted finds those to stop.
func (g UsageSessions) List(ctx context.Context, params billing.UsageSessionListParams) iter.Seq2[billing.UsageSession, error] {
	return paged[billing.UsageSessionListParams, billing.UsageSession](ctx, g.c, "GET /v1/usage-sessions", &params, &params.Cursor)
}

// Usage is the merchant's usage events, sent in batches. A Gate sends its
// own, with its decisions; this is for usage no gate admits.
type Usage struct{ c *Client }

// Usage is the handle's usage event operations.
func (c *Client) Usage() Usage { return Usage{c} }

// Create sends a batch of usage events (billing.UsageEvent), all of them or
// none, answering the refused ones by index. An event is its source and id:
// one sent again counts once and is answered as its first copy was, so a
// retry of a batch whose answer was lost is safe; an event with no id is
// given one, and its retry counts again.
func (g Usage) Create(ctx context.Context, params billing.CreateUsageEventsParams) (*billing.CreateUsageEventsResult, error) {
	return call[*billing.CreateUsageEventsResult](ctx, g.c, "POST /v1/usage/events", nil, "", params)
}

// QueryMeter aggregates a meter's deduplicated raw usage events over
// [params.From, params.To), grouped by declared dimensions (and optionally
// "customer_id"), filtered on declared dimensions or customer, and optionally
// bucketed by params.Interval in params.Timezone.
func (g Usage) QueryMeter(ctx context.Context, key string, params billing.QueryMeterParams) (*billing.MeterQueryResult, error) {
	return call[*billing.MeterQueryResult](ctx, g.c, "POST /v1/meters/{key}/query", []string{key}, "", params)
}

// The gate's own calls.

func (c *Client) syncUsage(ctx context.Context, params billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	return call[*billing.SyncUsageResult](ctx, c, "POST /v1/usage/sync", nil, "", params)
}

func (c *Client) customerAllowances(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerAllowance], error) {
	return call[billing.ListPage[billing.CustomerAllowance]](ctx, c, "GET /v1/customers/{customer_id}/allowances", []string{customer.String()}, "", nil)
}

func (c *Client) consume(ctx context.Context, params billing.AdmitParams) (*billing.Reservation, error) {
	return call[*billing.Reservation](ctx, c, "POST /v1/reservations", nil, params.RequestID, params)
}

func (c *Client) reverseConsumption(ctx context.Context, id billing.ReservationID) (*billing.Reservation, error) {
	return call[*billing.Reservation](ctx, c, "POST /v1/reservations/{id}/reverse", []string{id.String()}, "", nil)
}
