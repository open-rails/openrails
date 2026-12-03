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
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/logx"
)

// Check raises the replica-set finding on each merchant the live replicas
// declare while they disagree, and resolves it once they agree. What its
// provider writes depend on (its configuration, Redis, the event store) holds
// them, as its write posture says, and makes the finding critical; differing
// OpenRails versions hold nothing. It returns what disagrees deployment-wide
// (” when nothing).
func Check(ctx context.Context, d *db.DB) (string, error) {
	q := d.GenDirectory()
	set, err := q.ReplicaSetDisagreement(ctx)
	if err != nil {
		return "", fmt.Errorf("replica set: %w", err)
	}
	versions := Versions(set.Versions)
	deployment := Joined(set.Disagreement, versions)
	merchants, err := q.ListReplicaSetMerchants(ctx, FindingType)
	if err != nil {
		return deployment, fmt.Errorf("replica set merchants: %w", err)
	}
	live, err := q.ListLiveReplicas(ctx)
	if err != nil {
		return deployment, fmt.Errorf("live replicas: %w", err)
	}
	var errs []error
	for _, m := range merchants {
		mid := billing.MerchantID(m.ID)
		err := d.RunInMerchantScope(ctx, mid, "replica set finding", func(ctx context.Context) error {
			return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return settle(ctx, gen.New(tx), m.ID, m.Slug, versions, live)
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

func settle(ctx context.Context, q *gen.Queries, mid uuid.UUID, slug, versions string, live []gen.BillingReplica) error {
	row, err := q.GetMerchantControls(ctx, &mid)
	if err != nil {
		return err
	}
	what := Joined(row.ReplicasDisagree, versions)
	if what == "" {
		_, err := findings.ResolveConfig(ctx, q, mid, FindingType, Subject)
		return err
	}
	action, severity := Action(what, row.ReplicasDisagree != ""), ""
	if row.ReplicasDisagree != "" {
		severity = findings.SeverityCritical
	}
	evidence, err := json.Marshal(map[string]any{"disagree_on": what, "writes_wait": row.ReplicasDisagree != "", "replicas": Report(live, slug)})
	if err != nil {
		return err
	}
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: mid, FindingType: FindingType, SubjectKey: Subject,
		Status: "requires_review", Severity: severity, RecommendedAction: &action, Evidence: evidence})
	return err
}

// logged is the deployment-wide disagreement last logged.
var logged logx.States

// LogChange logs a deployment-wide disagreement when it changes.
func LogChange(ctx context.Context, log *slog.Logger, what string) {
	if what == "" {
		if logged.Clear(FindingType) {
			log.InfoContext(ctx, "replica set: the replicas agree again; provider writes resume")
		}
		return
	}
	if logged.Changed(FindingType, what) {
		log.ErrorContext(ctx, "replica set: the processes running OpenRails on this database disagree; every provider write waits", "disagree_on", what)
	}
}
