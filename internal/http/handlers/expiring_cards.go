package handlers

import (
	"sort"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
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

type expiringBucketAcc struct {
	count int
	mrr   map[string]int64
}

func (a *expiringBucketAcc) add(count int, currency *string, monthlyMRR int64) {
	a.count += count
	if currency != nil && *currency != "" && monthlyMRR > 0 {
		if a.mrr == nil {
			a.mrr = map[string]int64{}
		}
		a.mrr[*currency] += monthlyMRR
	}
}

func (a *expiringBucketAcc) build() (billing.DunningBucket, error) {
	out := billing.DunningBucket{
		Count: a.count,
		MRR:   []billing.CurrencyAmount{},
	}
	if len(a.mrr) == 0 {
		return out, nil
	}
	codes := make([]string, 0, len(a.mrr))
	for code := range a.mrr {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	for _, code := range codes {
		dec, err := moneyutil.FormatMoney(a.mrr[code], code)
		if err != nil {
			return billing.DunningBucket{}, err
		}
		out.MRR = append(out.MRR, billing.CurrencyAmount{
			Amount:   dec,
			Currency: catalog.Currency(code),
		})
	}
	return out, nil
}

func buildExpiringCardsSummary(rows []gen.SummarizeExpiringCardsRow) (billing.ExpiringCardsSummary, error) {
	var expired, thisMonth, next60, expiringSoon, total, pastDue expiringBucketAcc
	for _, row := range rows {
		count := derefInt32(row.SubscriptionCount)
		mrr := models.DerefInt64(row.MonthlyMrr)
		total.add(count, row.Currency, mrr)
		if row.Status == string(billing.SubscriptionPastDue) {
			pastDue.add(count, row.Currency, mrr)
		}
		w := ""
		if row.ExpiryWindow != nil {
			w = *row.ExpiryWindow
		}
		switch billing.ExpiringCardWindow(w) {
		case billing.ExpiringCardWindowExpired:
			expired.add(count, row.Currency, mrr)
		case billing.ExpiringCardWindowThisMonth:
			thisMonth.add(count, row.Currency, mrr)
			expiringSoon.add(count, row.Currency, mrr)
		case billing.ExpiringCardWindowNext60Days:
			next60.add(count, row.Currency, mrr)
			expiringSoon.add(count, row.Currency, mrr)
		}
	}
	var err error
	var out billing.ExpiringCardsSummary
	if out.Expired, err = expired.build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.ThisMonth, err = thisMonth.build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.Next60Days, err = next60.build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.ExpiringSoon, err = expiringSoon.build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.Total, err = total.build(); err != nil {
		return billing.ExpiringCardsSummary{}, err
	}
	if out.PastDue, err = pastDue.build(); err != nil {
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

func derefInt32(v *int32) int {
	if v == nil {
		return 0
	}
	return int(*v)
}
