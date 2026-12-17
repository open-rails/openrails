package lifecycle

import (
	"context"
	"sync"
	"time"
)

const shutdownTimeout = 45 * time.Second

type shutdownKey struct{}

// WithShutdownDeadline lets the command and server share one deadline and
// notifies the command when cleanup begins.
func WithShutdownDeadline(ctx context.Context) (context.Context, <-chan struct{}) {
	started := make(chan struct{})
	deadline := sync.OnceValue(func() time.Time {
		at := time.Now().Add(shutdownTimeout)
		close(started)
		return at
	})
	return context.WithValue(ctx, shutdownKey{}, deadline), started
}

// ShutdownContext retains the time left for cleanup after the signal.
func ShutdownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Value(shutdownKey{}).(func() time.Time); ok {
		return context.WithDeadline(context.WithoutCancel(ctx), deadline())
	}
	return context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
}
