package reconcile

import (
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/logx"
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
	unreadable := failures.New("charges")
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
