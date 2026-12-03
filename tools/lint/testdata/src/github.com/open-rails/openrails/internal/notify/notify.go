package notify

import (
	"context"
	"log" // want `imports log: log through the injected \*slog.Logger`
	"log/slog"
)

func send(ctx context.Context, logger *slog.Logger) {
	logger.InfoContext(ctx, "sent")
	slog.Info("sent")              // want `slog.Info: log through the injected \*slog.Logger`
	slog.Default().Info("sent")    // want `slog.Default: log through`
	slog.ErrorContext(ctx, "lost") // want `slog.ErrorContext: log through`
	log.Print("sent")
}
