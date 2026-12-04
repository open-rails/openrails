package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/migrate"
)

// attachEventStore migrates the event store's database (with
// Database.SkipMigrations, checks it) and matches its identity with the one
// this database recorded, recording it on first attach. Another identity is
// an empty or different ClickHouse under a database that has used one:
// refused.
func attachEventStore(ctx context.Context, cfg *billing.Config, database *db.DB, conn driver.Conn, logger *slog.Logger) (*eventstore.Store, error) {
	store, err := eventstore.Open(ctx, conn, config.ClickHouseDatabase(cfg), eventstore.Options{Validate: cfg.Database.SkipMigrations, Logger: logger, EventsKeptDays: config.EventsKeptDays(cfg),
		Serialize: migrate.ClickHouseLock(database.SessionDialConfig(), config.ClickHouseDatabase(cfg))})
	if err != nil {
		return nil, err
	}
	recorded, err := database.GenDirectory().AttachEventStore(ctx, store.ID())
	if errors.Is(err, pgx.ErrNoRows) {
		// A replica recorded it after this statement's snapshot: read it now.
		recorded, err = database.GenDirectory().AttachEventStore(ctx, store.ID())
	}
	if err != nil {
		return nil, fmt.Errorf("record the event store's identity: %w", err)
	}
	if recorded != store.ID() {
		return nil, fmt.Errorf("openrails: ClickHouse database %s is event store %s, but this database's usage is in event store %s: "+
			"Deps.ClickHouse names an empty or different ClickHouse; restore that one, or attach this one with openrails usage attach", config.ClickHouseDatabase(cfg), store.ID(), recorded)
	}
	return store, nil
}

// RequireEventStore distinguishes an unconfigured store from an outage.
func (r *Runtime) RequireEventStore(what string) error {
	if r != nil && r.EventStore != nil {
		return r.EventStore.Availability()
	}
	return eventstore.Required(what)
}

// ReportDormantUsage names, in one line and an incident per merchant, the
// metered prices a deployment without an event store keeps: they price
// nothing until one is attached, which resolves the incidents. Meters and
// limits need none.
func (r *Runtime) ReportDormantUsage(ctx context.Context) {
	if r == nil || r.DB == nil {
		return
	}
	rows, err := r.DB.GenDirectory().ListUsageCatalogObjects(ctx)
	if err != nil {
		r.Log.WarnContext(ctx, "event store: cannot list the usage catalog objects without a store", logx.Err(err))
		return
	}
	if len(rows) == 0 {
		return
	}
	if r.EventStore != nil {
		// A store attached: what was dormant serves again.
		for _, row := range rows {
			_, _ = incidents.Resolve(ctx, r.DB.GenDirectory(), row.MerchantID, incidents.ConfigInvalid, nil, eventstore.DormantUsage)
		}
		return
	}
	var prices int64
	merchants := make([]string, 0, len(rows))
	for _, row := range rows {
		prices += row.Objects
		merchants = append(merchants, row.MerchantID.String())
	}
	r.Log.WarnContext(ctx, "no event store (Deps.ClickHouse): these merchants' metered prices are dormant",
		"merchants", len(merchants), "merchant_ids", strings.Join(merchants[:min(5, len(merchants))], ","), "metered_prices", prices)
	for _, id := range merchants {
		mid := billing.MerchantID(uuid.MustParse(id))
		err := r.DB.RunInMerchantScope(ctx, mid, "dormant usage incident", func(ctx context.Context) error {
			return r.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return recordDormantUsage(ctx, gen.New(tx), mid)
			})
		})
		if err != nil {
			r.Log.WarnContext(ctx, "event store: cannot record the dormant usage incident", logx.Err(err), "merchant_id", id)
		}
	}
}

// recordDormantUsage opens the merchant's incident naming its dormant metered
// prices.
func recordDormantUsage(ctx context.Context, q *gen.Queries, mid billing.MerchantID) error {
	prices, err := q.CountMerchantUsageCatalog(ctx, mid.UUID())
	if err != nil {
		return err
	}
	if prices == 0 {
		_, err := incidents.Resolve(ctx, q, mid.UUID(), incidents.ConfigInvalid, nil, eventstore.DormantUsage)
		return err
	}
	action := fmt.Sprintf("The catalog keeps %d metered prices, which price nothing: the deployment has no event store (Deps.ClickHouse). "+
		"Attach the event store to price usage again.", prices)
	evidence, err := json.Marshal(map[string]int64{"metered_prices": prices})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: mid.UUID(), Type: incidents.ConfigInvalid, Subject: eventstore.DormantUsage,
		Severity: incidents.Medium, Action: action, Evidence: evidence})
	return err
}

// AttachEventStore records store as the database's event store in place of
// the one it recorded: an empty or different ClickHouse. The new store has
// none of the old one's history, limit counts or usage not yet posted, and a
// period that posted usage reads as behind until its totals pass the
// positions (usage.store_behind_postings).
func AttachEventStore(ctx context.Context, database *db.DB, store *eventstore.Store) error {
	return database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		recorded, err := q.LockEventStore(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			_, err = q.AttachEventStore(ctx, store.ID())
			return err
		}
		if err != nil || recorded == store.ID() {
			return err
		}
		return q.ReattachEventStore(ctx, gen.ReattachEventStoreParams{StoreID: store.ID(), Now: time.Now().UTC()})
	})
}
