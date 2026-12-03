package replicaset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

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
// replicas disagree deployment-wide (their versions, Redis, the event store),
// and a merchant's while they disagree on what its provider writes depend on
// (its configuration), which holds them as its write posture says and is
// critical; each resolves once they agree. It returns what disagrees
// deployment-wide ("" when nothing).
func Check(ctx context.Context, d *db.DB) (string, error) {
	q := d.GenDirectory()
	set, err := q.ReplicaSetDisagreement(ctx)
	if err != nil {
		return "", fmt.Errorf("replica set: %w", err)
	}
	versions := Versions(set.Versions)
	deployment := Joined(set.Disagreement, versions)
	live, err := q.ListLiveReplicas(ctx)
	if err != nil {
		return deployment, fmt.Errorf("live replicas: %w", err)
	}
	if err := settleDeployment(ctx, q, deployment, live); err != nil {
		return deployment, fmt.Errorf("replica set: %w", err)
	}
	merchants, err := q.ListReplicaSetMerchants(ctx, IncidentType)
	if err != nil {
		return deployment, fmt.Errorf("replica set merchants: %w", err)
	}
	var errs []error
	for _, m := range merchants {
		mid := billing.MerchantID(m.ID)
		err := d.RunInMerchantScope(ctx, mid, "replica set finding", func(ctx context.Context) error {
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

// Versions names differing OpenRails versions (” when they agree).
func Versions(list string) string {
	if list == "" {
		return ""
	}
	return "OpenRails version (" + list + ")"
}

// settleDeployment raises the deployment's incident while what disagrees,
// and resolves it once nothing does.
func settleDeployment(ctx context.Context, q *gen.Queries, what string, live []gen.BillingReplica) error {
	if what == "" {
		_, err := incidents.Resolve(ctx, q, uuid.Nil, IncidentType, nil, "")
		return err
	}
	evidence, err := json.Marshal(map[string]any{"disagree_on": what, "writes_wait": false, "replicas": Report(live, "")})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Type: IncidentType, Action: Action(what, false), Evidence: evidence})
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

// logged is the deployment-wide disagreement last logged.
var logged logx.States

// LogChange logs a deployment-wide disagreement when it changes.
func LogChange(ctx context.Context, log *slog.Logger, what string) {
	if what == "" {
		if logged.Clear(IncidentType) {
			log.InfoContext(ctx, "replica set: the replicas agree again; provider writes resume")
		}
		return
	}
	if logged.Changed(IncidentType, what) {
		log.ErrorContext(ctx, "replica set: the processes running OpenRails on this database disagree; every provider write waits", "disagree_on", what)
	}
}
