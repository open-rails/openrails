package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const pendingActionsPage = 500

// ListPendingActions reads the merchant's live/held durable action queue
// directly from billing.actions (without decoding JSONB payloads), unioned with
// pending billing.webhook_deliveries and scheduled openrails.customer_notice
// River jobs while writes are ReadOnly.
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

	now := s.now().UTC().Truncate(time.Microsecond)
	q := s.rt.DB.Gen(ctx)
	current, err := controls.Load(ctx, q, mid.UUID())
	if err != nil {
		return nil, fmt.Errorf("pending actions: load controls: %w", err)
	}

	items := []billing.PendingActionItem{}
	methods := map[uuid.UUID]*billing.PendingActionPaymentMethod{}

	// 1. Live/held billing.actions rows (read directly from indexed columns).
	if catFilter == nil || (*catFilter != string(billing.PendingActionWebhook) && *catFilter != string(billing.PendingActionMessage)) {
		after := uuid.Nil
		for {
			rows, err := q.ListPendingActionItems(ctx, gen.ListPendingActionItemsParams{
				MerchantID: mid.UUID(),
				Category:   catFilter,
				AfterID:    after,
				RowLimit:   pendingActionsPage,
			})
			if err != nil {
				return nil, fmt.Errorf("pending actions: list actions: %w", err)
			}
			for _, r := range rows {
				item, err := s.pendingActionFromRow(ctx, q, mid.UUID(), r.BillingAction, r.HasLiveCollection, current, methods)
				if err != nil {
					return nil, err
				}
				items = append(items, item)
			}
			if len(rows) < pendingActionsPage {
				break
			}
			after = rows[len(rows)-1].BillingAction.ID
		}
	}

	// 2 & 3. While ReadOnly, union held webhook deliveries and held customer notices.
	if current.Posture().ReadOnly() {
		if catFilter == nil || *catFilter == string(billing.PendingActionWebhook) {
			whItems, err := s.listHeldWebhookDeliveries(ctx, q, mid.UUID())
			if err != nil {
				return nil, err
			}
			items = append(items, whItems...)
		}
		if catFilter == nil || *catFilter == string(billing.PendingActionMessage) {
			msgItems, err := s.listHeldCustomerNotices(ctx, mid.UUID())
			if err != nil {
				return nil, err
			}
			items = append(items, msgItems...)
		}
	}

	order := map[billing.PendingActionCategory]int{}
	for i, c := range billing.PendingActionCategories() {
		order[c] = i
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if order[a.Category] != order[b.Category] {
			return order[a.Category] < order[b.Category]
		}
		if !a.At.Equal(b.At) {
			return a.At.Before(b.At)
		}
		return a.ID < b.ID
	})

	totals, err := pendingActionTotals(items)
	if err != nil {
		return nil, err
	}

	return &billing.PendingActions{
		At: now,
		Controls: billing.PendingActionControls{
			Writes:           current.Writes.String(),
			RebillsHeld:      current.RebillsHeld,
			DestructiveArmed: current.DestructiveArmed,
			BookArmed:        current.BookArmed,
		},
		Items:  items,
		Totals: totals,
	}, nil
}

func (s *Service) pendingActionFromRow(
	ctx context.Context,
	q *gen.Queries,
	mid uuid.UUID,
	row gen.BillingAction,
	hasLiveCollection bool,
	current controls.Controls,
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
	item := billing.PendingActionItem{
		ID:                         billing.ProviderOperationID(row.ID).String(),
		Source:                     billing.PendingActionSourceAction,
		Category:                   billing.PendingActionCategory(row.Category),
		Kind:                       row.IntentType,
		Status:                     row.Status,
		Origin:                     row.Origin,
		Reason:                     reason,
		At:                         nextAt,
		NextAttemptAt:              &nextAt,
		Approved:                   row.ApprovedAt != nil,
		ApprovedAt:                 row.ApprovedAt,
		ApprovedBy:                 row.ApprovedBy,
		Blockers:                   blockers,
		CanApprove:                 intents.ApprovableFor(row, !current.DestructiveArmed),
		CanDiscard:                 intents.Discardable(row) && !hasLiveCollection,
		RequiresDestructiveConfirm: intents.WaitsOnArming(row) && !current.DestructiveArmed,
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

func (s *Service) listHeldWebhookDeliveries(ctx context.Context, q *gen.Queries, mid uuid.UUID) ([]billing.PendingActionItem, error) {
	var items []billing.PendingActionItem
	after := uuid.Nil
	for {
		rows, err := q.ListPendingWebhookDeliveries(ctx, gen.ListPendingWebhookDeliveriesParams{
			MerchantID: mid,
			AfterID:    after,
			RowLimit:   pendingActionsPage,
		})
		if err != nil {
			return nil, fmt.Errorf("pending actions: list webhook deliveries: %w", err)
		}
		for _, r := range rows {
			at := r.CreatedAt.UTC()
			if r.NextRetryAt != nil {
				at = r.NextRetryAt.UTC()
			}
			nextAt := at
			items = append(items, billing.PendingActionItem{
				ID:            billing.WebhookDeliveryID(r.ID).String(),
				Source:        billing.PendingActionSourceWebhook,
				Category:      billing.PendingActionWebhook,
				Kind:          r.EventType,
				Status:        r.Status,
				Origin:        string(intents.OriginSystem),
				Reason:        "outbound webhook delivery to " + r.EndpointUrl,
				At:            at,
				NextAttemptAt: &nextAt,
				Blockers:      []billing.PendingActionBlocker{billing.BlockerReadonly},
				CanApprove:    false,
				CanDiscard:    true,
			})
		}
		if len(rows) < pendingActionsPage {
			break
		}
		after = rows[len(rows)-1].ID
	}
	return items, nil
}

func (s *Service) listHeldCustomerNotices(ctx context.Context, mid uuid.UUID) ([]billing.PendingActionItem, error) {
	var items []billing.PendingActionItem
	err := s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
		var cursor *river.JobListCursor
		for {
			params := river.NewJobListParams().
				Kinds(notice.JobKind).
				States(rivertype.JobStateScheduled, rivertype.JobStateAvailable, rivertype.JobStateRetryable).
				Where("args->>'merchant_id' = @merchant_id", river.NamedArgs{"merchant_id": mid.String()}).
				First(pendingActionsPage)
			if cursor != nil {
				params = params.After(cursor)
			}
			page, err := db.ListRiverJobsWith(ctx, q, params)
			if errors.Is(err, db.ErrNoRiverProducer) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("pending actions: list customer notices: %w", err)
			}
			for _, job := range page.Jobs {
				var args notice.Args
				if uerr := json.Unmarshal(job.EncodedArgs, &args); uerr != nil || args.MerchantID != mid {
					continue
				}
				kind := "customer_notice"
				reason := "customer notice " + args.EventID
				var custID *billing.CustomerID
				if fact, ferr := q.GetNoticeFact(ctx, gen.GetNoticeFactParams{MerchantID: mid, ID: args.EventID}); ferr == nil {
					kind = fact.EventType
					reason = "customer notice (" + fact.EventType + ")"
					if parsed, perr := uuid.Parse(fact.CustomerID); perr == nil && parsed != uuid.Nil {
						cid := billing.CustomerID(parsed)
						custID = &cid
					}
				}
				at := job.ScheduledAt.UTC()
				if at.IsZero() {
					at = job.CreatedAt.UTC()
				}
				nextAt := at
				items = append(items, billing.PendingActionItem{
					ID:            strconv.FormatInt(job.ID, 10),
					Source:        billing.PendingActionSourceMessage,
					Category:      billing.PendingActionMessage,
					Kind:          kind,
					Status:        string(job.State),
					Origin:        string(intents.OriginSystem),
					Reason:        reason,
					At:            at,
					NextAttemptAt: &nextAt,
					CustomerID:    custID,
					Blockers:      []billing.PendingActionBlocker{billing.BlockerReadonly},
					CanApprove:    false,
					CanDiscard:    true,
				})
			}
			if page.LastCursor == nil || len(page.Jobs) < pendingActionsPage {
				break
			}
			cursor = page.LastCursor
		}
		return nil
	})
	return items, err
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
			Reason: "not a waiting system action, already approved, or already submitted",
		})
	}
	return out, nil
}

// DiscardPendingActions permanently discards unsubmitted staged actions,
// pending webhook deliveries, or held customer notice jobs. Works under any
// write posture including ReadOnly.
func (s *Service) DiscardPendingActions(ctx context.Context, req billing.DiscardPendingActionsParams) (*billing.DiscardPendingActionsResult, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if s.rt.DestructiveAdmissions != nil {
		ctx = destructive.BindAdmissions(ctx, s.rt.DestructiveAdmissions)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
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

	actor := history.ProvenanceAt(ctx, time.Time{}).Actor
	note := "discarded by " + strings.TrimPrefix(string(actor), "staff:") + ": " + reason

	// Parse and validate EVERY ref across all sources before performing any writes.
	type parsedWebhookRef struct {
		ref billing.PendingActionRef
		id  uuid.UUID
	}
	type parsedMessageRef struct {
		ref   billing.PendingActionRef
		jobID int64
	}
	var actionIDs []uuid.UUID
	var webhookRefs []parsedWebhookRef
	var messageRefs []parsedMessageRef
	for _, ref := range refs {
		switch ref.Source {
		case billing.PendingActionSourceAction:
			id, perr := parseActionRefID(ref.ID)
			if perr != nil {
				return nil, api.Coded(billing.CodeInvalidParam, "invalid action id "+ref.ID).WithParam("ids")
			}
			actionIDs = append(actionIDs, id)
		case billing.PendingActionSourceWebhook:
			id, perr := parseWebhookRefID(ref.ID)
			if perr != nil {
				return nil, api.Coded(billing.CodeInvalidParam, "invalid webhook delivery id "+ref.ID).WithParam("ids")
			}
			webhookRefs = append(webhookRefs, parsedWebhookRef{ref: ref, id: id})
		case billing.PendingActionSourceMessage:
			jobID, perr := strconv.ParseInt(strings.TrimSpace(ref.ID), 10, 64)
			if perr != nil || jobID <= 0 {
				return nil, api.Coded(billing.CodeInvalidParam, "invalid message job id "+ref.ID).WithParam("ids")
			}
			messageRefs = append(messageRefs, parsedMessageRef{ref: ref, jobID: jobID})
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
		})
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

	if len(webhookRefs) > 0 {
		q := s.rt.DB.Gen(ctx)
		for _, wref := range webhookRefs {
			n, derr := q.MarkWebhookDeliveryDiscarded(ctx, gen.MarkWebhookDeliveryDiscardedParams{
				MerchantID:      mid.UUID(),
				ID:              wref.id,
				LastErrorDetail: note,
			})
			if derr != nil {
				return nil, fmt.Errorf("discard webhook delivery %s: %w", wref.ref.ID, derr)
			}
			if n == 1 {
				out.Discarded = append(out.Discarded, billing.PendingActionRef{
					ID:     billing.WebhookDeliveryID(wref.id).String(),
					Source: billing.PendingActionSourceWebhook,
				})
			} else {
				out.Skipped = append(out.Skipped, billing.PendingActionSkip{
					ID:     wref.ref.ID,
					Source: billing.PendingActionSourceWebhook,
					Reason: "webhook delivery not found or no longer pending",
				})
			}
		}
	}

	if len(messageRefs) > 0 {
		if err := s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := s.rt.DB.NewWithPgxTx(tx).Gen(ctx)
			for _, mref := range messageRefs {
				job, gerr := db.GetRiverJobWith(ctx, q, mref.jobID)
				if errors.Is(gerr, rivertype.ErrNotFound) || errors.Is(gerr, db.ErrNoRiverProducer) {
					out.Skipped = append(out.Skipped, billing.PendingActionSkip{
						ID: mref.ref.ID, Source: billing.PendingActionSourceMessage, Reason: "customer notice job not found",
					})
					continue
				}
				if gerr != nil {
					return fmt.Errorf("load message job %d: %w", mref.jobID, gerr)
				}
				var args notice.Args
				if job.Kind != notice.JobKind || json.Unmarshal(job.EncodedArgs, &args) != nil || args.MerchantID != mid.UUID() {
					// Return the exact same neutral message as ErrNotFound to avoid cross-tenant existence oracle.
					out.Skipped = append(out.Skipped, billing.PendingActionSkip{
						ID: mref.ref.ID, Source: billing.PendingActionSourceMessage, Reason: "customer notice job not found",
					})
					continue
				}
				if job.State != rivertype.JobStateScheduled && job.State != rivertype.JobStateAvailable && job.State != rivertype.JobStateRetryable {
					out.Skipped = append(out.Skipped, billing.PendingActionSkip{
						ID: mref.ref.ID, Source: billing.PendingActionSourceMessage, Reason: "customer notice job is already " + string(job.State),
					})
					continue
				}
				canceled, cerr := db.CancelRiverJobWith(ctx, q, mref.jobID)
				if cerr != nil {
					if errors.Is(cerr, rivertype.ErrNotFound) {
						out.Skipped = append(out.Skipped, billing.PendingActionSkip{
							ID: mref.ref.ID, Source: billing.PendingActionSourceMessage, Reason: "customer notice job already completed",
						})
						continue
					}
					return fmt.Errorf("cancel message job %d: %w", mref.jobID, cerr)
				}
				if canceled != nil && canceled.State != rivertype.JobStateCancelled {
					out.Skipped = append(out.Skipped, billing.PendingActionSkip{
						ID: mref.ref.ID, Source: billing.PendingActionSourceMessage, Reason: "customer notice job is already " + string(canceled.State),
					})
					continue
				}
				out.Discarded = append(out.Discarded, billing.PendingActionRef{
					ID: strconv.FormatInt(mref.jobID, 10), Source: billing.PendingActionSourceMessage,
				})
			}
			return nil
		}); err != nil {
			return nil, err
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
			src = inferPendingSource(id)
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

func inferPendingSource(id string) billing.PendingActionSource {
	switch {
	case strings.HasPrefix(id, "whd_"):
		return billing.PendingActionSourceWebhook
	case strings.HasPrefix(id, "pop_"):
		return billing.PendingActionSourceAction
	default:
		if _, err := strconv.ParseInt(id, 10, 64); err == nil {
			return billing.PendingActionSourceMessage
		}
		return billing.PendingActionSourceAction
	}
}

func parseActionRefID(raw string) (uuid.UUID, error) {
	if id, err := billing.ParseProviderOperationID(raw); err == nil && !id.IsZero() {
		return id.UUID(), nil
	}
	return uuid.Parse(strings.TrimSpace(raw))
}

func parseWebhookRefID(raw string) (uuid.UUID, error) {
	if id, err := billing.ParseWebhookDeliveryID(raw); err == nil && !id.IsZero() {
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
		case incidents.ControlRebills:
			out = append(out, billing.BlockerRebillsHeld)
		case incidents.ControlDisarmed:
			out = append(out, billing.BlockerDestructiveDisarmed)
		}
	}
	return out
}

func pendingActionTotals(items []billing.PendingActionItem) ([]billing.PendingActionTotal, error) {
	counts := map[billing.PendingActionCategory]int{}
	type accum struct {
		count  int
		amount int64
	}
	charged := map[catalog.Currency]*accum{}
	for _, it := range items {
		if it.Category == billing.PendingActionCharge && it.Currency != nil && it.Amount != nil {
			t := charged[*it.Currency]
			if t == nil {
				t = &accum{}
				charged[*it.Currency] = t
			}
			t.count++
			n, err := moneyutil.ParseMoney(string(*it.Currency), *it.Amount)
			if err != nil {
				return nil, err
			}
			t.amount += n
			continue
		}
		counts[it.Category]++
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
