package gen

const updateSubscription = `-- name: UpdateSubscription :exec
UPDATE billing.subscriptions SET status = 'ended' WHERE id = $1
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

func (q *Queries) UpdateSubscription() string { return updateSubscription }
func (q *Queries) InsertSubscription() string { return insertSubscription }
func (q *Queries) DeleteSubscription() string { return deleteSubscription }
func (q *Queries) GetSubscription() string    { return getSubscription }
