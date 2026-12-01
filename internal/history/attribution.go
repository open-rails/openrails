// Package history carries audit provenance; it never grants authority or decides billing work.
package history

import (
	"context"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/billingauth"
)

// Attribution preserves the initiator separately from the code executing a change.
type Attribution struct {
	Origin      string     `json:"origin,omitempty"`
	Actor       string     `json:"actor,omitempty"`
	Executor    string     `json:"executor,omitempty"`
	OperationID *uuid.UUID `json:"operation_id,omitempty"`
}
type contextKey struct{}

func WithAttribution(ctx context.Context, a Attribution) context.Context {
	return context.WithValue(ctx, contextKey{}, a)
}

func FromContext(ctx context.Context) Attribution {
	if a, ok := ctx.Value(contextKey{}).(Attribution); ok {
		return a
	}
	if staff, ok := billingauth.StaffFromContext(ctx); ok {
		return Attribution{Origin: "admin", Actor: billingauth.InvokerKey(staff.Identity), Executor: "request"}
	}
	if who, ok := billingauth.IdentityFromContext(ctx); ok {
		return Attribution{Origin: "user", Actor: billingauth.InvokerKey(who), Executor: "request"}
	}
	return Attribution{}
}
