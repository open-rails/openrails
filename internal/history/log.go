package history

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Entry is one object's change in the configuration history
// (merchant_config_changes). Every entry shares one envelope: when, actor,
// source, object, action, a versioned payload, reason, request and operation.
type Entry struct {
	ObjectType billing.LogObjectType
	ObjectID   string
	Action     billing.LogAction
	// Changes is the action's payload: Fields, Keys, KeyRename or Move.
	Changes any
}

// Provenance is who made a set of changes, how and when.
type Provenance struct {
	// At is when; zero stamps the database's clock as each entry is written.
	At          time.Time
	Actor       billing.LogActor
	Source      billing.LogSource
	Reason      string
	RequestID   string
	OperationID *uuid.UUID
}

// Record writes entries to the configuration history in q's transaction:
// they commit and roll back with the change they record.
func Record(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, p Provenance, entries ...Entry) error {
	if p.Actor == "" || p.Source == "" {
		return fmt.Errorf("history: a change needs its actor and source")
	}
	var at *time.Time
	if !p.At.IsZero() {
		at = new(p.At.UTC())
	}
	for _, e := range entries {
		raw, err := json.Marshal(e.Changes)
		if err != nil {
			return fmt.Errorf("history: %s %s: %w", e.ObjectType, e.ObjectID, err)
		}
		if err := q.InsertChangeLogEntry(ctx, gen.InsertChangeLogEntryParams{
			MerchantID: merchantID, OccurredAt: at, Actor: string(p.Actor), Source: string(p.Source),
			ObjectType: string(e.ObjectType), ObjectID: e.ObjectID, Action: string(e.Action), Changes: raw,
			Reason: optional(p.Reason), RequestID: optional(p.RequestID), OperationID: p.OperationID,
		}); err != nil {
			return fmt.Errorf("history: record %s %s: %w", e.ObjectType, e.ObjectID, err)
		}
	}
	return nil
}

func optional(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}

// Staff is a staff member or application, by its invoker.
func Staff(invoker string) billing.LogActor { return billing.LogActor("staff:" + invoker) }

// Customer is a customer, by its invoker.
func Customer(invoker string) billing.LogActor { return billing.LogActor("customer:" + invoker) }

type requestKey struct{}
type sourceKey struct{}

// WithRequestID names the request a change is made in. Only the route gate
// calls it.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestKey{}, id)
}

// RequestIDFrom is the request a change is made in, "" outside one.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestKey{}).(string)
	return id
}

// WithSource names how changes arrive: cli for operator tooling. It wins
// over the source an admitted staff identity implies; with no identity, job
// is the default.
func WithSource(ctx context.Context, source billing.LogSource) context.Context {
	return context.WithValue(ctx, sourceKey{}, source)
}

// ProvenanceAt is who the route gate admitted, at at: a staff member or
// application (from the source the context names, else console when signed
// in, api otherwise), or a customer; with no admitted identity, the system,
// from the source the context names.
func ProvenanceAt(ctx context.Context, at time.Time) Provenance {
	p := Provenance{At: at.UTC(), Actor: billing.LogActorSystem, Source: billing.LogSourceJob, OperationID: FromContext(ctx).OperationID}
	if id, ok := ctx.Value(requestKey{}).(string); ok {
		p.RequestID = id
	}
	if staff, ok := billingauth.StaffFromContext(ctx); ok {
		p.Actor, p.Source = Staff(billingauth.InvokerKey(staff.Identity)), billing.LogSourceAPI
		if staff.Credential.Kind == billingauth.CredentialSession {
			p.Source = billing.LogSourceConsole
		}
		if source, ok := ctx.Value(sourceKey{}).(billing.LogSource); ok {
			p.Source = source
		}
		return p
	}
	if rootCaller, ok := billingauth.RootFromContext(ctx); ok {
		p.Actor, p.Source = Staff(billingauth.InvokerKey(rootCaller.Identity)), billing.LogSourceAPI
		if rootCaller.Credential.Kind == billingauth.CredentialSession {
			p.Source = billing.LogSourceConsole
		}
		if source, ok := ctx.Value(sourceKey{}).(billing.LogSource); ok {
			p.Source = source
		}
		return p
	}
	if who, ok := billingauth.IdentityFromContext(ctx); ok {
		p.Actor, p.Source = Customer(billingauth.InvokerKey(who)), billing.LogSourceCustomer
		return p
	}
	if source, ok := ctx.Value(sourceKey{}).(billing.LogSource); ok {
		p.Source = source
	}
	return p
}
