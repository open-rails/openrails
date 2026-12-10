package handlers

import (
	"time"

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

// sharedCardPosition is a shared-card page's keyset: its last group's newest
// subscription start and card key.
type sharedCardPosition struct {
	At  time.Time `json:"a"`
	Key string    `json:"k"`
}

// ListSharedCards pages the cards two or more customers hold, each with a
// live subscription, newest shared subscription first. It raises nothing.
func ListSharedCards(r *httprequest.Request) {
	var params billing.SharedCardListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		writeRefusal(r, err, "invalid page")
		return
	}
	var after sharedCardPosition
	present, err := pagination.Decode(params.Cursor, &after)
	if err != nil {
		writeRefusal(r, err, "invalid cursor")
		return
	}
	if r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "shared cards unavailable")
		return
	}
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		r.InternalError("merchant unresolved", err)
		return
	}
	arg := gen.ListSharedCardsParams{MerchantID: mid.UUID(), RowLimit: pagination.Fetch(limit)}
	if !params.CustomerID.IsZero() {
		arg.CustomerID = new(params.CustomerID.UUID())
	}
	if present {
		arg.AfterAt, arg.AfterKey = &after.At, &after.Key
	}
	q := r.State.DB.ReadGen(ctx)
	rows, err := q.ListSharedCards(ctx, arg)
	if err != nil {
		r.InternalError("list shared cards", err)
		return
	}
	cut := pagination.Cut(rows, limit, func(row gen.ListSharedCardsRow) any {
		return sharedCardPosition{At: row.LastStartedAt.UTC(), Key: row.CardKey}
	})
	var ids []uuid.UUID
	for _, row := range cut.Items {
		ids = append(ids, row.CustomerIds[:min(len(row.CustomerIds), billing.MaxSharedCardCustomers)]...)
	}
	subs, err := q.ListSharedCardSubscriptions(ctx, gen.ListSharedCardSubscriptionsParams{MerchantID: mid.UUID(), CustomerIds: ids})
	if err != nil {
		r.InternalError("list shared card subscriptions", err)
		return
	}
	live := map[uuid.UUID][]billing.SharedCardSubscription{}
	for _, s := range subs {
		sub, err := sharedCardSubscription(s)
		if err != nil {
			r.InternalError("list shared card subscriptions", err)
			return
		}
		live[s.CustomerID] = append(live[s.CustomerID], sub)
	}
	named := make([]billing.CustomerID, len(ids))
	for i, id := range ids {
		named[i] = billing.CustomerID(id)
	}
	contacts := customerContacts(r, named)
	r.SuccessJSON(pagination.Map(cut, func(row gen.ListSharedCardsRow) billing.SharedCard {
		out := billing.SharedCard{Match: billing.SharedCardMatchCardDetails, CustomerCount: len(row.CustomerIds), Customers: []billing.SharedCardCustomer{}}
		if row.ByFingerprint {
			out.Match = billing.SharedCardMatchFingerprint
		}
		if card := models.CardFromColumns(row.CardBrand, row.CardLast4, row.CardExpMonth, row.CardExpYear).Details(); card != nil {
			out.Card = *card
		}
		for _, id := range row.CustomerIds[:min(len(row.CustomerIds), billing.MaxSharedCardCustomers)] {
			customer := billing.CustomerID(id)
			out.Customers = append(out.Customers, billing.SharedCardCustomer{ID: customer, Contact: contacts[customer], Subscriptions: append([]billing.SharedCardSubscription{}, live[id]...)})
		}
		return out
	}))
}

// sharedCardSubscription is s as a shared card's customer lists it: what it
// bills a cycle as its terms read it, its provider's amount, else its
// price's for its seats.
func sharedCardSubscription(s gen.ListSharedCardSubscriptionsRow) (billing.SharedCardSubscription, error) {
	var money moneyutil.Wire
	out := billing.SharedCardSubscription{ID: billing.SubscriptionID(s.ID), Status: billing.SubscriptionStatus(s.Status), ProductID: billing.ProductID(s.ProductID),
		ProductName: s.ProductName, StartedAt: s.StartedAt}
	switch {
	case s.ProviderAmount != nil && s.ProviderCurrency != nil:
		out.Amount, out.Currency = money.Ptr(s.ProviderAmount, *s.ProviderCurrency), new(catalog.Currency(*s.ProviderCurrency))
	case s.PriceAmount != nil && s.PriceCurrency != nil:
		seats := int64(1)
		if s.Quantity != nil && *s.Quantity > 1 {
			seats = int64(*s.Quantity)
		}
		amt := money.Amount(*s.PriceAmount*seats, *s.PriceCurrency)
		out.Amount, out.Currency = &amt, new(catalog.Currency(*s.PriceCurrency))
	}
	return out, money.Err
}
