package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchantdocs"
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
// incident and the host event either commit together or not at all.
func (r *Runtime) projectDestructiveHold(ctx context.Context, tx pgx.Tx, hold destructive.Hold) error {
	q := r.DB.NewWithPgxTx(tx).Gen(ctx)
	eventType := billing.HostEventDestructiveHoldOpened
	at := hold.OpenedAt
	// The hold is a cause: what it holds waits on it, under its incident.
	cause := blocks.Breaker(hold.ScopeKey)
	if hold.ClearedAt == nil {
		// Tenant-visible evidence deliberately excludes the global actor key.
		evidence, err := json.Marshal(hold.View())
		if err != nil {
			return err
		}
		action := "Review the destructive actions that tripped the breaker: a compromised route, credential or job, or a real wave. New ones are refused and irreversible provider writes held for a day from the trip, unless an authorized operator resets it sooner."
		if hold.Scope == destructive.ScopeErasure {
			action = "Review the waiting contact erasures: nothing of them runs until a person holding merchant:config:manage and merchant:customer:manage clears this hold."
		}
		if _, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: hold.MerchantID, Type: cause.IncidentType(), Subject: string(cause), Action: action, Evidence: evidence}); err != nil {
			return fmt.Errorf("project destructive incident: %w", err)
		}
	} else {
		eventType = billing.HostEventDestructiveHoldCleared
		at = *hold.ClearedAt
		// A person's reset resolves it as theirs; the breaker's release as
		// OpenRails'.
		by, reason := "", "a day passed since the trip"
		if hold.ClearedBy != nil {
			by, reason = hold.ClearedBy.Issuer+":"+hold.ClearedBy.ID, hold.ClearReason
		}
		if _, err := incidents.ResolveBy(ctx, q, hold.MerchantID, cause.IncidentType(), nil, string(cause), by, reason); err != nil {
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
