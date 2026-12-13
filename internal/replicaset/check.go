package replicaset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
)

// Check raises the deployment's replicas.disagree incident while the live
// replicas disagree deployment-wide (their versions, Redis, the event store)
// or several run with no Redis, and a merchant's while they disagree on what
// its provider writes depend on (its configuration), which holds them as its
// write posture says and is critical; each resolves once they agree. It
// returns what differs deployment-wide ("" when nothing).
func Check(ctx context.Context, d *db.DB) (string, error) {
	return check(ctx, d, nil)
}

func check(ctx context.Context, d *db.DB, onMerchantTx func(uuid.UUID)) (string, error) {
	q := d.GenDirectory()
	if _, err := q.DeleteStaleReplicas(ctx); err != nil {
		return "", fmt.Errorf("delete stale replicas: %w", err)
	}
	set, err := q.ReplicaSetDisagreement(ctx)
	if err != nil {
		return "", fmt.Errorf("replica set: %w", err)
	}
	differs := Joined(set.Disagreement, Versions(set.Versions))
	noRedis := NoRedisWarning(int(set.WithoutRedis))
	deployment := Joined(differs, noRedis)
	live, err := q.ListLiveReplicas(ctx)
	if err != nil {
		return deployment, fmt.Errorf("live replicas: %w", err)
	}
	if err := settleDeployment(ctx, q, differs, int(set.WithoutRedis), live); err != nil {
		return deployment, fmt.Errorf("replica set: %w", err)
	}
	merchants, err := q.ListReplicaSetMerchants(ctx, IncidentType)
	if err != nil {
		return deployment, fmt.Errorf("replica set merchants: %w", err)
	}
	parsedLive := parseLiveReplicaConfigs(live)
	var errs []error
	for _, m := range merchants {
		if !merchantNeedsSettle(set.Disagreement, parsedLive, m.Slug, m.Environment, m.HasOpenIncident) {
			continue
		}
		mid := billing.MerchantID(m.ID)
		err := d.RunInMerchantScope(ctx, mid, "replica set finding", func(ctx context.Context) error {
			if onMerchantTx != nil {
				onMerchantTx(m.ID)
			}
			return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return settle(ctx, gen.New(tx), m.ID, m.Slug, live)
			})
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("merchant %s: %w", m.Slug, err))
		}
	}
	return deployment, errors.Join(errs...)
}

type liveReplicaConfig struct {
	configs  map[string]string
	fallback string
	invalid  bool
}

func parseLiveReplicaConfigs(live []gen.BillingReplica) []liveReplicaConfig {
	out := make([]liveReplicaConfig, len(live))
	for i, r := range live {
		var configs map[string]string
		invalid := len(r.MerchantConfigs) > 0 && json.Unmarshal(r.MerchantConfigs, &configs) != nil
		out[i] = liveReplicaConfig{configs: configs, fallback: r.MerchantConfigDefault, invalid: invalid}
	}
	return out
}

func effectiveMerchantConfig(r liveReplicaConfig, slug, env string) string {
	if env == string(billing.MerchantEnvironmentTest) {
		if c, ok := r.configs[slug+":test"]; ok {
			return c
		}
	}
	if c, ok := r.configs[slug]; ok {
		return c
	}
	return r.fallback
}

// merchantNeedsSettle reports whether merchant (slug, env) requires an
// authoritative per-merchant settle transaction. Healthy merchants with no open
// incident, no deployment-wide holding disagreement, and either <= 1 live
// replica or identical effective config across all live replicas are skipped.
func merchantNeedsSettle(deploymentDisagreement string, live []liveReplicaConfig, slug, env string, hasOpenIncident bool) bool {
	if hasOpenIncident || deploymentDisagreement != "" {
		return true
	}
	if len(live) <= 1 {
		return false
	}
	if live[0].invalid {
		return true
	}
	first := effectiveMerchantConfig(live[0], slug, env)
	for _, r := range live[1:] {
		if r.invalid || effectiveMerchantConfig(r, slug, env) != first {
			return true
		}
	}
	return false
}

// Versions names differing OpenRails versions (” when they agree).
func Versions(list string) string {
	if list == "" {
		return ""
	}
	return "OpenRails version (" + list + ")"
}

// settleDeployment raises the deployment's incident while what disagrees or
// more than one replica runs with no Redis (withoutRedis counts them), and
// resolves it once neither holds.
func settleDeployment(ctx context.Context, q *gen.Queries, what string, withoutRedis int, live []gen.BillingReplica) error {
	var actions []string
	if what != "" {
		actions = append(actions, Action(what, false))
	}
	if withoutRedis > 1 {
		actions = append(actions, noRedisAction(withoutRedis))
	}
	if len(actions) == 0 {
		_, err := incidents.Resolve(ctx, q, uuid.Nil, IncidentType, nil, "")
		return err
	}
	evidence, err := json.Marshal(map[string]any{"disagree_on": what, "without_redis": withoutRedis, "writes_wait": false, "replicas": Report(live, "")})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Type: IncidentType, Action: strings.Join(actions, " "), Evidence: evidence})
	return err
}

// settle raises the merchant's incident while the replicas disagree on what
// its provider writes depend on, and resolves it once they agree.
func settle(ctx context.Context, q *gen.Queries, mid uuid.UUID, slug string, live []gen.BillingReplica) error {
	row, err := q.GetMerchantControls(ctx, &mid)
	if err != nil {
		return err
	}
	if row.ReplicasDisagree == "" {
		// Resolving it releases the writes it held; the notices it held run.
		n, err := incidents.Resolve(ctx, q, mid, IncidentType, nil, "")
		if err != nil || n == 0 {
			return err
		}
		return controls.WakeNotices(ctx, q, mid)
	}
	evidence, err := json.Marshal(map[string]any{"disagree_on": row.ReplicasDisagree, "writes_wait": true, "replicas": Report(live, slug)})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: mid, Type: IncidentType, Severity: incidents.Critical,
		Action: Action(row.ReplicasDisagree, true), Evidence: evidence})
	return err
}

// noRedisLogKey distinguishes pure multi-replica unconfigured-Redis warnings
// from replica-set disagreements in LogChange.
const noRedisLogKey = "replicas.no_redis"

// logged is the deployment-wide disagreement or warning last logged.
var logged logx.States

// LogChange logs a deployment-wide disagreement or multi-replica
// unconfigured-Redis warning when it changes.
func LogChange(ctx context.Context, log *slog.Logger, what string) {
	logChange(ctx, &logged, log, what)
}

func isOnlyNoRedis(what string) bool {
	return strings.HasPrefix(what, "no Redis (") && !strings.Contains(what, ",")
}

func logChange(ctx context.Context, states *logx.States, log *slog.Logger, what string) {
	log = logx.Or(log)
	if what == "" {
		if states.Clear(IncidentType) {
			log.InfoContext(ctx, "replica set: the replicas agree again; provider writes resume")
		}
		if states.Clear(noRedisLogKey) {
			log.InfoContext(ctx, "replica set: Redis is now shared across replicas or a single replica is running")
		}
		return
	}
	if isOnlyNoRedis(what) {
		if states.Clear(IncidentType) {
			log.InfoContext(ctx, "replica set: the replicas agree again; provider writes resume")
		}
		if states.Changed(noRedisLogKey, what) {
			log.WarnContext(ctx, "replica set: multiple replicas share this billing database without Redis; rate limits, abuse state, and gateway 429 backoffs are not shared across replicas (writes are not held)",
				"warning", what, "remediation", "configure redis.url (or Deps.Redis embedded) on every replica, or run a single replica")
		}
		return
	}
	states.Clear(noRedisLogKey)
	if states.Changed(IncidentType, what) {
		log.ErrorContext(ctx, "replica set: the processes running OpenRails on this database differ; the replicas.disagree incident names what holds", "disagree_on", what)
	}
}
