package handlers

import (
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db/gen"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type subscriptionHistoryCursor struct {
	Version      int       `json:"v"`
	Merchant     uuid.UUID `json:"m"`
	Subscription uuid.UUID `json:"s"`
	At           time.Time `json:"t"`
	Source       int32     `json:"k"`
	ID           uuid.UUID `json:"i"`
}

// GetSubscriptionHistory reads retained facts without executing billing work.
func GetSubscriptionHistory(r *httprequest.Request) {
	mid, ok := readScope(r)
	if !ok {
		return
	}
	id, err := billing.ParseSubscriptionID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.ErrorCode(billing.CodeInvalidParam, "invalid subscription ID")
		return
	}
	ctx := r.Request.Context()
	q := r.State.DB.Gen(ctx)
	_, err = q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid, ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "subscription not found").WithParam("subscription"))
		return
	}
	if err != nil {
		r.InternalError("subscription could not be read", err)
		return
	}
	request, ok := r.Page()
	if !ok {
		return
	}
	limit, err := pagination.Limit(request)
	if err != nil {
		writeRefusal(r, err, "invalid history page")
		return
	}
	params := gen.ListSubscriptionHistoryParams{MerchantID: mid, SubscriptionID: id.UUID(), RowLimit: pagination.Fetch(limit)}
	var cursor subscriptionHistoryCursor
	present, err := pagination.Decode(request.Cursor, &cursor)
	if err != nil || (present && (cursor.Version != 1 || cursor.Merchant != mid || cursor.Subscription != id.UUID() ||
		cursor.At.IsZero() || cursor.ID == uuid.Nil || cursor.Source < 1 || cursor.Source > 3)) {
		writeRefusal(r, pagination.ErrInvalidCursor, "invalid history cursor")
		return
	}
	if present {
		params.AfterAt, params.AfterSource, params.AfterID = &cursor.At, cursor.Source, cursor.ID
	}
	rows, err := q.ListSubscriptionHistory(ctx, params)
	if err != nil {
		r.InternalError("subscription history could not be read", err)
		return
	}
	page := pagination.Cut(rows, limit, func(row gen.ListSubscriptionHistoryRow) any {
		return subscriptionHistoryCursor{Version: 1, Merchant: mid, Subscription: id.UUID(), At: row.At, Source: row.Source, ID: row.ID}
	})
	events, err := pagination.MapErr(page, func(row gen.ListSubscriptionHistoryRow) (billing.SubscriptionHistoryEntry, error) {
		return subscriptionHistoryEntry(id, row)
	})
	if err != nil {
		r.InternalError("subscription history could not be shown", err)
		return
	}
	r.SuccessJSON(billing.SubscriptionHistory{
		Events: events,
		Coverage: billing.SubscriptionHistoryCoverage{
			Sources:       []string{"subscription_transition", "payment_attempt", "provider_operation", "subscription_billing_change"},
			RetentionDays: 761,
			Gaps:          []string{"unrecorded_older_changes", "unavailable_attribution"},
		},
	})
}

func subscriptionHistoryEntry(subscription billing.SubscriptionID, row gen.ListSubscriptionHistoryRow) (billing.SubscriptionHistoryEntry, error) {
	out := billing.SubscriptionHistoryEntry{At: row.At, RecordedAt: row.RecordedAt}
	if row.AttributionOrigin != "" || row.Actor != "" || row.Executor != "" || (row.Source != 2 && row.OperationID != nil) {
		out.Attribution = &billing.SubscriptionHistoryAttribution{Origin: row.AttributionOrigin, Actor: row.Actor, Executor: row.Executor}
		out.Attribution.OperationID = (*billing.ProviderOperationID)(row.OperationID)
	}
	switch {
	case row.Source == 1 && row.Kind == "status":
		out.Kind = "subscription_transition"
		out.Transition = &billing.SubscriptionHistoryTransition{
			ToStatus: billing.SubscriptionStatus(row.ToStatus), Decision: row.Reason, CancelType: billing.CancelType(row.CancelType),
			FromPeriodEnd: row.FromPeriodEnd, ToPeriodEnd: row.ToPeriodEnd,
		}
		if row.FromStatus != "" {
			status := billing.SubscriptionStatus(row.FromStatus)
			out.Transition.FromStatus = &status
		}
		if row.FromSubStatus != "" {
			ss := billing.SubscriptionSubStatus(row.FromSubStatus)
			out.Transition.FromSubStatus = &ss
		}
		if row.ToSubStatus != "" {
			ss := billing.SubscriptionSubStatus(row.ToSubStatus)
			out.Transition.ToSubStatus = &ss
		}
		if row.FromSyncStatus != "" {
			ss := billing.RecordSyncStatus(row.FromSyncStatus)
			out.Transition.FromSyncStatus = &ss
		}
		if row.ToSyncStatus != "" {
			ss := billing.RecordSyncStatus(row.ToSyncStatus)
			out.Transition.ToSyncStatus = &ss
		}
	case row.Source == 2:
		out.Kind = "payment_attempt"
		amount, err := moneyutil.FormatMoney(row.Amount, row.Currency)
		if err != nil {
			return out, err
		}
		out.Attempt = &billing.SubscriptionHistoryAttempt{
			ID: billing.PaymentAttemptID(row.ID), Kind: row.Kind, Outcome: billing.AttemptOutcome(row.Category), Reason: row.Reason,
			Action: row.Action, Source: row.Origin, ObservedVia: row.ObservedVia, Amount: amount, Currency: catalog.Currency(row.Currency),
		}
		out.Attempt.DeclineCause = billing.DeclineCause(row.DeclineCause)
		if row.PspID != nil {
			out.Attempt.PSPID = billing.PSPID(*row.PspID)
		}
		if row.InvoiceID != nil {
			id := billing.InvoiceID(*row.InvoiceID)
			out.Attempt.InvoiceID = &id
		}
		if row.PaymentID != nil {
			id := billing.PaymentID(*row.PaymentID)
			out.Attempt.PaymentID = &id
		}
		if row.RenewalDueAt != nil {
			id := billing.NewRenewalID(subscription, *row.RenewalDueAt)
			out.Attempt.RenewalID = &id
		}
		if row.PaymentMethodID != nil {
			id := billing.PaymentMethodID(*row.PaymentMethodID)
			out.Attempt.PaymentMethodID = &id
		}
		out.Attempt.OperationID = (*billing.ProviderOperationID)(row.OperationID)
	case row.Source == 3:
		out.Kind = "provider_operation"
		out.Operation = &billing.SubscriptionHistoryOperation{ID: billing.ProviderOperationID(row.ID), Kind: row.Kind,
			Status: billing.ProviderOperationStatus(row.Category), ExecutedAt: row.ExecutedAt, Reason: row.Reason}
	case row.Source == 1:
		out.Kind = "subscription_billing_change"
		out.Change = &billing.SubscriptionHistoryChange{Kind: row.Kind, Decision: row.Reason,
			From: billing.SubscriptionHistoryBillingState{GraceEndsAt: row.FromGraceEndsAt},
			To:   billing.SubscriptionHistoryBillingState{GraceEndsAt: row.ToGraceEndsAt}}
		if row.FromPaymentMethodID != nil {
			id := billing.PaymentMethodID(*row.FromPaymentMethodID)
			out.Change.From.PaymentMethodID = &id
		}
		if row.ToPaymentMethodID != nil {
			id := billing.PaymentMethodID(*row.ToPaymentMethodID)
			out.Change.To.PaymentMethodID = &id
		}
		out.Change.From.PriceID, out.Change.To.PriceID = (*billing.PriceID)(row.FromPriceID), (*billing.PriceID)(row.ToPriceID)
		if row.PriceMigrationID != nil {
			id := billing.PriceMigrationID(*row.PriceMigrationID)
			out.Change.PriceMigrationID = &id
		}
	}
	out.ID = out.Kind + ":" + row.ID.String()
	return out, nil
}
