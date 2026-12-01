package scim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/open-rails/openrails/internal/destructive"
	"github.com/stretchr/testify/require"
)

func TestErasureError(t *testing.T) {
	s := &Server{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	busy := s.erasureError(context.Background(), fmt.Errorf("queue: %w", destructive.ErrDrainsBusy))
	require.Equal(t, 503, busy.Status)
	require.Equal(t, 500, s.erasureError(context.Background(), errors.New("write failed")).Status)
}

func TestParseUserIgnoresMeta(t *testing.T) {
	for _, modified := range []string{"not-a-time", "9999-01-01T00:00:00Z"} {
		t.Run(modified, func(t *testing.T) {
			in, err := parseUser(attrs{"username": "kept", "meta": map[string]any{"lastModified": modified}})
			require.Nil(t, err)
			require.Equal(t, "kept", in.contact.userName)
		})
	}
}
