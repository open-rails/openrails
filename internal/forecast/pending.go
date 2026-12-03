package forecast

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/proposals"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// chargeTypes are the operations that take a customer's money.
var chargeTypes = append([]string{payments.TypeNMISale, subscriptions.TypeInitialMembership, subscriptions.TypeNMIUpgrade}, intents.RebillTypes()...)

// Blockers are the merchant's controls c that hold in (intents.MerchantHolds),
// each its blocker; disagreeing replicas hold it as readonly writes do.
func Blockers(ctx context.Context, in gen.BillingProviderIntent, c controls.Controls) []billing.PendingActionBlocker {
	var held []string
	for _, h := range intents.MerchantHolds(ctx, in, c) {
		if h.Type == incidents.ReplicasDisagree {
			held = append(held, incidents.ControlReadonly)
			continue
		}
		held = append(held, h.Subject)
	}
	return blockersOf(held)
}

// blockersOf are the merchant's held controls (incidents.Control*) on the
// wire.
func blockersOf(held []string) []billing.PendingActionBlocker {
	out := []billing.PendingActionBlocker{}
	for _, control := range held {
		switch control {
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

// viewOf is in on the wire under the merchant's controls c, read through d.
func viewOf(ctx context.Context, d *db.DB, in gen.BillingProviderIntent, c controls.Controls) (billing.PendingAction, error) {
	v := billing.PendingAction{ProviderIntent: intents.View(in), Category: billing.ForecastProviderWrite, NextAttemptAt: in.NextAttemptAt.UTC(), ExpiresAt: in.ExpiresAt,
		Blockers: Blockers(ctx, in, c), ApprovedBy: in.ApprovedBy, ApprovedAt: in.ApprovedAt, ApprovalReason: in.ApprovalReason, Approvable: intents.Approvable(in), Deniable: intents.Cancelable(in)}
	if slices.Contains(chargeTypes, in.IntentType) {
		v.Category = billing.ForecastCharge
	}
	if in.SubscriptionID != nil {
		row, err := d.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: in.MerchantID, ID: *in.SubscriptionID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return v, err
		}
		if err == nil {
			customer := billing.CustomerID(row.CustomerID)
			v.CustomerID = &customer
		}
	}
	t, err := termsOf(ctx, d, in)
	if err != nil {
		return v, err
	}
	if t.currency != "" {
		c := catalog.Currency(t.currency)
		v.Amount, v.Currency = &t.amount, &c
	}
	if v.CustomerID == nil && t.customer != uuid.Nil {
		id := billing.CustomerID(t.customer)
		v.CustomerID = &id
	}
	return v, nil
}

// frozenTerms are the money an operation moves, the card it charges and the
// customer it names, as its frozen payload says.
type frozenTerms struct {
	amount   int64
	currency string
	customer uuid.UUID
	method   uuid.UUID
	// wallet is the Solana wallet a pull draws on.
	wallet string
}

// termsOf is what in's frozen payload says it moves; nothing for an
// operation that moves no money.
func termsOf(ctx context.Context, d *db.DB, in gen.BillingProviderIntent) (frozenTerms, error) {
	switch in.IntentType {
	case subscriptions.TypeManualRebill:
		p, err := subscriptions.DecodeManualRebillPayload(in)
		return frozenTerms{amount: p.Renewal.Amount, currency: p.Renewal.Currency, customer: p.Renewal.CustomerID, method: p.PaymentMethodID}, err
	case subscriptions.TypeSubscriptionCollection:
		p, err := subscriptions.DecodeSubscriptionCollectionPayload(in)
		return frozenTerms{amount: p.Renewal.Amount, currency: p.Renewal.Currency, customer: p.Renewal.CustomerID, method: p.PaymentMethodID}, err
	case intents.TypeInvoiceCollection:
		p, err := intents.DecodeInvoiceCollectionPayload(in)
		return frozenTerms{amount: p.Amount, currency: p.Currency, customer: p.CustomerID, method: p.PaymentMethodID}, err
	case intents.TypeNMIRefund, intents.TypeStripeRefund:
		p, err := intents.DecodeRefundPayload(in)
		if err != nil {
			return frozenTerms{}, err
		}
		native, err := moneyutil.RailMinorToNative(p.Currency, p.AmountCents)
		return frozenTerms{amount: native, currency: p.Currency}, err
	case solanasubs.PullType:
		// The pull charges the subscription's renewal terms as they stand.
		if in.SubscriptionID == nil || d.Pool() != nil {
			return frozenTerms{}, nil
		}
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByID(ctx, *in.SubscriptionID)
		if err != nil || sub.CurrentPeriodEndsAt == nil {
			return frozenTerms{}, nil
		}
		terms, err := subscriptions.PrepareRenewalTerms(ctx, d, sub, in.NextAttemptAt)
		if err != nil {
			return frozenTerms{}, nil
		}
		out := frozenTerms{amount: terms.Amount, currency: terms.Currency, customer: terms.CustomerID}
		if row, err := solanasubs.NewSolanaSubscriptionRepo(d).GetBySubscriptionID(ctx, sub.ID); err == nil {
			out.wallet = row.SubscriberWallet
		}
		return out, nil
	}
	return frozenTerms{}, nil
}

// pendingCursor is a pending-actions page's position.
type pendingCursor struct {
	ID uuid.UUID `json:"i"`
}

// selection is a filter as the listing query's predicates under the
// merchant's controls; none is a filter that matches nothing.
func selection(mid uuid.UUID, f billing.PendingActionFilter, c controls.Controls) (gen.ListPendingActionsParams, bool, error) {
	params := gen.ListPendingActionsParams{MerchantID: mid, IntentType: text(f.Type), Rail: text(string(f.Rail)), Origin: text(string(f.Origin)),
		OriginReason: text(f.OriginReason), Approved: f.Approved}
	if !f.SubscriptionID.IsZero() {
		id := f.SubscriptionID.UUID()
		params.SubscriptionID = &id
	}
	p := c.Posture()
	switch f.Blocker {
	case "":
	case billing.BlockerReadonly:
		if !p.ReadOnly() {
			return params, false, nil
		}
	case billing.BlockerLimited:
		if p.ReadOnly() || !p.Limited() {
			return params, false, nil
		}
		params.UnapprovedSystem = true
	case billing.BlockerRebillsHeld:
		if !c.RebillsHeld {
			return params, false, nil
		}
		params.UnapprovedSystem, params.IntentTypes = true, intents.RebillTypes()
	case billing.BlockerDestructiveDisarmed:
		if c.DestructiveArmed {
			return params, false, nil
		}
		params.IntentTypes = intents.ArmedIntentTypes()
	default:
		return params, false, apperr.Invalidf("unknown blocker %q", f.Blocker).WithParam("blocker")
	}
	return params, true, nil
}

func text(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}

// matches reports a row the filter's blocker, read exactly, names.
func matches(ctx context.Context, in gen.BillingProviderIntent, f billing.PendingActionFilter, c controls.Controls) bool {
	return f.Blocker == "" || slices.Contains(Blockers(ctx, in, c), f.Blocker)
}

// ListPendingActions pages the context's merchant's pending actions in id
// order (oldest first).
func (f *Forecaster) ListPendingActions(ctx context.Context, p billing.PendingActionListParams) (billing.ListPage[billing.PendingAction], error) {
	var out billing.ListPage[billing.PendingAction]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return out, err
	}
	var cursor pendingCursor
	if _, err := pagination.Decode(p.Cursor, &cursor); err != nil {
		return out, err
	}
	c, err := controls.Load(ctx, f.DB.Gen(ctx), mid.UUID())
	if err != nil {
		return out, err
	}
	params, ok, err := selection(mid.UUID(), p.PendingActionFilter, c)
	if err != nil || !ok {
		return billing.ListPage[billing.PendingAction]{Items: []billing.PendingAction{}}, err
	}
	params.AfterID, params.RowLimit = cursor.ID, pagination.Fetch(limit)
	rows, err := f.DB.Gen(ctx).ListPendingActions(ctx, params)
	if err != nil {
		return out, err
	}
	page := pagination.Cut(rows, limit, func(row gen.BillingProviderIntent) any { return pendingCursor{ID: row.ID} })
	views, err := f.views(ctx, page.Items, c, func(in gen.BillingProviderIntent) bool { return matches(ctx, in, p.PendingActionFilter, c) })
	return billing.ListPage[billing.PendingAction]{Items: views, Next: page.Next}, err
}

// views are rows on the wire, read in one transaction that never commits;
// keep drops the rows it refuses.
func (f *Forecaster) views(ctx context.Context, rows []gen.BillingProviderIntent, c controls.Controls, keep func(gen.BillingProviderIntent) bool) ([]billing.PendingAction, error) {
	out := []billing.PendingAction{}
	err := f.dry(ctx, func(ctx context.Context, d *db.DB) error {
		for _, row := range rows {
			if keep != nil && !keep(row) {
				continue
			}
			v, err := viewOf(ctx, d, row, c)
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

// ErrExpectedCount refuses a filtered decision whose set is not the size its
// caller expects.
var ErrExpectedCount = apperr.New(http.StatusConflict, billing.CodeExpectedCountMismatch, "the filter names a different number of pending actions than expect; list them again")

// Decision is one person's approval or denial of pending actions.
type Decision int

const (
	// Approve makes waiting system operations the approver's requests.
	Approve Decision = iota + 1
	// Deny cancels operations that never reached their provider.
	Deny
)

// Decider is who decides proposals and what each change kind they approve
// needs of them.
type Decider struct {
	Actor     string
	Authorize func(billing.ChangeKind) error
}

// Decide approves or denies the pending actions p names: its IDs, or every
// one its filter names that the decision applies to, which must number
// Expect; and its proposals, through the proposals' own executor (approved,
// or dismissed with the reason). A dry run reports what it would decide of
// the provider operations.
func (f *Forecaster) Decide(ctx context.Context, decision Decision, p billing.PendingActionDecisionParams, by Decider) (billing.PendingActionDecision, error) {
	out := billing.PendingActionDecision{Decided: []billing.PendingAction{}, Skipped: []billing.PendingAction{}, Proposals: []billing.ProposalResult{}}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	if reason := strings.TrimSpace(p.Reason); reason == "" || len(reason) > 1024 {
		return out, apperr.Invalidf("a decision needs its reason (at most 1024 bytes)").WithParam("reason")
	}
	if len(p.Proposals) > billing.MaxBatchItems {
		return out, apperr.Invalidf("a decision names at most %d proposals", billing.MaxBatchItems).WithParam("proposals")
	}
	if len(p.Proposals) > 0 && !p.DryRun {
		if f.Proposals == nil {
			return out, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "proposals unavailable")
		}
		req := proposals.Request{IDs: p.Proposals, Notes: p.Reason, Actor: by.Actor, Authorize: by.Authorize}
		decide := f.Proposals.Approve
		if decision == Deny {
			decide = f.Proposals.Dismiss
		}
		res, err := decide(ctx, req)
		if err != nil {
			return out, err
		}
		out.Proposals = res.Data
	}
	if p.Filter == nil && len(p.IDs) == 0 && len(p.Proposals) > 0 {
		return out, nil
	}
	c, err := controls.Load(ctx, f.DB.Gen(ctx), mid.UUID())
	if err != nil {
		return out, err
	}
	decides := intents.Approvable
	if decision == Deny {
		decides = intents.Cancelable
	}
	var rows []gen.BillingProviderIntent
	switch {
	case p.Filter != nil && len(p.IDs) > 0:
		return out, apperr.Invalidf("a decision names ids or a filter, not both").WithParam("filter")
	case p.Filter != nil:
		if p.Expect == nil && !p.DryRun {
			return out, apperr.Invalidf("a filtered decision needs expect, the number of actions it decides").WithParam("expect")
		}
		if rows, err = f.filtered(ctx, mid.UUID(), *p.Filter, c); err != nil {
			return out, err
		}
	case len(p.IDs) == 0 || len(p.IDs) > billing.MaxBatchItems:
		return out, apperr.Invalidf("a decision names 1 to %d ids, a filter or proposals", billing.MaxBatchItems).WithParam("ids")
	default:
		for _, id := range p.IDs {
			row, err := f.DB.Gen(ctx).GetProviderIntent(ctx, gen.GetProviderIntentParams{MerchantID: mid.UUID(), ID: id.UUID()})
			if errors.Is(err, pgx.ErrNoRows) || id.IsZero() {
				return out, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "provider operation "+id.String()+" is not the merchant's").WithParam("ids")
			}
			if err != nil {
				return out, err
			}
			rows = append(rows, row)
		}
	}
	var ids []uuid.UUID
	var skipped []gen.BillingProviderIntent
	for _, row := range rows {
		if decides(row) {
			ids = append(ids, row.ID)
		} else {
			skipped = append(skipped, row)
		}
	}
	if p.Filter != nil && !p.DryRun && *p.Expect != len(ids) {
		return out, ErrExpectedCount.WithMetadata(map[string]any{"count": len(ids)})
	}
	var decided []gen.BillingProviderIntent
	switch {
	case p.DryRun || len(ids) == 0:
		for _, row := range rows {
			if decides(row) {
				decided = append(decided, row)
			}
		}
	case decision == Approve:
		res, err := intents.NewStore(f.DB).Approve(ctx, intents.ApproveRequest{IDs: ids, Reason: p.Reason, At: f.now()})
		if err != nil {
			return out, err
		}
		decided, skipped = res.Approved, append(skipped, res.Skipped...)
	default:
		res, err := intents.NewStore(f.DB).Cancel(ctx, intents.CancelRequest{Filter: intents.CancelFilter{IDs: ids}, Reason: p.Reason})
		if err != nil {
			return out, err
		}
		for _, canceled := range res.Canceled {
			decided = append(decided, canceled.Intent)
		}
		skipped = append(skipped, res.Skipped...)
	}
	if out.Decided, err = f.views(ctx, decided, c, nil); err != nil {
		return out, err
	}
	out.Skipped, err = f.views(ctx, skipped, c, nil)
	return out, err
}

// filtered is every pending action filter names.
func (f *Forecaster) filtered(ctx context.Context, mid uuid.UUID, filter billing.PendingActionFilter, c controls.Controls) ([]gen.BillingProviderIntent, error) {
	params, ok, err := selection(mid, filter, c)
	if err != nil || !ok {
		return nil, err
	}
	var out []gen.BillingProviderIntent
	params.RowLimit = 500
	for {
		rows, err := f.DB.Gen(ctx).ListPendingActions(ctx, params)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if matches(ctx, row, filter, c) {
				out = append(out, row)
			}
		}
		if len(rows) < int(params.RowLimit) {
			return out, nil
		}
		params.AfterID = rows[len(rows)-1].ID
	}
}
