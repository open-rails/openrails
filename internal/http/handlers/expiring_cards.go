package handlers

import (
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// expiringCardPosition is an expiring-card page's keyset: its last card's
// expiry year, expiry month and subscription id.
type expiringCardPosition struct {
	Year  int16     `json:"y"`
	Month int16     `json:"m"`
	ID    uuid.UUID `json:"i"`
}

// ListExpiringCards pages active and past_due non-canceling subscriptions whose
// effective saved card is already expired or expires within 60 days, earliest
// expiry first, alongside merchant-wide summary totals.
func ListExpiringCards(r *httprequest.Request) {
	var params billing.ExpiringCardListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	if !validExpiringCardFilter(params.Window) {
		r.ErrorCode(billing.CodeInvalidParam, "invalid expiry window")
		return
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		writeRefusal(r, err, "invalid page")
		return
	}
	var after expiringCardPosition
	present, err := pagination.Decode(params.Cursor, &after)
	if err != nil {
		writeRefusal(r, err, "invalid cursor")
		return
	}
	if r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "expiring cards unavailable")
		return
	}
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		r.InternalError("merchant unresolved", err)
		return
	}
	now := r.Clock.Now().UTC()
	arg := gen.ListExpiringCardsParams{
		MerchantID: mid.UUID(),
		Now:        now,
		RowLimit:   pagination.Fetch(limit),
	}
	if params.Window != "" {
		w := string(params.Window)
		arg.ExpiryWindow = &w
	}
	if present {
		arg.AfterExpYear, arg.AfterExpMonth, arg.AfterID = &after.Year, &after.Month, &after.ID
	}
	q := r.State.DB.ReadGen(ctx)
	rows, err := q.ListExpiringCards(ctx, arg)
	if err != nil {
		r.InternalError("list expiring cards", err)
		return
	}
	summaryRows, err := q.SummarizeExpiringCards(ctx, gen.SummarizeExpiringCardsParams{
		MerchantID: mid.UUID(),
		Now:        now,
	})
	if err != nil {
		r.InternalError("summarize expiring cards", err)
		return
	}
	summary, err := buildExpiringCardsSummary(summaryRows)
	if err != nil {
		r.InternalError("summarize expiring cards", err)
		return
	}
	cut := pagination.Cut(rows, limit, func(row gen.ListExpiringCardsRow) any {
		return expiringCardPosition{
			Year:  derefInt16(row.CardExpYear),
			Month: derefInt16(row.CardExpMonth),
			ID:    row.SubscriptionID,
		}
	})
	seen := make(map[uuid.UUID]struct{}, len(cut.Items))
	customerIDs := make([]billing.CustomerID, 0, len(cut.Items))
	for _, row := range cut.Items {
		if _, ok := seen[row.CustomerID]; ok {
			continue
		}
		seen[row.CustomerID] = struct{}{}
		customerIDs = append(customerIDs, billing.CustomerID(row.CustomerID))
	}
	contacts := customerContacts(r, customerIDs)
	items := make([]billing.ExpiringCard, 0, len(cut.Items))
	for _, row := range cut.Items {
		item, err := expiringCardRow(row, contacts[billing.CustomerID(row.CustomerID)])
		if err != nil {
			r.InternalError("list expiring cards", err)
			return
		}
		items = append(items, item)
	}
	var nextCursor *string
	if cut.Next != "" {
		next := cut.Next
		nextCursor = &next
	}
	r.SuccessJSON(billing.ExpiringCardsResponse{
		Data:       items,
		HasMore:    cut.HasMore || cut.Next != "",
		NextCursor: nextCursor,
		Summary:    summary,
	})
}

func validExpiringCardFilter(w billing.ExpiringCardFilter) bool {
	switch w {
	case "",
		billing.ExpiringCardFilterExpired,
		billing.ExpiringCardFilterThisMonth,
		billing.ExpiringCardFilterNext60Days,
		billing.ExpiringCardFilterExpiringSoon:
		return true
	default:
		return false
	}
}

func expiringCardRow(row gen.ListExpiringCardsRow, contact *billing.CustomerContact) (billing.ExpiringCard, error) {
	var money moneyutil.Wire
	out := billing.ExpiringCard{
		SubscriptionID:  billing.SubscriptionID(row.SubscriptionID),
		CustomerID:      billing.CustomerID(row.CustomerID),
		CustomerContact: contact,
		Status:          billing.SubscriptionStatus(row.Status),
		ProductID:       billing.ProductID(row.ProductID),
		ProductName:     row.ProductName,
		NextBillingAt:   row.NextBillingAt,
	}
	if row.ExpiryWindow != nil {
		out.Window = billing.ExpiringCardWindow(*row.ExpiryWindow)
	}
	if card := models.CardFromColumns(row.CardBrand, row.CardLast4, row.CardExpMonth, row.CardExpYear).Details(); card != nil {
		out.Card = *card
	}
	if row.MonthlyMrr != nil && row.Currency != nil && *row.Currency != "" {
		cur := catalog.Currency(*row.Currency)
		out.MonthlyAmount = money.Ptr(row.MonthlyMrr, *row.Currency)
		out.Currency = &cur
	}
	return out, money.Err
}

func buildExpiringCardsSummary(rows []gen.SummarizeExpiringCardsRow) (billing.ExpiringCardsSummary, error) {
	var expired, thisMonth, next60, expiringSoon, total, pastDue subscriptions.MRRBucketAcc
	for _, row := range rows {
		var count int
		if row.SubscriptionCount != nil {
			count = int(*row.SubscriptionCount)
		}
		mrr := models.DerefInt64(row.MonthlyMrr)
		total.Add(count, row.Currency, mrr)
		if row.Status == string(billing.SubscriptionPastDue) {
			pastDue.Add(count, row.Currency, mrr)
		}
		w := models.DerefStr(row.ExpiryWindow)
		switch billing.ExpiringCardWindow(w) {
		case billing.ExpiringCardWindowExpired:
			expired.Add(count, row.Currency, mrr)
		case billing.ExpiringCardWindowThisMonth:
			thisMonth.Add(count, row.Currency, mrr)
			expiringSoon.Add(count, row.Currency, mrr)
		case billing.ExpiringCardWindowNext60Days:
			next60.Add(count, row.Currency, mrr)
			expiringSoon.Add(count, row.Currency, mrr)
		}
	}
	var err error
	var out billing.ExpiringCardsSummary
	if out.Expired, err = expired.Build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.ThisMonth, err = thisMonth.Build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.Next60Days, err = next60.Build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.ExpiringSoon, err = expiringSoon.Build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.Total, err = total.Build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.PastDue, err = pastDue.Build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	return out, nil
}

func derefInt16(v *int16) int16 {
	if v == nil {
		return 0
	}
	return *v
}
