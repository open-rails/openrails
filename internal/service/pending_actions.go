package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// PendingActionsPageSize bounds one GET /v1/pending-actions page so responses
// stay well under the Go client's 1 MiB response cap.
var PendingActionsPageSize = pagination.Size{
	Default: billing.PendingActionsDefaultLimit,
	Max:     billing.PendingActionsMaxLimit,
}

// ListPendingActions reads one cursor page of the merchant's live/held durable
// action queue directly from billing.actions (without decoding JSONB payloads),
// ordered by (next_attempt_at, id) ascending, alongside merchant-wide category
// totals computed independently of the current page or category filter.
func (s *Service) ListPendingActions(ctx context.Context, params billing.PendingActionsParams) (*billing.PendingActions, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var catFilter *string
	if params.Category != nil && *params.Category != "" {
		if !validPendingCategory(*params.Category) {
			return nil, api.Coded(billing.CodeInvalidQuery, "unknown pending action category "+string(*params.Category)).WithParam("category")
		}
		c := string(*params.Category)
		catFilter = &c
	}
	limit, err := PendingActionsPageSize.Limit(params.PageRequest)
	if err != nil {
		return nil, err
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return nil, err
	}

	now := s.now().UTC().Truncate(time.Microsecond)
	q := s.rt.DB.Gen(ctx)
	current, err := controls.Load(ctx, q, mid.UUID())
	if err != nil {
		return nil, fmt.Errorf("pending actions: load controls: %w", err)
	}

	disarmedHoldID, err := intents.DisarmedHoldID(ctx, q, mid.UUID())
	if err != nil {
		return nil, fmt.Errorf("pending actions: load arming hold: %w", err)
	}

	rows, err := q.ListPendingActionItems(ctx, gen.ListPendingActionItemsParams{
		MerchantID:         mid.UUID(),
		Category:           catFilter,
		AfterNextAttemptAt: afterAt,
		AfterID:            afterID,
		RowLimit:           PendingActionsPageSize.Fetch(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("pending actions: list actions: %w", err)
	}

	cut := pagination.Cut(rows, limit, func(r gen.ListPendingActionItemsRow) any {
		return pagination.TimeID{
			At: r.BillingAction.NextAttemptAt.UTC(),
			ID: r.BillingAction.ID,
		}
	})

	items := make([]billing.PendingActionItem, 0, len(cut.Items))
	methods := map[uuid.UUID]*billing.PendingActionPaymentMethod{}
	for _, r := range cut.Items {
		item, err := s.pendingActionFromRow(ctx, q, mid.UUID(), r.BillingAction, r.HasLiveCollection, current, disarmedHoldID, methods)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}

	s.populatePendingActionContacts(ctx, items)

	summaryRows, err := q.CountPendingActionCategories(ctx, mid.UUID())
	if err != nil {
		return nil, fmt.Errorf("pending actions: count categories: %w", err)
	}
	totals, err := pendingActionTotalsFromSummary(summaryRows)
	if err != nil {
		return nil, err
	}

	var nextCursor *string
	if cut.Next != "" {
		next := cut.Next
		nextCursor = &next
	}

	return &billing.PendingActions{
		At: now,
		Controls: billing.PendingActionControls{
			Writes:           current.Writes.String(),
			DestructiveArmed: current.DestructiveArmed,
			BookArmed:        current.BookArmed,
		},
		Items:      items,
		HasMore:    cut.HasMore || cut.Next != "",
		NextCursor: nextCursor,
		Totals:     totals,
	}, nil
}

func (s *Service) pendingActionFromRow(
	ctx context.Context,
	q *gen.Queries,
	mid uuid.UUID,
	row gen.BillingAction,
	hasLiveCollection bool,
	current controls.Controls,
	disarmedHoldID *uuid.UUID,
	methods map[uuid.UUID]*billing.PendingActionPaymentMethod,
) (billing.PendingActionItem, error) {
	nextAt := row.NextAttemptAt.UTC()
	reason := row.IntentType
	if row.OriginReason != nil && strings.TrimSpace(*row.OriginReason) != "" {
		reason = *row.OriginReason
	} else if row.LastFailureReason != nil && strings.TrimSpace(*row.LastFailureReason) != "" {
		reason = *row.LastFailureReason
	}
	blockers := pendingActionBlockers(ctx, row, current)
	canApprove := intents.ApprovableFor(row, true, disarmedHoldID)
	item := billing.PendingActionItem{
		ID:            billing.ProviderOperationID(row.ID).String(),
		Source:        billing.PendingActionSourceAction,
		Category:      billing.PendingActionCategory(row.Category),
		Kind:          row.IntentType,
		Status:        row.Status,
		Origin:        row.Origin,
		Reason:        reason,
		At:            nextAt,
		NextAttemptAt: &nextAt,
		Approved:      row.ApprovedAt != nil,
		ApprovedAt:    row.ApprovedAt,
		ApprovedBy:    row.ApprovedBy,
		Blockers:      blockers,
		CanApprove:    canApprove,
		CanDiscard:    intents.Discardable(row) && !hasLiveCollection,
		RequiresDestructiveConfirm: canApprove && (!intents.Approvable(row) ||
			intents.WaitsOnArming(row) && !current.DestructiveArmed),
	}
	if row.CustomerID != nil {
		id := billing.CustomerID(*row.CustomerID)
		item.CustomerID = &id
	}
	if row.SubscriptionID != nil {
		id := billing.SubscriptionID(*row.SubscriptionID)
		item.SubscriptionID = &id
	}
	if row.InvoiceID != nil {
		id := billing.InvoiceID(*row.InvoiceID)
		item.InvoiceID = &id
	}
	if row.PspID != nil {
		id := billing.PSPID(*row.PspID)
		item.PSPID = &id
	}
	if row.Rail != "" {
		rail := billing.Rail(row.Rail)
		item.Rail = &rail
	}
	if row.BlockedBy != nil {
		id := billing.IncidentID(*row.BlockedBy)
		item.BlockedBy = &id
	}
	if row.Amount != nil && row.Currency != nil && *row.Currency != "" {
		amt, err := moneyutil.FormatMoney(*row.Amount, *row.Currency)
		if err != nil {
			return item, err
		}
		cur := catalog.Currency(*row.Currency)
		item.Amount = &amt
		item.Currency = &cur
	}
	if row.PaymentMethodID != nil {
		pmID := billing.PaymentMethodID(*row.PaymentMethodID)
		item.PaymentMethodID = &pmID
		item.PaymentMethod = loadPendingMethod(ctx, q, mid, *row.PaymentMethodID, methods)
	}
	return item, nil
}

func (s *Service) populatePendingActionContacts(ctx context.Context, items []billing.PendingActionItem) {
	var customerIDs []billing.CustomerID
	for _, it := range items {
		if it.CustomerID != nil && !it.CustomerID.IsZero() {
			customerIDs = append(customerIDs, *it.CustomerID)
		}
	}
	if len(customerIDs) == 0 {
		return
	}
	contacts := s.CustomerContacts(ctx, customerIDs)
	for i := range items {
		if items[i].CustomerID != nil {
			items[i].CustomerContact = contacts[*items[i].CustomerID]
		}
	}
}

func loadPendingMethod(ctx context.Context, q *gen.Queries, mid, id uuid.UUID, cache map[uuid.UUID]*billing.PendingActionPaymentMethod) *billing.PendingActionPaymentMethod {
	if m, ok := cache[id]; ok {
		return m
	}
	row, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid, ID: id})
	if err != nil {
		return nil
	}
	pm := billing.PaymentMethodID(id)
	out := &billing.PendingActionPaymentMethod{ID: &pm, Brand: row.CardBrand, Last4: row.CardLast4}
	cache[id] = out
	return out
}

// ApprovePendingActions approves one or more waiting system actions.
// INVIOLABLE RULE: Per-action Approve NEVER bypasses ReadOnly or BookArmed=false
// (records pre-approval only; stays parked until Writes >= Limited and BookArmed = true).
func (s *Service) ApprovePendingActions(ctx context.Context, req billing.ApprovePendingActionsParams) (*billing.ApprovePendingActionsResult, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	reason, err := intents.ValidateOperatorReason(req.Reason)
	if err != nil {
		return nil, api.Coded(billing.CodeInvalidParam, err.Error()).WithParam("reason")
	}
	if len(req.IDs) == 0 || len(req.IDs) > billing.MaxBatchItems {
		return nil, api.Coded(billing.CodeInvalidParam, fmt.Sprintf("ids must name 1 to %d actions", billing.MaxBatchItems)).WithParam("ids")
	}
	ids := make([]uuid.UUID, 0, len(req.IDs))
	seen := map[uuid.UUID]bool{}
	for _, id := range req.IDs {
		if id.IsZero() {
			return nil, api.Coded(billing.CodeInvalidParam, "ids must contain valid action ids").WithParam("ids")
		}
		if !seen[id.UUID()] {
			seen[id.UUID()] = true
			ids = append(ids, id.UUID())
		}
	}

	res, err := intents.NewStore(s.rt.DB).Approve(ctx, intents.ApproveRequest{
		IDs:                  ids,
		Reason:               reason,
		At:                   s.now(),
		DestructiveConfirmed: req.DestructiveConfirmed,
		Admissions:           s.rt.DestructiveAdmissions,
	})
	if err != nil {
		return nil, err
	}
	out := &billing.ApprovePendingActionsResult{
		Approved: make([]billing.ProviderOperationID, 0, len(res.Approved)),
		Skipped:  make([]billing.PendingActionSkip, 0, len(res.Skipped)),
	}
	for _, row := range res.Approved {
		out.Approved = append(out.Approved, billing.ProviderOperationID(row.ID))
	}
	for _, row := range res.Skipped {
		out.Skipped = append(out.Skipped, billing.PendingActionSkip{
			ID:     billing.ProviderOperationID(row.ID).String(),
			Source: billing.PendingActionSourceAction,
			Reason: "not a waiting system action, already approved, already submitted, or needs destructive confirmation",
		})
	}
	return out, nil
}

// DiscardPendingActions permanently discards unsubmitted staged actions.
// Works under any write posture including ReadOnly.
func (s *Service) DiscardPendingActions(ctx context.Context, req billing.DiscardPendingActionsParams) (*billing.DiscardPendingActionsResult, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if s.rt.DestructiveAdmissions != nil {
		ctx = destructive.BindAdmissions(ctx, s.rt.DestructiveAdmissions)
	}
	if _, err := merchant.Require(ctx); err != nil {
		return nil, err
	}
	reason, err := intents.ValidateOperatorReason(req.Reason)
	if err != nil {
		return nil, api.Coded(billing.CodeInvalidParam, err.Error()).WithParam("reason")
	}

	refs, err := resolveDiscardRefs(req)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 || len(refs) > billing.MaxBatchItems {
		return nil, api.Coded(billing.CodeInvalidParam, fmt.Sprintf("must name 1 to %d items to discard", billing.MaxBatchItems)).WithParam("ids")
	}

	// Parse and validate EVERY ref before performing any writes.
	var actionIDs []uuid.UUID
	for _, ref := range refs {
		switch ref.Source {
		case billing.PendingActionSourceAction:
			id, perr := parseActionRefID(ref.ID)
			if perr != nil {
				return nil, api.Coded(billing.CodeInvalidParam, "invalid action id "+ref.ID).WithParam("ids")
			}
			actionIDs = append(actionIDs, id)
		default:
			return nil, api.Coded(billing.CodeInvalidParam, "unknown pending action source "+string(ref.Source)).WithParam("source")
		}
	}

	out := &billing.DiscardPendingActionsResult{
		Discarded: []billing.PendingActionRef{},
		Skipped:   []billing.PendingActionSkip{},
	}

	if len(actionIDs) > 0 {
		res, err := intents.NewStore(s.rt.DB).Discard(ctx, intents.DiscardRequest{
			Filter: intents.CancelFilter{IDs: actionIDs},
			Reason: reason,
		}, s.now())
		if err != nil {
			return nil, err
		}
		found := map[uuid.UUID]bool{}
		for _, d := range res.Discarded {
			found[d.Action.ID] = true
			out.Discarded = append(out.Discarded, billing.PendingActionRef{
				ID:     billing.ProviderOperationID(d.Action.ID).String(),
				Source: billing.PendingActionSourceAction,
			})
		}
		for _, sk := range res.Skipped {
			found[sk.ID] = true
			out.Skipped = append(out.Skipped, billing.PendingActionSkip{
				ID:     billing.ProviderOperationID(sk.ID).String(),
				Source: billing.PendingActionSourceAction,
				Reason: "action is in flight, already submitted, or bound to a live collection",
			})
		}
		for _, id := range actionIDs {
			if !found[id] {
				out.Skipped = append(out.Skipped, billing.PendingActionSkip{
					ID:     billing.ProviderOperationID(id).String(),
					Source: billing.PendingActionSourceAction,
					Reason: "action not found or already terminal",
				})
			}
		}
	}

	return out, nil
}

func resolveDiscardRefs(req billing.DiscardPendingActionsParams) ([]billing.PendingActionRef, error) {
	seen := map[string]bool{}
	var refs []billing.PendingActionRef
	add := func(id string, src billing.PendingActionSource) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if src == "" {
			src = billing.PendingActionSourceAction
		}
		k := string(src) + ":" + id
		if !seen[k] {
			seen[k] = true
			refs = append(refs, billing.PendingActionRef{ID: id, Source: src})
		}
	}
	for _, item := range req.Items {
		add(item.ID, item.Source)
	}
	for _, id := range req.IDs {
		add(id, req.Source)
	}
	return refs, nil
}

func parseActionRefID(raw string) (uuid.UUID, error) {
	if id, err := billing.ParseProviderOperationID(raw); err == nil && !id.IsZero() {
		return id.UUID(), nil
	}
	return uuid.Parse(strings.TrimSpace(raw))
}

func validPendingCategory(c billing.PendingActionCategory) bool {
	return slices.Contains(billing.PendingActionCategories(), c)
}

func pendingActionBlockers(ctx context.Context, in gen.BillingAction, c controls.Controls) []billing.PendingActionBlocker {
	out := []billing.PendingActionBlocker{}
	for _, h := range intents.MerchantHolds(ctx, in, c) {
		if h.Type == incidents.ReplicasDisagree {
			out = append(out, billing.BlockerReadonly)
			continue
		}
		switch h.Subject {
		case incidents.ControlReadonly:
			out = append(out, billing.BlockerReadonly)
		case incidents.ControlLimited:
			out = append(out, billing.BlockerLimited)
		case incidents.ControlDisarmed:
			out = append(out, billing.BlockerDestructiveDisarmed)
		}
	}
	return out
}

func pendingActionTotalsFromSummary(rows []gen.CountPendingActionCategoriesRow) ([]billing.PendingActionTotal, error) {
	counts := map[billing.PendingActionCategory]int{}
	type accum struct {
		count  int
		amount int64
	}
	charged := map[catalog.Currency]*accum{}
	for _, r := range rows {
		cat := billing.PendingActionCategory(r.Category)
		if cat == billing.PendingActionCharge && r.Currency != nil && *r.Currency != "" {
			cur := catalog.Currency(*r.Currency)
			t := charged[cur]
			if t == nil {
				t = &accum{}
				charged[cur] = t
			}
			t.count += int(r.ItemCount)
			t.amount += r.TotalAmount
			continue
		}
		counts[cat] += int(r.ItemCount)
	}
	out := []billing.PendingActionTotal{}
	currencies := make([]catalog.Currency, 0, len(charged))
	for c := range charged {
		currencies = append(currencies, c)
	}
	slices.Sort(currencies)
	for _, c := range currencies {
		cur := c
		amt, err := moneyutil.FormatMoney(charged[c].amount, string(c))
		if err != nil {
			return nil, err
		}
		out = append(out, billing.PendingActionTotal{
			Category: billing.PendingActionCharge,
			Count:    charged[c].count,
			Currency: &cur,
			Amount:   &amt,
		})
	}
	for _, c := range billing.PendingActionCategories() {
		if n := counts[c]; n > 0 {
			out = append(out, billing.PendingActionTotal{Category: c, Count: n})
		}
	}
	return out, nil
}
