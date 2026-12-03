package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/alerting"
)

// NewDestructiveAdmissions is the shared admission owner, projecting its
// incidents through this runtime.
func (r *Runtime) NewDestructiveAdmissions(clock clockwork.Clock) *destructive.Admissions {
	return destructive.NewAdmissions(r.DB, clock, r.projectDestructiveHold, intents.BreakerOperations())
}

// WireOneOffDestructiveAdmissions arms a one-off operator runtime (CLI tools
// that write catalog or configuration without starting the server): the
// admission owner, the River producer its incident alerts need, and a
// writable Vault configuration's fingerprint key.
func (r *Runtime) WireOneOffDestructiveAdmissions(ctx context.Context) error {
	r.DestructiveAdmissions = r.NewDestructiveAdmissions(nil)
	if err := r.BindRiverProducer(ctx); err != nil {
		return fmt.Errorf("destructive admission: %w", err)
	}
	if r.MerchantConfig == nil {
		return nil
	}
	vault, ok := r.MerchantConfig.Source().(*merchantdocs.VaultSource)
	if !ok {
		return nil
	}
	key, err := vault.FingerprintKey(ctx)
	if err != nil {
		return fmt.Errorf("configuration admission: %w", err)
	}
	return r.MerchantConfig.SetDestructiveAdmissions(r.DestructiveAdmissions, key)
}

// projectDestructiveHold is transactional: durable authority, the merchant's
// finding, the host event and alert queue either commit together or not at all.
func (r *Runtime) projectDestructiveHold(ctx context.Context, tx pgx.Tx, hold destructive.Hold) error {
	q := r.DB.NewWithPgxTx(tx).Gen(ctx)
	eventType := billing.HostEventDestructiveHoldOpened
	at := hold.OpenedAt
	// The hold is a cause: what it holds waits on it, under its finding.
	cause := blocks.Breaker(hold.ScopeKey)
	if hold.ClearedAt == nil {
		// Tenant-visible evidence deliberately excludes the global actor key.
		evidence, err := json.Marshal(hold.View())
		if err != nil {
			return err
		}
		action := "Review the destructive actions that tripped the breaker: a compromised route, credential or job, or a real wave. New ones are refused and irreversible provider writes held for a day from the trip, unless an authorized operator resets it sooner."
		if hold.Scope == destructive.ScopeErasure {
			action = "Review the waiting contact erasures: their contacts are already gone, and the rest waits until a person holding merchant:customer:manage clears this hold."
		}
		if _, err = findings.Raise(ctx, q, findings.Observation{MerchantID: hold.MerchantID, FindingType: cause.FindingType(), CauseKey: string(cause), Status: "requires_review", RecommendedAction: &action, Evidence: evidence}); err != nil {
			return fmt.Errorf("project destructive finding: %w", err)
		}
		args := alerting.DeliveryArgs{MerchantID: hold.MerchantID, Hold: &alerting.HoldAlert{ID: hold.ID, Scope: string(hold.Scope), OpenedAt: hold.OpenedAt}}
		if _, err = r.DB.InsertRiverJobTx(ctx, tx, args, nil); err != nil {
			return fmt.Errorf("queue destructive incident alert: %w", err)
		}
	} else {
		eventType = billing.HostEventDestructiveHoldCleared
		at = *hold.ClearedAt
		by, reason := "openrails:breaker", "a day passed since the trip"
		if hold.ClearedBy != nil {
			by, reason = hold.ClearedBy.Issuer+":"+hold.ClearedBy.ID, hold.ClearReason
		}
		if _, err := findings.CloseWith(ctx, q, hold.MerchantID, func(q *gen.Queries) ([]uuid.UUID, error) {
			// A person's reset closes it as theirs; the breaker's release as enforced.
			return q.ResolveDestructiveHoldFinding(ctx, gen.ResolveDestructiveHoldFindingParams{MerchantID: hold.MerchantID, CauseKey: string(cause), Now: at, Actor: by, Reason: reason, ByPerson: hold.ClearedBy != nil})
		}); err != nil {
			return err
		}
		if hold.Scope == destructive.ScopeErasure {
			if err := destructive.QueueDrain(ctx, r.DB, tx, hold.MerchantID); err != nil {
				return fmt.Errorf("queue the erasure drain: %w", err)
			}
		}
	}
	data, err := json.Marshal(billing.DestructiveHoldEvent{HoldID: billing.DestructiveHoldID(hold.ID), Scope: string(hold.Scope)})
	if err != nil {
		return err
	}
	err = hostevents.Record(ctx, q, hostevents.Fact{MerchantID: hold.MerchantID, EventType: string(eventType), SubjectType: "destructive_hold",
		SubjectID: hold.ID, OccurredAt: at, Data: data, DedupeKey: string(eventType) + ":" + hold.ID.String()})
	return err
}
