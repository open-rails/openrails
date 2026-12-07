package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/replicaset"
)

// JoinReplicaSet registers this process in the database's replica set with
// what it shares with the others (declarations are Config.Merchants as
// served), logs what it differs from the live ones on, and keeps its row
// fresh until Close.
func (r *Runtime) JoinReplicaSet(ctx context.Context, declarations []billing.MerchantDeclaration) {
	if r == nil || r.DB == nil {
		return
	}
	var vault, store string
	if mount := config.MerchantConfigKVMount(r.Config); mount != "" {
		vault = "vault:" + mount + "/" + strings.Trim(strings.TrimSpace(r.Config.Vault.ScopePrefix), "/")
	}
	if r.EventStore != nil {
		store = r.EventStore.ID().String()
	}
	m := replicaset.NewMember(replicaset.Config{Declarations: declarations, VaultSource: vault, Redis: r.RedisClient, EventStore: store, PublicURL: r.Config.PublicURL, Log: r.Log})
	r.replica = m
	q := r.DB.GenDirectory()
	if err := m.Beat(ctx, q); err != nil {
		r.Log.WarnContext(ctx, "replica set: cannot register; retrying in the background", logx.Err(err))
	} else if live, err := q.ListLiveReplicas(ctx); err == nil {
		if diffs := m.Differences(live); len(diffs) > 0 {
			r.Log.ErrorContext(ctx, fmt.Sprintf("replica set: this process differs from the others running OpenRails on this database; once that lasts %s, every provider write that depends on it waits", replicaset.Settle),
				"differs_on", strings.Join(diffs, "; "), "replica", m.ID.String())
		} else if n := replicaset.UnconfiguredRedisReplicas(live); n > 1 {
			r.Log.WarnContext(ctx, "replica set: multiple replicas share this billing database without Redis; rate limits, abuse state, and gateway 429 backoffs stay local to each replica (writes are not held)",
				"replicas_without_redis", n, "replica", m.ID.String(), "remediation", "configure redis.url (or Deps.Redis embedded) on every replica, or run a single replica")
		}
	}
	r.Go("replica set heartbeat", func(ctx context.Context) { m.Run(ctx, q) })
}

// DeclareToReplicaSet reports the merchants this process serves from documents
// it read after New, by slug (a standalone server's boot manifest), and beats
// at once so the others compare them.
func (r *Runtime) DeclareToReplicaSet(ctx context.Context, docs map[string]billing.MerchantDocument) {
	if r == nil || r.replica == nil || r.DB == nil || len(docs) == 0 {
		return
	}
	r.replica.Declare(docs)
	if err := r.replica.Beat(ctx, r.DB.GenDirectory()); err != nil {
		r.Log.WarnContext(ctx, "replica set: cannot report the declared merchants; the next heartbeat does", logx.Err(err))
	}
}

// leaveReplicaSet deletes this process's row once its heartbeat stopped.
func (r *Runtime) leaveReplicaSet() {
	if r.replica == nil || r.DB == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.replica.Leave(ctx, r.DB.GenDirectory()); err != nil {
		r.Log.WarnContext(ctx, "replica set: cannot leave; the row lapses in 10 minutes", logx.Err(err))
	}
}

// ReplicaSetCheck is the openrails_replicas probe: it fails while the live
// replicas disagree on what this engine's merchants' provider writes depend
// on.
func (r *Runtime) ReplicaSetCheck(ctx context.Context) error {
	if r == nil || r.DB == nil {
		return fmt.Errorf("replica set: runtime not initialized")
	}
	q := r.DB.GenDirectory()
	set, err := q.ReplicaSetDisagreement(ctx)
	if err != nil {
		return fmt.Errorf("replica set: %w", err)
	}
	what := set.Disagreement
	parts := []string{what, replicaset.Versions(set.Versions)}
	for _, id := range r.DeclaredMerchants() {
		mid := id.UUID()
		row, err := q.GetMerchantControls(ctx, &mid)
		if err != nil {
			return fmt.Errorf("replica set: merchant %s: %w", mid, err)
		}
		if row.ReplicasDisagree != "" && row.ReplicasDisagree != what {
			parts = append(parts, "merchant "+mid.String()+": "+row.ReplicasDisagree)
		}
	}
	if joined := replicaset.Joined(parts...); joined != "" {
		return fmt.Errorf("the processes running OpenRails on this database disagree (%s): the provider writes that depend on their Redis, event store or merchant configuration wait; differing versions hold nothing", joined)
	}
	return nil
}
