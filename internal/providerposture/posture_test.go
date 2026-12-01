package providerposture

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// answering is a check answering what answer holds, counting each call.
func answering(answer *atomic.Uint32, checks *atomic.Int32) Check {
	return func(context.Context) (Verdict, error) {
		checks.Add(1)
		switch v := Verdict(answer.Load()); v {
		case Unknown:
			return Unknown, errors.New("no answer")
		case Refused:
			return Refused, errors.New("the key lacks a permission")
		default:
			return v, nil
		}
	}
}

func fakeClock(r *Registry) *atomic.Int64 {
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	r.SetClock(func() time.Time { return time.Unix(0, now.Load()) })
	return &now
}

// An armed verdict stands until its key changes or the PSP is armed again: no
// write proves it again however old it is, and a check the provider does not
// answer never undoes it.
func TestAnArmedVerdictStandsUntilItsKeyChangesOrItIsArmedAgain(t *testing.T) {
	r := NewRegistry(func(int) time.Duration { return 0 })
	now := fakeClock(r)
	k := Key{Rail: "nmi", Endpoint: "https://gateway.example", AccountID: "live-gateway", Credential: Fingerprint("live"), Expect: Live}
	var checks atomic.Int32
	var answer atomic.Uint32
	answer.Store(uint32(Live))
	check := answering(&answer, &checks)
	ctx := context.Background()
	require.True(t, r.Verify(ctx, k, check).Armed())

	// The account enters test mode after it was armed.
	answer.Store(uint32(Simulated))
	now.Add(int64(30 * 24 * time.Hour))
	require.NoError(t, r.Require(ctx, k, check))
	require.EqualValues(t, 1, checks.Load(), "an armed verdict is not proven again")

	answer.Store(uint32(Unknown))
	require.True(t, r.Verify(ctx, k, check).Armed(), "an unanswered check never undoes it")
	require.NoError(t, r.Require(ctx, k, check))

	// Armed again, the provider's answer replaces it.
	answer.Store(uint32(Simulated))
	require.Equal(t, Simulated, r.Verify(ctx, k, check).Verdict)
	require.ErrorIs(t, r.Require(ctx, k, check), ErrDisarmed)
	require.EqualValues(t, 3, checks.Load(), "a disagreeing verdict stands until the PSP is armed again")

	// Changed credentials are another key, proven before their first write.
	rotated := k
	rotated.Credential = Fingerprint("rotated")
	require.ErrorIs(t, r.Require(ctx, rotated, check), ErrDisarmed)
	require.EqualValues(t, 4, checks.Load())
}

// A key the provider has not answered for stays Unknown: its writes wait,
// and the first one after its backoff asks again.
func TestAnUnansweredKeyIsAskedAgainAfterItsBackoff(t *testing.T) {
	r := NewRegistry(func(int) time.Duration { return time.Minute })
	now := fakeClock(r)
	k := Key{Rail: "nmi", Endpoint: "https://gateway.example", AccountID: "test-gateway", Credential: Fingerprint("unanswered")}
	var checks atomic.Int32
	var answer atomic.Uint32
	check := answering(&answer, &checks)
	ctx := context.Background()
	require.ErrorIs(t, r.Require(ctx, k, check), ErrDisarmed)
	answer.Store(uint32(Simulated))
	now.Add(int64(time.Minute / 2))
	require.ErrorIs(t, r.Require(ctx, k, check), ErrDisarmed)
	require.EqualValues(t, 1, checks.Load(), "an unanswered key waits for its backoff")
	now.Add(int64(time.Minute))
	require.NoError(t, r.Require(ctx, k, check))
	require.EqualValues(t, 2, checks.Load())
}

// A refused key is asked again once its refusal is RefusedRecheck old, so a
// permission granted later on the same key arms it with no document edit or
// restart; not before.
func TestARefusedKeyIsAskedAgainAfterItsRecheck(t *testing.T) {
	r := NewRegistry(func(int) time.Duration { return 0 })
	now := fakeClock(r)
	credential := Fingerprint("restricted")
	k := Key{Rail: "stripe", Endpoint: "https://api.example", AccountID: "acct_restricted", Credential: credential}
	var checks atomic.Int32
	var answer atomic.Uint32
	answer.Store(uint32(Refused))
	ctx := context.Background()
	r.Register("restricted", k, answering(&answer, &checks))
	require.ErrorIs(t, r.RequireCredential(ctx, k.Rail, k.Endpoint, credential, uuid.Nil), ErrDisarmed)
	answer.Store(uint32(Simulated))
	now.Add(int64(RefusedRecheck / 2))
	require.ErrorIs(t, r.RequireCredential(ctx, k.Rail, k.Endpoint, credential, uuid.Nil), ErrDisarmed)
	require.EqualValues(t, 1, checks.Load(), "a refusal stands until its re-check is due")
	now.Add(int64(RefusedRecheck))
	require.NoError(t, r.RequireCredential(ctx, k.Rail, k.Endpoint, credential, uuid.Nil))
	require.EqualValues(t, 2, checks.Load())
}
