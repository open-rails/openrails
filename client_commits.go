package openrails

import (
	"context"
	"iter"

	"github.com/open-rails/openrails/billing"
)

// Commits manages prepaid credit commitments and postpaid minimum spend
// commitments (MARCs) with installment schedules and rollover policies.
type Commits struct{ c *Client }

// Commits is the handle's prepaid and postpaid commit operations.
func (c *Client) Commits() Commits { return Commits{c} }

// Create creates a prepaid or postpaid commit with an installment schedule.
// Pass WithIdempotencyKey so retries replay the original commit.
func (g Commits) Create(ctx context.Context, params billing.CreateCommitParams, opts ...CallOption) (*billing.Commit, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.Commit](ctx, g.c, "POST /v1/commits", nil, key, params)
}

// Get reads one commit and its ordered installment tranches.
func (g Commits) Get(ctx context.Context, id billing.CommitID) (*billing.Commit, error) {
	return call[*billing.Commit](ctx, g.c, "GET /v1/commits/{id}", []string{id.String()}, "", nil)
}

// List lists the merchant's commits, newest first.
func (g Commits) List(ctx context.Context, params billing.CommitListParams) iter.Seq2[billing.Commit, error] {
	return paged[billing.CommitListParams, billing.Commit](ctx, g.c, "GET /v1/commits", &params, &params.Cursor)
}

// Cancel cancels future scheduled installments of a commit while keeping
// already issued invoices and minted credit grants intact.
func (g Commits) Cancel(ctx context.Context, id billing.CommitID, params billing.CancelCommitParams) (*billing.Commit, error) {
	return call[*billing.Commit](ctx, g.c, "POST /v1/commits/{id}/cancel", []string{id.String()}, "", params)
}
