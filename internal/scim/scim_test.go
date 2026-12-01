package scim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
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

func TestPatchPaths(t *testing.T) {
	original := contact{userName: "kept", display: "Kept", email: "kept@example.invalid", active: true}
	for _, op := range []patchOp{
		{op: "replace", path: "phonenumbers", value: "x"},
		{op: "replace", path: "name.givenname", value: "x"},
		{op: "add", path: "name.familyname", value: "x"},
		{op: "replace", value: map[string]any{"title": "x"}},
	} {
		t.Run(op.op+"/"+op.path, func(t *testing.T) {
			c := original
			err := op.apply(&c, uuid.New())
			require.NotNil(t, err)
			require.Equal(t, 400, err.Status)
			require.Equal(t, "invalidPath", err.ScimType)
			require.Equal(t, original, c)
		})
	}
	c := original
	require.Nil(t, (patchOp{op: "replace", path: "displayname", value: "Changed"}).apply(&c, uuid.New()))
	require.Equal(t, "Changed", c.display)
	require.Nil(t, (patchOp{op: "replace", value: map[string]any{"active": false}}).apply(&c, uuid.New()))
	require.False(t, c.active)
}
