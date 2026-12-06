package deploymentdocs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
)

// Channel is the Postgres LISTEN/NOTIFY channel for deployment configuration
// invalidation, one per schema, bounded to PostgreSQL's 63-byte identifier cap.
func Channel(schema string) string {
	const prefix = "openrails_deployment_config:"
	channel := prefix + schema
	if len(channel) <= 63 {
		return channel
	}
	sum := sha256.Sum256([]byte(schema))
	return prefix + hex.EncodeToString(sum[:16])
}

// Announcer notifies every replica on database's schema that deployment
// configuration changed in Vault.
func Announcer(database *db.DB) func(context.Context) error {
	return func(ctx context.Context) error {
		if database == nil || database.Pool() == nil {
			return nil
		}
		return gen.New(database.Pool()).Notify(ctx, gen.NotifyParams{
			Channel: Channel(database.DataPool().Schema()),
			Payload: "reload",
		})
	}
}

// Listen subscribes to deployment configuration change notifications until ctx
// ends, triggering a background reload on every reconnect and notification.
func (c *Cache) Listen(ctx context.Context, database *db.DB, schema string) {
	if c == nil || database == nil || database.Pool() == nil || !c.source.Writable() {
		return
	}
	database.Listen(ctx, db.Listener{
		Channel: Channel(schema),
		Connected: func(context.Context) {
			c.Invalidate()
		},
		Notified: func(context.Context, string) {
			c.Invalidate()
		},
		Interrupted: func(ctx context.Context, err error) {
			c.Log.WarnContext(ctx, "deployment config: edit notifications interrupted; reconnecting", logx.Err(err))
		},
	})
}
