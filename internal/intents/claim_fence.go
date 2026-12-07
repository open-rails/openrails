package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

// ErrClaimLost: the executor no longer holds the operation. It sends nothing
// and returns to verification.
var ErrClaimLost = errors.New("the executor's claim lapsed or passed to another executor before the provider call")

// claim is one run's hold on a row: every claim of a row increments its
// token, so a later claim never matches an earlier one. lost is set when the
// run's heartbeat finds the claim gone.
type claim struct {
	id     uuid.UUID
	status string
	token  int32
	lost   atomic.Bool
}

func (c *claim) lose() { c.lost.Store(true) }

type claimKey struct{}

func withClaim(ctx context.Context, in gen.BillingAction) (context.Context, *claim) {
	c := &claim{id: in.ID, status: in.Status, token: in.ClaimToken}
	return context.WithValue(ctx, claimKey{}, c), c
}

// claimFor returns the active claim's status and token ctx carries for
// operation id. A missing, mismatched, non-claimed, or heartbeat-lost claim
// returns ErrClaimLost.
func claimFor(ctx context.Context, id uuid.UUID) (string, int32, error) {
	c, ok := ctx.Value(claimKey{}).(*claim)
	if !ok || c == nil || c.id != id || c.token <= 0 || (c.status != StatusInFlight && c.status != StatusUnknownNeedsVerify) || c.lost.Load() {
		return "", 0, ErrClaimLost
	}
	return c.status, c.token, nil
}

// claimForRow resolves the claim status and token for store methods that
// receive the claimed row directly. When ctx carries a runner claim, it must
// match in and still be live (so reloading a row after losing a claim cannot
// adopt a successor's token). Without a runner claim on ctx (e.g., direct
// store claims), in itself must carry a positive claim token in a claimed
// status; Postgres enforces both status and token against the live row.
func claimForRow(ctx context.Context, in gen.BillingAction) (string, int32, error) {
	if c, ok := ctx.Value(claimKey{}).(*claim); ok && c != nil {
		if c.id != in.ID || c.token <= 0 || c.token != in.ClaimToken || (c.status != StatusInFlight && c.status != StatusUnknownNeedsVerify) || c.lost.Load() {
			return "", 0, ErrClaimLost
		}
		return c.status, c.token, nil
	}
	if in.ClaimToken <= 0 || (in.Status != StatusInFlight && in.Status != StatusUnknownNeedsVerify) {
		return "", 0, ErrClaimLost
	}
	return in.Status, in.ClaimToken, nil
}

// ClaimTokenForRow resolves the active claim token for in so handlers that
// commit their own terminal or evidence transitions can pass the fenced token
// to Postgres. A lapsed, mismatched, or missing claim returns ErrClaimLost.
func ClaimTokenForRow(ctx context.Context, in gen.BillingAction) (int32, error) {
	_, token, err := claimForRow(ctx, in)
	return token, err
}

// ProviderCallHold is the lease a charge still needs when it starts: the
// longest provider call (NMI's 25s mutation timeout) plus slack. No other
// executor can claim the row until the call has returned or timed out.
const ProviderCallHold = 30 * time.Second

// LeaseLeft is how long id's lease still holds on the database's clock; zero
// when it holds none.
func (s *Store) LeaseLeft(ctx context.Context, id uuid.UUID) (time.Duration, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	seconds, err := s.db.Gen(ctx).ProviderIntentLeaseLeft(ctx, gen.ProviderIntentLeaseLeftParams{MerchantID: mid.UUID(), ID: id})
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

// RequireClaim re-reads the row on its own connection immediately before a
// provider charge: the run must hold an executor claim (verification never
// charges), its heartbeat must not have lost it, and the row must still carry
// it with a lease past now + ProviderCallHold, so the lease cannot lapse
// while the call is in flight. The provider has no remote fence; this is the
// bound on a stalled executor.
func (s *Store) RequireClaim(ctx context.Context, id uuid.UUID) error {
	c, ok := ctx.Value(claimKey{}).(*claim)
	if !ok || c.id != id || c.status != StatusInFlight || c.lost.Load() {
		return ErrClaimLost
	}
	ctx, release, err := s.db.WithIndependentMerchantConn(ctx)
	if err != nil {
		return err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	held, err := s.db.Gen(ctx).ProviderIntentClaimHeld(ctx, gen.ProviderIntentClaimHeldParams{
		MerchantID: mid.UUID(), ID: id, Status: c.status, ClaimToken: c.token, HoldSeconds: ProviderCallHold.Seconds(),
	})
	if err != nil {
		return err
	}
	if !held {
		return ErrClaimLost
	}
	return nil
}

// ErrClaimFenced: the claim that reached an outcome no longer holds its
// operation. The outcome is kept beside the row (fenced_outcomes), never
// applied in place of the live claim's.
var ErrClaimFenced = errors.New("the claim that reached this outcome no longer holds the operation; its answer is kept, not applied")

// FencedOutcome is the operation.unsettled subject of a lapsed claim's answer that reports a provider
// effect after its operation finished another way: nothing reads it again.
const FencedOutcome = incidents.OperationFenced

// fenced keeps the outcome (status, reason, evidence) of in's claim when the
// row no longer carries its token, and answers ErrClaimFenced; when the claim
// still holds, the transition's own predicate refused it, and it answers
// refused.
func (s *Store) fenced(ctx context.Context, in gen.BillingAction, status, reason string, evidence map[string]any, refused error) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	entry := map[string]any{"claim_token": in.ClaimToken, "attempt": in.Attempts, "status": status}
	if reason != "" {
		entry["reason"] = reason
	}
	if len(evidence) > 0 {
		entry["evidence"] = evidence
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	q := s.db.Gen(ctx)
	current, err := q.RecordProviderIntentFencedOutcome(ctx, gen.RecordProviderIntentFencedOutcomeParams{MerchantID: mid.UUID(), ID: in.ID, ClaimToken: in.ClaimToken, Outcome: raw})
	if errors.Is(err, pgx.ErrNoRows) {
		return refused
	}
	if err != nil {
		return err
	}
	effect := status == StatusSucceeded || status == StatusUnknownNeedsVerify && len(evidence) > 0
	if !effect || !OperationTerminal(current) || current == StatusSucceeded {
		return ErrClaimFenced
	}
	action := fmt.Sprintf("Operation %s (%s) finished %s, but an executor that had lost its claim on it then got the provider's answer: %s. Compare the provider's records with the operation and settle the difference by hand.", in.ID, in.IntentType, current, status)
	if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: mid.UUID(), PSP: in.PspID, Type: incidents.OperationUnsettled, Subject: FencedOutcome,
		Action: action, Evidence: raw}, incidents.Item{Key: in.ID.String(), Body: raw}); err != nil {
		return fmt.Errorf("record a lapsed claim's answer: %w", err)
	}
	return ErrClaimFenced
}
