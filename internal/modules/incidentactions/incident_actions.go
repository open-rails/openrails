package incidentactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// ActOnIncident approves one of the open incident's actions, saying why: it
// re-checks the facts it acts on before anything is sent (incident_facts_moved
// when they moved), runs its work, records on each item who approved it, and
// reloads the incident view. A hold's release and discard act on the
// operations it holds.
func (s *Service) ActOnIncident(ctx context.Context, row gen.BillingIncident, mid uuid.UUID, action incidents.Action, req billing.IncidentActionParams) (billing.IncidentActionResult, error) {
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len(reason) > 1024 {
		return billing.IncidentActionResult{}, api.Coded(billing.CodeInvalidParam, "an action says why (at most 1024 bytes)").WithParam("reason")
	}
	t, _ := incidents.Lookup(row.Type)
	spec, known := incidents.Spec(action)
	switch {
	case !known || !t.Offers(action, row.Subject) || mid == uuid.Nil:
		return billing.IncidentActionResult{}, api.Coded(billing.CodeIncidentNotActionable, "a "+row.Type+" incident offers no action "+string(action))
	case row.State != incidents.StateOpen:
		return billing.IncidentActionResult{}, api.Coded(billing.CodeResourceConflict, "the incident is "+row.State)
	case (action == incidents.ActionConfirmSale) != (strings.TrimSpace(req.TransactionID) != ""):
		return billing.IncidentActionResult{}, api.Coded(billing.CodeInvalidParam, "confirm_sale, and only it, names the sale's transaction").WithParam("transaction_id")
	case action == incidents.ActionConfirmSale && len(req.Items) > 1:
		return billing.IncidentActionResult{}, api.Coded(billing.CodeInvalidParam, "confirm_sale confirms one sale").WithParam("items")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.IncidentActionResult{}, err
	}
	defer release()

	var done []billing.IncidentActionDone
	if spec.On == incidents.OnOperations {
		done, err = s.actOnHeld(ctx, row, mid, action, req, reason)
	} else {
		done, err = s.actOnItems(ctx, row, mid, action, req, reason)
	}
	if err != nil {
		return billing.IncidentActionResult{}, err
	}
	q := s.rt.DB.Gen(ctx)
	updated, err := q.GetIncident(ctx, gen.GetIncidentParams{ID: row.ID, MerchantID: &mid})
	if err != nil {
		return billing.IncidentActionResult{}, fmt.Errorf("incident acted on but failed to reload: %w", err)
	}
	out, err := incidents.Views(ctx, q, []gen.BillingIncident{updated}, s.now())
	if err != nil {
		return billing.IncidentActionResult{}, fmt.Errorf("incident acted on but failed to reload: %w", err)
	}
	return billing.IncidentActionResult{Incident: out[0], Done: done}, nil
}

// actionDone is what an action did to one item: its execution, and the
// provider operations it queued (none: the work completed), or why it left
// it.
type actionDone struct {
	execution map[string]any
	intents   []uuid.UUID
	skipped   string
}

// factsMoved is a re-check that found the incident's facts no longer hold:
// nothing was sent.
type factsMoved struct{ msg string }

func (e *factsMoved) Error() string { return e.msg }

func factsMovedf(format string, args ...any) error {
	return &factsMoved{msg: fmt.Sprintf(format, args...)}
}

// itemWork runs one item's checked action.
type itemWork func(ctx context.Context) (actionDone, error)

// itemAction re-checks one open item's facts with its params (its
// recommendation's) and prepares its work, sending nothing: the work runs
// once every named item passed its check.
type itemAction struct {
	check func(s *Service, ctx context.Context, row gen.BillingIncident, item gen.BillingIncidentItem, params map[string]any, reason string) (itemWork, error)
	// recommended: it acts on what the item's own recommendation names, and
	// is refused on an item that recommends no such action.
	recommended bool
	// immediate: the action queues no provider operation; its effect's own
	// transaction records and clears the item atomically.
	immediate bool
}

var itemActions = map[incidents.Action]itemAction{
	incidents.ActionAdoptOrRevive:          {(*Service).adoptOrRevive, true, true},
	incidents.ActionRefundCharge:           {(*Service).refundCharge, true, false},
	incidents.ActionCancelAndRefund:        {(*Service).cancelAndRefund, true, false},
	incidents.ActionCancelProviderSchedule: {(*Service).cancelProviderSchedule, true, false},
	incidents.ActionCreditAndTakeover:      {(*Service).creditAndTakeover, true, false},
	incidents.ActionRevokeAccess:           {(*Service).revokeAccess, true, true},
	incidents.ActionGrantAccess:            {(*Service).grantAccess, true, true},
	incidents.ActionCancelOperation:        {(*Service).cancelOperation, false, true},
	incidents.ActionChargeFromNow:          {(*Service).chargeFromNow, false, true},
	incidents.ActionEndSubscription:        {(*Service).endSubscription, false, true},
	incidents.ActionSoftDeleteSubscription: {(*Service).softDeleteSubscription, true, true},
	incidents.ActionConfirmSale:            {(*Service).confirmSale, false, true},
	incidents.ActionReleaseSale:            {(*Service).releaseSale, false, true},
}

// actOnItems re-checks every named item's facts, else the incident's one
// open item's, sending nothing until all of them hold, then acts on each in
// order. An item acted on before with the action answers what its record
// states and is not acted on again.
func (s *Service) actOnItems(ctx context.Context, row gen.BillingIncident, mid uuid.UUID, action incidents.Action, req billing.IncidentActionParams, reason string) ([]billing.IncidentActionDone, error) {
	act, built := itemActions[action]
	recovery := action.IsRenewalRecovery()
	switch {
	case !built:
		return nil, api.Coded(billing.CodeIncidentNotActionable, string(action)+" is declared but not built yet")
	case len(req.Operations) > 0 || req.Expect != nil && !recovery:
		return nil, api.Coded(billing.CodeInvalidParam, string(action)+" acts on items, not operations").WithParam("operations")
	case req.Expect != nil && len(req.Items) > 0:
		return nil, api.Coded(billing.CodeInvalidParam, "name items or give the expected open item count").WithParam("expect")
	}
	var items []gen.BillingIncidentItem
	var err error
	if req.Expect != nil {
		items, err = s.expectedItems(ctx, row.ID, action, *req.Expect)
	} else {
		items, err = s.namedItems(ctx, row, req.Items)
	}
	if err != nil {
		return nil, err
	}
	actor := billingauth.ActorIdentity(ctx)
	q := s.rt.DB.Gen(ctx)
	done := make([]billing.IncidentActionDone, len(items))
	works := make([]itemWork, len(items))
	for i, item := range items {
		d, replayed, err := recorded(ctx, q, mid, item, action)
		if err != nil {
			var apiErr *api.APIError
			if errors.As(err, &apiErr) {
				return nil, apiErr
			}
			return nil, fmt.Errorf("read the item's earlier approval failed: %w", err)
		}
		if replayed {
			done[i] = d
			continue
		}
		if item.ClearedAt != nil {
			if recovery {
				detail := "the item is no longer open"
				d.Outcome, d.Detail = billing.IncidentActionSkipped, &detail
				done[i] = d
				continue
			}
			return nil, api.Coded(billing.CodeInvalidParam, "the incident holds no open item "+item.Key).WithParam("items")
		}
		params, recommended := itemParams(row, item, action)
		if action == incidents.ActionConfirmSale {
			params = map[string]any{"transaction_id": req.TransactionID}
		}
		if act.recommended && !recommended {
			return nil, api.Coded(billing.CodeIncidentNotActionable, "item "+item.Key+" offers no "+string(action)+"; nothing was sent").WithParam("items")
		}
		if works[i], err = act.check(s, ctx, row, item, params, reason); err != nil {
			return nil, s.refuseAction(ctx, row, mid, action, actor, item.Key, err, false, nil)
		}
	}
	ran := false
	for i, work := range works {
		if work == nil {
			continue
		}
		// What the work commits can end the item's condition, and a converge
		// or health pass can run before Acted: each operation it queues
		// records the approval first (incidents.Queued), and a local effect
		// with no operation records it in its own transaction (incidents.Applied).
		workCtx := incidents.Approving(ctx, row.ID, items[i].Key, action, actor, reason, act.immediate)
		out, err := work(workCtx)
		if err != nil {
			return nil, s.refuseAction(ctx, row, mid, action, actor, items[i].Key, err, ran, done[:i])
		}
		d := billing.IncidentActionDone{Key: items[i].Key, Outcome: billing.IncidentActionCompleted, Operations: []billing.ProviderOperationID{}, Execution: out.execution}
		if d.Execution == nil {
			d.Execution = map[string]any{}
		}
		if out.skipped != "" {
			d.Outcome, d.Detail = billing.IncidentActionSkipped, &out.skipped
			done[i] = d
			continue
		}
		ran = true
		if err := incidents.Acted(ctx, q, mid, row.ID, items[i].Key, action, actor, reason, out.intents); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("the action ran but could not be recorded: %w", err)
		}
		if len(out.intents) > 0 {
			d.Outcome, d.Operations = billing.IncidentActionQueued, incidents.Operations(out.intents)
		}
		done[i] = d
	}
	return done, nil
}

func (s *Service) expectedItems(ctx context.Context, incidentID uuid.UUID, action incidents.Action, expect int) ([]gen.BillingIncidentItem, error) {
	if expect < 0 || expect >= math.MaxInt32 {
		return nil, api.Coded(billing.CodeInvalidParam, fmt.Sprintf("expect counts the open items: 0 to %d", math.MaxInt32-1)).WithParam("expect")
	}
	q := s.rt.DB.Gen(ctx)
	items, err := q.ListIncidentItems(ctx, gen.ListIncidentItemsParams{IncidentID: incidentID, RowLimit: int32(expect) + 1})
	if err != nil {
		return nil, fmt.Errorf("list open incident items: %w", err)
	}
	if len(items) != expect {
		count, err := q.CountOpenIncidentItems(ctx, incidentID)
		if err != nil {
			return nil, fmt.Errorf("count open incident items: %w", err)
		}
		return nil, api.Coded(billing.CodeExpectedCountMismatch, fmt.Sprintf("expected %d open items and found %d. %s acted on none", expect, count, action)).
			WithParam("expect").WithMetadata(map[string]any{"count": count})
	}
	return items, nil
}

// refuseAction answers the refusal of item key's action: a re-check that
// found its facts moved (incident_facts_moved), else a failure the incident
// notes. ran: work of the items before it ran; before is what the call did
// to them (metadata done), each answering the same again when named again.
func (s *Service) refuseAction(ctx context.Context, row gen.BillingIncident, mid uuid.UUID, action incidents.Action, actor, key string, err error, ran bool, before []billing.IncidentActionDone) *api.APIError {
	sent := "nothing was sent"
	if ran {
		sent = "the items before it were acted on (metadata.done); naming them again answers what they did"
	}
	var out *api.APIError
	var moved *factsMoved
	if errors.As(err, &moved) {
		out = api.Coded(billing.CodeIncidentFactsMoved, "item "+key+": "+moved.msg+"; "+sent).WithParam("items")
	} else {
		if nerr := incidents.Failed(ctx, s.rt.DB.Gen(ctx), mid, row.ID, action, actor, err); nerr != nil && s.Log != nil {
			s.Log.ErrorContext(ctx, "incident action: the failure could not be noted", logx.Err(nerr), "incident_id", row.ID)
		}
		out = s.incidentActionRefusal(err)
		out.Message = "item " + key + ": " + out.Message + "; " + sent
	}
	if len(before) > 0 {
		metadata := map[string]any{"done": before}
		for k, v := range out.Metadata {
			metadata[k] = v
		}
		out.Metadata = metadata
	}
	return out
}

// namedItems are the incident's items keys names, open or acted on, else
// its one open item.
func (s *Service) namedItems(ctx context.Context, row gen.BillingIncident, keys []string) ([]gen.BillingIncidentItem, error) {
	q := s.rt.DB.Gen(ctx)
	if len(keys) == 0 {
		open, err := q.ListIncidentItems(ctx, gen.ListIncidentItemsParams{IncidentID: row.ID, RowLimit: 2})
		if err != nil {
			return nil, fmt.Errorf("load incident items failed: %w", err)
		}
		if len(open) != 1 {
			return nil, api.Coded(billing.CodeInvalidParam, "name the items to act on: the incident holds "+strconv.Itoa(len(open))+" or more open").WithParam("items")
		}
		return open, nil
	}
	if len(keys) > billing.MaxBatchItems {
		return nil, api.Coded(billing.CodeInvalidParam, fmt.Sprintf("items names 1 to %d items", billing.MaxBatchItems)).WithParam("items")
	}
	out := make([]gen.BillingIncidentItem, 0, len(keys))
	seen := map[string]bool{}
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if seen[key] {
			continue
		}
		seen[key] = true
		item, err := q.GetIncidentItem(ctx, gen.GetIncidentItemParams{IncidentID: row.ID, Key: key})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, api.Coded(billing.CodeInvalidParam, "the incident holds no item "+key).WithParam("items")
		}
		if err != nil {
			return nil, fmt.Errorf("load incident item failed: %w", err)
		}
		out = append(out, item)
	}
	return out, nil
}

// recorded is what an earlier approval of action on item did, as the item
// records it: completed, queued while an operation it queued may still run,
// or skipped once its work ended without all of it succeeding. False when
// none did, or when a retryable action's every operation failed: it then runs
// again, keyed to this attempt (approvalAttempt).
func recorded(ctx context.Context, q *gen.Queries, mid uuid.UUID, item gen.BillingIncidentItem, action incidents.Action) (billing.IncidentActionDone, bool, error) {
	d := billing.IncidentActionDone{Key: item.Key, Outcome: billing.IncidentActionCompleted, Operations: incidents.Operations(item.IntentIds), Execution: map[string]any{}}
	if item.Action == nil {
		return d, false, nil
	}
	if *item.Action != string(action) {
		if item.ClearedAt != nil {
			return d, false, nil
		}
		if len(item.IntentIds) == 0 {
			return d, false, api.Coded(billing.CodeResourceConflict, "item "+item.Key+" already has "+*item.Action+" in progress")
		}
		status, err := operationStatuses(ctx, q, mid, item.IntentIds)
		if err != nil {
			return d, false, err
		}
		if end := endOf(item, status); end.Retry && retryable[action] {
			return d, false, nil
		}
		return d, false, api.Coded(billing.CodeResourceConflict, "item "+item.Key+" already has approved action "+*item.Action)
	}
	if item.ClearedAt != nil {
		return d, true, nil
	}
	if len(item.IntentIds) == 0 {
		return d, false, nil
	}
	status, err := operationStatuses(ctx, q, mid, item.IntentIds)
	if err != nil {
		return d, false, err
	}
	switch end := endOf(item, status); {
	case end.Retry && retryable[action]:
		return d, false, nil
	case len(end.Failed) > 0:
		detail := "its work did not complete (" + strings.Join(operationNames(end.Failed), ", ") + " did not succeed): dismiss it once handled"
		d.Outcome, d.Detail = billing.IncidentActionSkipped, &detail
		return d, true, nil
	}
	for _, id := range item.IntentIds {
		if s, found := status[id]; found && s != intents.StatusSucceeded {
			d.Outcome = billing.IncidentActionQueued
		}
	}
	return d, true, nil
}

// retryable are the actions approved again once their every operation
// failed: each keys its operations to the attempt (approvalAttempt), a refund
// by its incident and attempt (incidentRefundKey), a provider stop by its
// admission (providerStop), so a retry reserves and sends operations of its
// own. Any other's failed item, and one whose work partly succeeded, is
// dismissed, never retried.
var retryable = map[incidents.Action]bool{incidents.ActionRefundCharge: true, incidents.ActionCancelAndRefund: true,
	incidents.ActionCancelProviderSchedule: true}

// failedWork reports an operation that ended without succeeding: final, and
// never reached its provider to effect.
func failedWork(status string) bool {
	return status == intents.StatusFailedTerminal || status == intents.StatusSuperseded || status == intents.StatusDiscarded || status == intents.StatusExpired
}

// ApprovalEnd is how an approval's work ended once none of it may still run:
// Failed, its operations that ended without succeeding (none while one may
// still run, or when every one succeeded), and Retry, whether every one did.
type ApprovalEnd struct {
	Failed []uuid.UUID
	Retry  bool
}

// endOf is how the open, acted item's work ended, by its operations'
// statuses. Open schedule stops require evidence of success; other missing
// operation history counts as done.
func endOf(item gen.BillingIncidentItem, status map[uuid.UUID]string) ApprovalEnd {
	if item.Action == nil || item.ClearedAt != nil || len(item.IntentIds) == 0 {
		return ApprovalEnd{}
	}
	var failed []uuid.UUID
	for _, id := range item.IntentIds {
		switch s, found := status[id]; {
		case failedWork(s) || (!found && *item.Action == string(incidents.ActionCancelProviderSchedule)):
			failed = append(failed, id)
		case !found || s == intents.StatusSucceeded:
		default:
			return ApprovalEnd{}
		}
	}
	return ApprovalEnd{Failed: failed, Retry: len(failed) == len(item.IntentIds)}
}

// operationNames are ids in their wire spelling.
func operationNames(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, billing.ProviderOperationID(id).String())
	}
	return out
}

// operationStatuses are the statuses of the merchant's operations ids
// names, by id.
func operationStatuses(ctx context.Context, q *gen.Queries, mid uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	if len(ids) == 0 || mid == uuid.Nil {
		return out, nil
	}
	rows, err := q.IntentStatuses(ctx, gen.IntentStatusesParams{MerchantID: mid, Ids: ids})
	if err != nil {
		return nil, err
	}
	for _, in := range rows {
		out[in.ID] = in.Status
	}
	return out, nil
}

// ApprovalEnds are how the items' approvals ended (endOf), by key, from one
// read of their operations.
func ApprovalEnds(ctx context.Context, q *gen.Queries, mid uuid.UUID, items []gen.BillingIncidentItem) (map[string]ApprovalEnd, error) {
	var ids []uuid.UUID
	for _, item := range items {
		if item.Action != nil && item.ClearedAt == nil {
			ids = append(ids, item.IntentIds...)
		}
	}
	status, err := operationStatuses(ctx, q, mid, ids)
	if err != nil {
		return nil, err
	}
	out := map[string]ApprovalEnd{}
	for _, item := range items {
		out[item.Key] = endOf(item, status)
	}
	return out, nil
}

// ItemOffers are the item actions a person may approve on item now: none
// on a deployment's or a closed incident, or an item cleared, or acted on
// unless every operation of its approval failed (retry), and then only a
// retryable action; one its recommendation must name only where it names it.
func ItemOffers(row gen.BillingIncident, item gen.BillingIncidentItem, retry bool) []string {
	out := []string{}
	if row.MerchantID == nil || row.State != incidents.StateOpen || item.ClearedAt != nil || item.Action != nil && !retry {
		return out
	}
	t, _ := incidents.Lookup(row.Type)
	for _, action := range t.Actions {
		act, built := itemActions[action]
		if !built || !t.Offers(action, row.Subject) || item.Action != nil && !retryable[action] {
			continue
		}
		if _, recommended := itemParams(row, item, action); act.recommended && !recommended {
			continue
		}
		if (action == incidents.ActionConfirmSale || action == incidents.ActionReleaseSale) && !nmiSaleItem(item) {
			continue
		}
		out = append(out, string(action))
	}
	return out
}

// itemParams are the params of the item's own offered action: from its body's
// actions map, or the incident's evidence for the item that is the incident's
// subject itself and has no body. False when the item offers no such action:
// another item's offers are never this one's.
func itemParams(row gen.BillingIncident, item gen.BillingIncidentItem, action incidents.Action) (map[string]any, bool) {
	raw := item.Body
	if len(raw) == 0 && item.Key == incidents.SubjectKey(row) {
		raw = row.Evidence
	}
	evidence := map[string]any{}
	if len(raw) == 0 || json.Unmarshal(raw, &evidence) != nil {
		return map[string]any{}, false
	}
	offers, ok := recommend.FromEvidence(evidence)
	if !ok {
		return map[string]any{}, false
	}
	params, ok := offers.Params(string(action))
	if !ok {
		return map[string]any{}, false
	}
	return params, true
}

// actOnHeld releases (approves) or discards (cancels) the operations a hold
// holds: those named, else every one parked on it, which must number the
// person's expect.
func (s *Service) actOnHeld(ctx context.Context, row gen.BillingIncident, mid uuid.UUID, action incidents.Action, req billing.IncidentActionParams, reason string) ([]billing.IncidentActionDone, error) {
	ctx = destructive.BindAdmissions(ctx, s.rt.DestructiveAdmissions)
	q := s.rt.DB.Gen(ctx)
	switch {
	case len(req.Items) > 0:
		return nil, api.Coded(billing.CodeInvalidParam, string(action)+" acts on the operations the hold holds, not items").WithParam("items")
	case len(req.Operations) > billing.MaxBatchItems:
		return nil, api.Coded(billing.CodeInvalidParam, fmt.Sprintf("operations names 1 to %d operations", billing.MaxBatchItems)).WithParam("operations")
	case len(req.Operations) > 0 && req.Expect != nil:
		return nil, api.Coded(billing.CodeInvalidParam, string(action)+" names its operations or expects every one held, not both").WithParam("expect")
	case len(req.Operations) == 0 && req.Expect == nil:
		return nil, api.Coded(billing.CodeInvalidParam, string(action)+" names its operations, or expects how many the hold holds to act on every one").WithParam("expect")
	}
	var ids []uuid.UUID
	var done []billing.IncidentActionDone
	if len(req.Operations) == 0 {
		expect := *req.Expect
		if expect < 0 || expect >= math.MaxInt32 {
			return nil, api.Coded(billing.CodeInvalidParam, fmt.Sprintf("expect counts the operations the hold holds: 0 to %d", math.MaxInt32-1)).WithParam("expect")
		}
		// One past expect tells a count that grew since it was read.
		held, err := q.ListHeldOperations(ctx, gen.ListHeldOperationsParams{MerchantID: mid, IncidentID: row.ID, RowLimit: int32(expect) + 1})
		if err != nil {
			return nil, fmt.Errorf("list held operations failed: %w", err)
		}
		if len(held) != expect {
			waiting, err := incidents.Held(ctx, q, row.ID)
			if err != nil {
				return nil, fmt.Errorf("count held operations failed: %w", err)
			}
			return nil, api.Coded(billing.CodeExpectedCountMismatch, fmt.Sprintf("the hold holds %d operations, not %d; %s acted on none", waiting.Operations, expect, action)).
				WithParam("expect").WithMetadata(map[string]any{"count": waiting.Operations})
		}
		ids = held
	}
	for _, op := range req.Operations {
		in, err := q.GetAction(ctx, gen.GetActionParams{MerchantID: mid, ID: op.UUID()})
		if errors.Is(err, pgx.ErrNoRows) || op.IsZero() {
			return nil, api.Coded(billing.CodeInvalidParam, "provider operation "+op.String()+" is not the merchant's").WithParam("operations")
		}
		if err != nil {
			return nil, fmt.Errorf("load provider operation failed: %w", err)
		}
		if in.BlockedBy == nil || *in.BlockedBy != row.ID {
			detail := "the incident does not hold it"
			done = append(done, billing.IncidentActionDone{Key: op.String(), Outcome: billing.IncidentActionSkipped, Operations: []billing.ProviderOperationID{op}, Detail: &detail, Execution: map[string]any{}})
			continue
		}
		ids = append(ids, op.UUID())
	}
	if len(ids) == 0 {
		return done, nil
	}
	decided, skipped := map[uuid.UUID]bool{}, map[uuid.UUID]string{}
	if action == incidents.ActionReleaseHeld {
		out, err := intents.NewStore(s.rt.DB).Approve(ctx, intents.ApproveRequest{IDs: ids, Reason: reason, At: s.now()})
		if err != nil {
			return nil, err
		}
		for _, in := range out.Approved {
			decided[in.ID] = true
		}
		for _, in := range out.Skipped {
			skipped[in.ID] = "it is no waiting system operation, or a person approved it before"
		}
	} else {
		out, err := intents.NewStore(s.rt.DB).Cancel(ctx, intents.CancelRequest{Filter: intents.CancelFilter{IDs: ids}, Reason: reason})
		if err != nil {
			return nil, err
		}
		for _, c := range out.Canceled {
			decided[c.Intent.ID] = true
		}
		for _, in := range out.Skipped {
			skipped[in.ID] = "it may be running or have reached its provider"
		}
	}
	for _, id := range ids {
		op := billing.ProviderOperationID(id)
		d := billing.IncidentActionDone{Key: op.String(), Outcome: billing.IncidentActionCompleted, Operations: []billing.ProviderOperationID{op}, Execution: map[string]any{}}
		if !decided[id] {
			why := skipped[id]
			if why == "" {
				why = "it was not decided"
			}
			d.Outcome, d.Detail = billing.IncidentActionSkipped, &why
		}
		done = append(done, d)
	}
	return done, nil
}

// incidentParamError marks operator-fixable input problems (bad/missing
// params, unsupported rail).
type incidentParamError struct{ msg string }

func (e *incidentParamError) Error() string { return e.msg }

func paramErrorf(format string, args ...any) error {
	return &incidentParamError{msg: fmt.Sprintf(format, args...)}
}

// incidentActionRefusal answers a failed action: operator input problems are
// invalid_param, a refused refund keeps its code, anything else is
// incident_action_failed. The incident stays open in every case.
func (s *Service) incidentActionRefusal(err error) *api.APIError {
	message := "the action failed; the incident stays open: " + err.Error()
	var param *incidentParamError
	if errors.As(err, &param) {
		return api.Coded(billing.CodeInvalidParam, message)
	}
	if refusal := s.refusalOf(err); refusal != nil {
		out := *refusal
		out.Message = message
		return &out
	}
	var refusal *api.APIError
	if errors.As(err, &refusal) {
		out := *refusal
		out.Message = message
		return &out
	}
	return api.Coded(billing.CodeIncidentActionFailed, message)
}

// paramAmount parses an `amount` param as an exact positive int64 in native
// units at the payment currency's scale (RefundPaymentParams.Amount): a
// json.Number integer (params decode with UseNumber) or a decimal string. A
// float64 is refused, never truncated.
func paramAmount(raw any) (int64, error) {
	const want = "recommendation param \"amount\" must be a positive integer in native units at the payment currency's scale"
	var text string
	switch v := raw.(type) {
	case json.Number:
		text = v.String()
	case string:
		text = strings.TrimSpace(v)
	case float64, float32:
		return 0, paramErrorf(want + ", not a floating-point value")
	default:
		return 0, paramErrorf(want)
	}
	amount, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, paramErrorf(want+" (got %q)", text)
	}
	if amount <= 0 {
		return 0, paramErrorf(want)
	}
	return amount, nil
}

func paramString(params map[string]any, key string) string {
	if v, ok := params[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func paramUUID(params map[string]any, key string) (uuid.UUID, error) {
	raw := paramString(params, key)
	if raw == "" {
		return uuid.Nil, paramErrorf("recommendation param %q is required", key)
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, paramErrorf("recommendation param %q is not a valid uuid: %s", key, raw)
	}
	return id, nil
}

// paramTypedID reads a typed id param in its wire spelling; the bare UUID is
// refused like everywhere else on the wire.
func paramTypedID[T interface{ IsZero() bool }](params map[string]any, key string, parse func(string) (T, error)) (T, error) {
	var zero T
	raw := paramString(params, key)
	if raw == "" {
		return zero, paramErrorf("recommendation param %q is required", key)
	}
	id, err := parse(raw)
	if err != nil || id.IsZero() {
		return zero, paramErrorf("recommendation param %q is not a valid id: %s", key, raw)
	}
	return id, nil
}

func paramOptionalTypedID[T interface{ IsZero() bool }](params map[string]any, key string, parse func(string) (T, error)) (T, bool, error) {
	var zero T
	if params[key] == nil || paramString(params, key) == "" {
		return zero, false, nil
	}
	id, err := paramTypedID(params, key, parse)
	if err != nil {
		return zero, false, err
	}
	return id, true, nil
}
