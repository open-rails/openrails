package gen // want package:"dialed LockThing"

const lockThing = `-- name: LockThing :exec
SELECT pg_advisory_lock($1::bigint)
`

const lockThingInTx = `-- name: LockThingInTx :exec
SELECT pg_advisory_xact_lock($1::bigint)
`

const setConfig = `-- name: SetConfig :one
SELECT set_config($1::text, $2::text, $3::boolean)::text
`

const setSearchPath = "-- name: SetSearchPath :exec\nset search_path = billing\n" // want "query SetSearchPath: a session-level SET"

const setTimeZone = "-- name: SetTimeZone :one\nSELECT set_config('TimeZone', 'UTC', false)\n" // want "query SetTimeZone: set_config must be transaction-local"

const refreshTotals = "-- name: RefreshTotals :exec\nUPDATE totals SET amount = $1; SELECT set_config('openrails.merchant_id', $2, true)\n"

type Queries struct{}

type SetConfigParams struct {
	Setting string
	IsLocal bool
}

func (q *Queries) LockThing() error                    { return nil }
func (q *Queries) LockThingInTx() error                { return nil }
func (q *Queries) SetConfig(arg SetConfigParams) error { return nil }
func (q *Queries) SetSearchPath() error                { return nil }
func (q *Queries) SetTimeZone() error                  { return nil }
func (q *Queries) RefreshTotals() error                { return nil }
