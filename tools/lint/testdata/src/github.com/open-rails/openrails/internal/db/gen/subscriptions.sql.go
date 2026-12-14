package gen

const updateSubscription = `-- name: UpdateSubscription :exec
UPDATE billing.subscriptions SET status = 'ended' WHERE id = $1
`

const updateSubscriptionAt = `-- name: UpdateSubscriptionAt :many
UPDATE billing.subscriptions SET status = $1, current_period_ends_at = $2 WHERE id = $3 RETURNING *
`

const takeoverSubscriptionToEngine = `-- name: TakeoverSubscriptionToEngine :many
UPDATE billing.subscriptions
SET collection_policy = 'engine',
    rail_subscription_id = NULL,
    card_subscription = true
WHERE id = $1 AND status = 'active'
RETURNING *
`

const endCanceledSubscriptionAccess = `-- name: EndCanceledSubscriptionAccess :many
UPDATE billing.subscriptions
SET status = 'ended',
    end_reason = COALESCE(end_reason, 'merchant'),
    cancel_at_period_end = false,
    ended_at = LEAST(COALESCE(ended_at, $2), $2)
WHERE id = $1
RETURNING *
`

const updatePendingCTE = `-- name: UpdatePendingCTE :one
WITH s AS (
    UPDATE billing.subscriptions s
    SET pending_price_id = $2,
        pending_effective_at = $3
    WHERE s.id = $1
    RETURNING s.id
)
SELECT id FROM s
`

const updateMetadataOnly = `-- name: UpdateMetadataOnly :exec
UPDATE billing.subscriptions s
SET rail_state = $2,
    updated_at = CASE WHEN status = 'ended' THEN $3 ELSE updated_at END
WHERE s.id = $1 AND s.status = 'active'
`

const insertSubscription = `-- name: InsertSubscription :exec
INSERT INTO billing.subscriptions (id) VALUES ($1)
`

const deleteSubscription = `-- name: DeleteSubscription :exec
DELETE FROM billing.subscriptions WHERE id = $1
`

const getSubscription = `-- name: GetSubscription :one
-- Note: reads rows; never UPDATE billing.subscriptions
SELECT id FROM billing.subscriptions WHERE id = $1
`

func (q *Queries) UpdateSubscription() string            { return updateSubscription }
func (q *Queries) UpdateSubscriptionAt() string          { return updateSubscriptionAt }
func (q *Queries) TakeoverSubscriptionToEngine() string  { return takeoverSubscriptionToEngine }
func (q *Queries) EndCanceledSubscriptionAccess() string { return endCanceledSubscriptionAccess }
func (q *Queries) UpdatePendingCTE() string              { return updatePendingCTE }
func (q *Queries) UpdateMetadataOnly() string            { return updateMetadataOnly }
func (q *Queries) InsertSubscription() string            { return insertSubscription }
func (q *Queries) DeleteSubscription() string            { return deleteSubscription }
func (q *Queries) GetSubscription() string               { return getSubscription }
