package reconcile

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// OperationReader names the OpenRails provider operation that made a remote
// charge, when the rail records it on the charge: zero when none did.
type OperationReader interface {
	OperationOf(ctx context.Context, t *RemoteTransaction) (uuid.UUID, error)
}

// deferOperationCharges drops the missing-charge findings for charges an
// OpenRails provider operation is executing right now (claimed, its lease
// live): the operation records the charge it is making, so the charge is not
// missing but still being recorded. A charge whose operation is not executing
// (awaiting verification, ended without recording it) stays a finding. The
// deferred transaction IDs keep an earlier finding open: execution alone is
// not evidence that the missing local payment has been recorded.
func (e *Engine) deferOperationCharges(ctx context.Context, provider Provider, pspID uuid.UUID, fetcher RailFetcher, snap *RemoteSnapshot, findings []Finding) ([]Finding, map[string]bool) {
	reader, ok := UnwrapFetcher(fetcher).(OperationReader)
	if !ok {
		return findings, nil
	}
	charges := map[string]*RemoteTransaction{}
	for i := range snap.Transactions {
		if t := &snap.Transactions[i]; t.Type == TransactionTypeSale && t.TransactionID != "" {
			charges[t.TransactionID] = t
		}
	}
	var candidates []string
	for _, f := range findings {
		if f.Type == FindingChargeMissingLocal && charges[f.SubjectKey] != nil {
			candidates = append(candidates, f.SubjectKey)
		}
	}
	if len(candidates) == 0 {
		return findings, nil
	}
	if busy, err := e.Local.ExecutingOperations(ctx, pspID, nil); err != nil || !busy[uuid.Nil] {
		return findings, nil
	}
	operations := map[string]uuid.UUID{}
	var ids []uuid.UUID
	unreadable := apperr.NewTally("charges")
	for _, charge := range candidates {
		id, err := reader.OperationOf(ctx, charges[charge])
		if err != nil {
			unreadable.Add(charge, err)
			continue
		}
		if id != uuid.Nil {
			operations[charge] = id
			ids = append(ids, id)
		}
	}
	if err := unreadable.Err(); err != nil {
		e.Log.WarnContext(ctx, "reconcile: the operation behind a charge is unreadable; the charge stays a finding", logx.Err(err), "provider", provider)
	}
	if len(ids) == 0 {
		return findings, nil
	}
	executing, err := e.Local.ExecutingOperations(ctx, pspID, ids)
	if err != nil {
		e.Log.WarnContext(ctx, "reconcile: executing operations unreadable; charges stay findings", logx.Err(err), "provider", provider)
		return findings, nil
	}
	out := findings[:0]
	deferred := map[string]bool{}
	var first string
	for _, f := range findings {
		if f.Type == FindingChargeMissingLocal && executing[operations[f.SubjectKey]] && operations[f.SubjectKey] != uuid.Nil {
			if first == "" {
				first = f.SubjectKey
			}
			deferred[f.SubjectKey] = true
			continue
		}
		out = append(out, f)
	}
	if first != "" {
		e.Log.InfoContext(ctx, "reconcile: charge left to the operation executing it", "provider", provider, "charges", len(deferred), "transaction_id", first, "operation_id", operations[first])
	}
	return out, deferred
}

// wakeObservedUnknownOperations checks whether a batch refresh snapshot
// observed a provider object (Stripe charge metadata openrails_engine_operation
// or Stripe refund metadata openrails_idempotency_key) belonging to an open
// unknown_needs_verify operation on pspID and wakes those operations so they
// converge in a single batched pass instead of waiting out their backoff.
func (e *Engine) wakeObservedUnknownOperations(ctx context.Context, provider Provider, pspID uuid.UUID, snap *RemoteSnapshot, now time.Time) {
	if provider != ProviderStripe || pspID == uuid.Nil || snap == nil || e.Local == nil || e.Local.DB == nil {
		return
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return
	}
	var opRefs []uuid.UUID
	var opTexts []string
	var refundKeys []string
	seenOp := map[uuid.UUID]bool{}
	seenKey := map[string]bool{}
	for i := range snap.Transactions {
		t := &snap.Transactions[i]
		if len(t.Raw) == 0 {
			continue
		}
		var env struct {
			Metadata map[string]string `json:"metadata"`
		}
		if json.Unmarshal(t.Raw, &env) != nil || len(env.Metadata) == 0 {
			continue
		}
		if rawOp := strings.TrimSpace(env.Metadata["openrails_engine_operation"]); rawOp != "" {
			if id, perr := uuid.Parse(rawOp); perr == nil && id != uuid.Nil && !seenOp[id] {
				seenOp[id] = true
				opRefs = append(opRefs, id)
				opTexts = append(opTexts, id.String())
			}
		}
		if key := strings.TrimSpace(env.Metadata["openrails_idempotency_key"]); key != "" && !seenKey[key] {
			seenKey[key] = true
			refundKeys = append(refundKeys, key)
		}
	}
	if len(opRefs) == 0 && len(refundKeys) == 0 {
		return
	}
	q := e.Local.DB.Gen(ctx)
	var unknownIDs []uuid.UUID
	seenUnknown := map[uuid.UUID]bool{}
	addIDs := func(ids []uuid.UUID) {
		for _, id := range ids {
			if !seenUnknown[id] {
				seenUnknown[id] = true
				unknownIDs = append(unknownIDs, id)
			}
		}
	}
	if len(opRefs) > 0 {
		ids, lerr := q.ListUnknownActionsByOrderRefs(ctx, gen.ListUnknownActionsByOrderRefsParams{
			MerchantID: mid.UUID(), PspID: pspID, Refs: opRefs, RefTexts: opTexts,
		})
		if lerr != nil {
			e.Log.WarnContext(ctx, "reconcile: list unknown operations for observed Stripe charges failed", "psp_id", pspID, logx.Err(lerr))
		} else {
			addIDs(ids)
		}
	}
	if len(refundKeys) > 0 {
		ids, lerr := q.ListUnknownActionsByIdempotencyKeys(ctx, gen.ListUnknownActionsByIdempotencyKeysParams{
			MerchantID: mid.UUID(), PspID: pspID, Keys: refundKeys,
		})
		if lerr != nil {
			e.Log.WarnContext(ctx, "reconcile: list unknown operations for observed Stripe refunds failed", "psp_id", pspID, logx.Err(lerr))
		} else {
			addIDs(ids)
		}
	}
	if len(unknownIDs) == 0 {
		return
	}
	store := intents.NewStore(e.Local.DB)
	for _, id := range unknownIDs {
		if werr := store.WakeOperation(ctx, id, now); werr != nil {
			e.Log.WarnContext(ctx, "reconcile: wake observed unknown Stripe operation failed", "psp_id", pspID, "intent_id", id, logx.Err(werr))
		}
	}
}
