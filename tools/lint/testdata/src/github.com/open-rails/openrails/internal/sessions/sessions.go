package sessions

import (
	_ "embed"

	"github.com/open-rails/openrails/internal/db/gen"
)

//go:embed migrations/*.sql
var migrations string // want `0001_bad.sql: set_config must be transaction-local`

const guc = "openrails.merchant_id"

const scoped = "SELECT set_config('" + guc + "', $1, true)"

const unscoped = "SELECT set_config('" + guc + "', $1, false)" // want `set_config must be transaction-local`

func statements() []string {
	return []string{
		"SET LOCAL jit = off; SET TRANSACTION ISOLATION LEVEL REPEATABLE READ",
		"SET search_path TO billing",       // want `a session-level SET`
		"Set the merchant before charging", // prose, not SQL
		"UPDATE bills SET paid = true",     // not a SET statement
		"SELECT pg_advisory_lock(1)",       // want `a session advisory lock or LISTEN needs a dialed session`
		"SELECT pg_advisory_xact_lock(1)",  // transaction-scoped
		"SELECT pg_advisory_lock(1)",       //openrails:session the migrator dials its own session
		"LISTEN " + guc,                    // want `a session advisory lock or LISTEN`
	}
}

func queries(q *gen.Queries) {
	_ = q.LockThing() // want `LockThing holds a session lock or LISTENs`
	_ = q.LockThing() //openrails:session a dialed session of its own
	_ = q.LockThingInTx()
	_ = q.RefreshTotals()
	_ = q.SetConfig(gen.SetConfigParams{Setting: guc})                 // want `SetConfig must pass IsLocal: true`
	_ = q.SetConfig(gen.SetConfigParams{Setting: guc, IsLocal: false}) // want `SetConfig must pass IsLocal: true`
	_ = q.SetConfig(gen.SetConfigParams{Setting: guc, IsLocal: true})
	_ = q.SetConfig(gen.SetConfigParams{guc, true}) // want `SetConfig must pass IsLocal: true`
}
