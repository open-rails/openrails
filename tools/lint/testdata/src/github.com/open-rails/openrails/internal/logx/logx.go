package logx

import (
	"log"
	"log/slog"
)

func Default() *slog.Logger { log.Print("default"); return slog.Default() }
