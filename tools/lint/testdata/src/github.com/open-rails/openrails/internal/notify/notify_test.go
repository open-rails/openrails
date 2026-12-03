package notify

import (
	"log"
	"log/slog"
	"testing"
)

func TestSend(t *testing.T) {
	slog.Info("test")
	log.Print("test")
}
