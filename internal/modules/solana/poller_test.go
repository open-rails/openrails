package solana

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	solanarpc "github.com/open-rails/openrails/internal/integrations/solana"
)

type stubSettler struct {
	results map[string]error
}

func (s *stubSettler) SettleSolanaTransfer(context.Context, uuid.UUID, ObservedTransfer) (*Receipt, error) {
	return nil, nil
}

func (s *stubSettler) ConfirmSolanaSubscribeSession(_ context.Context, _ uuid.UUID, sig string) error {
	return s.results[sig]
}

func TestDecideWatchStepDoesNotPrematurelyEndWatch(t *testing.T) {
	created := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	deadline := created.Add(15 * time.Minute)
	endsAt := watchEndsAt(ReferenceSubscribe, deadline)
	require.Equal(t, deadline.Add(subscribeFinalityBuffer), endsAt, "subscribe watches include a finality buffer past deadline")

	t.Run("RPC error past EndsAt does not end watch", func(t *testing.T) {
		w := Watch{ID: uuid.New(), Kind: ReferencePurchase, CreatedAt: created, ExpiresAt: deadline, EndsAt: deadline}
		readErr := errors.New("rpc timeout")
		_, end, err := decideWatchStep(w, deadline.Add(time.Minute), readErr)
		require.False(t, end)
		require.ErrorIs(t, err, readErr)
	})

	t.Run("incomplete ScanStack past EndsAt continues pagination instead of ending watch", func(t *testing.T) {
		w := Watch{ID: uuid.New(), Kind: ReferencePurchase, CreatedAt: created, ExpiresAt: deadline, EndsAt: deadline, ScanStack: []string{"cursor1"}}
		next, end, err := decideWatchStep(w, deadline.Add(time.Minute), nil)
		require.NoError(t, err)
		require.False(t, end)
		require.Equal(t, pendingRecheck, next)
	})

	t.Run("subscribe watch stays open during finality buffer past ExpiresAt", func(t *testing.T) {
		w := Watch{ID: uuid.New(), Kind: ReferenceSubscribe, CreatedAt: created, ExpiresAt: deadline, EndsAt: endsAt}
		next, end, err := decideWatchStep(w, deadline.Add(30*time.Second), nil)
		require.NoError(t, err)
		require.False(t, end)
		require.LessOrEqual(t, next, 30*time.Second, "must keep polling frequently during finality buffer")
	})

	t.Run("subscribe watch closes once clean read finishes past EndsAt", func(t *testing.T) {
		w := Watch{ID: uuid.New(), Kind: ReferenceSubscribe, CreatedAt: created, ExpiresAt: deadline, EndsAt: endsAt}
		_, end, err := decideWatchStep(w, endsAt, nil)
		require.NoError(t, err)
		require.True(t, end)
	})

	t.Run("paid subscribe watch ends immediately", func(t *testing.T) {
		w := Watch{ID: uuid.New(), Kind: ReferenceSubscribe, CreatedAt: created, ExpiresAt: deadline, EndsAt: endsAt, Signature: "sig_paid"}
		_, end, err := decideWatchStep(w, created.Add(time.Minute), nil)
		require.NoError(t, err)
		require.True(t, end)
	})
}

func TestConfirmMirrorPropagatesTransientErrors(t *testing.T) {
	w := Watch{ID: uuid.New(), Reference: "ref1"}

	t.Run("returns transient error instead of swallowing it", func(t *testing.T) {
		transient := errors.New("db connection reset")
		p := &SolanaPayPoller{settler: &stubSettler{results: map[string]error{"sig1": transient}}}
		awaiting, err := p.confirmMirror(t.Context(), w, []solanarpc.SignatureInfo{{Signature: "sig1"}})
		require.False(t, awaiting)
		require.ErrorIs(t, err, transient)
	})

	t.Run("ignores permanently rejected spam signature", func(t *testing.T) {
		rejected := fmt.Errorf("%w: wrong wallet", ErrSolanaSubscribeRejected)
		p := &SolanaPayPoller{settler: &stubSettler{results: map[string]error{"spam": rejected}}}
		awaiting, err := p.confirmMirror(t.Context(), w, []solanarpc.SignatureInfo{{Signature: "spam"}})
		require.False(t, awaiting)
		require.NoError(t, err)
	})

	t.Run("succeeds when a later signature settles after an earlier error", func(t *testing.T) {
		transient := errors.New("temporary hiccup")
		p := &SolanaPayPoller{settler: &stubSettler{results: map[string]error{"sig1": transient, "sig2": nil}}}
		awaiting, err := p.confirmMirror(t.Context(), w, []solanarpc.SignatureInfo{{Signature: "sig1"}, {Signature: "sig2"}})
		require.False(t, awaiting)
		require.NoError(t, err)
	})

	t.Run("reports awaiting finality when subscribe is pending", func(t *testing.T) {
		p := &SolanaPayPoller{settler: &stubSettler{results: map[string]error{"sig1": ErrSolanaSubscribePending}}}
		awaiting, err := p.confirmMirror(t.Context(), w, []solanarpc.SignatureInfo{{Signature: "sig1"}})
		require.True(t, awaiting)
		require.NoError(t, err)
	})
}
