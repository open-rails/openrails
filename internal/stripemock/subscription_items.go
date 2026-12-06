package stripemock

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (m *Mock) subscriptionItemRoute(r *http.Request, form url.Values, seg []string, q url.Values) (int, any) {
	switch {
	case r.Method == http.MethodPost && len(seg) == 1:
		subID := strings.TrimSpace(form.Get("subscription"))
		priceID := strings.TrimSpace(form.Get("price"))
		if subID == "" || priceID == "" {
			return 400, stripeErr("parameter_missing")
		}
		s, ok := m.subs[subID]
		if !ok {
			return 404, stripeErr("resource_missing")
		}
		if s["status"] == "canceled" {
			return 400, stripeErr("subscription_canceled")
		}
		qty := int64(1)
		if rawQty := strings.TrimSpace(form.Get("quantity")); rawQty != "" {
			parsed, err := strconv.ParseInt(rawQty, 10, 64)
			if err != nil || parsed < 1 {
				return 400, stripeErr("parameter_invalid_integer")
			}
			qty = parsed
		}
		items := s["items"].(Object)
		data := items["data"].([]Object)
		var start, end any
		if len(data) > 0 {
			start, end = data[0]["current_period_start"], data[0]["current_period_end"]
		}
		priceObj := m.priceObjectLocked(priceID, 0)
		itemID := m.id("si")
		created := Object{
			"object":               "subscription_item",
			"id":                   itemID,
			"subscription":         subID,
			"price":                priceObj,
			"quantity":             qty,
			"current_period_start": start,
			"current_period_end":   end,
		}
		items["data"] = append(data, created)
		return 200, clone(created)

	case r.Method == http.MethodGet && len(seg) == 1:
		subID := strings.TrimSpace(q.Get("subscription"))
		if subID == "" {
			return 400, stripeErr("parameter_missing")
		}
		s, ok := m.subs[subID]
		if !ok {
			return 404, stripeErr("resource_missing")
		}
		data := s["items"].(Object)["data"].([]Object)
		out := make([]any, 0, len(data))
		for _, it := range data {
			cp := clone(it)
			cp["object"] = "subscription_item"
			cp["subscription"] = subID
			out = append(out, cp)
		}
		return 200, Object{"object": "list", "data": out, "has_more": false}

	case len(seg) == 2:
		itemID := seg[1]
		subID, s, idx := m.findSubscriptionItemLocked(itemID)
		if s == nil {
			return 404, stripeErr("resource_missing")
		}
		items := s["items"].(Object)
		data := items["data"].([]Object)
		switch r.Method {
		case http.MethodGet:
			cp := clone(data[idx])
			cp["object"] = "subscription_item"
			cp["subscription"] = subID
			return 200, cp

		case http.MethodPost:
			if priceID := strings.TrimSpace(form.Get("price")); priceID != "" {
				data[idx]["price"] = m.priceObjectLocked(priceID, 0)
			}
			if rawQty := strings.TrimSpace(form.Get("quantity")); rawQty != "" {
				parsed, err := strconv.ParseInt(rawQty, 10, 64)
				if err != nil || parsed < 1 {
					return 400, stripeErr("parameter_invalid_integer")
				}
				data[idx]["quantity"] = parsed
			}
			cp := clone(data[idx])
			cp["object"] = "subscription_item"
			cp["subscription"] = subID
			return 200, cp

		case http.MethodDelete:
			if len(data) <= 1 {
				return 400, stripeErr("subscription_item_cannot_delete_last")
			}
			items["data"] = append(data[:idx], data[idx+1:]...)
			return 200, Object{"id": itemID, "object": "subscription_item", "deleted": true}
		}
	}
	return 404, stripeErr("resource_missing")
}

func (m *Mock) findSubscriptionItemLocked(itemID string) (string, Object, int) {
	for subID, s := range m.subs {
		items, ok := s["items"].(Object)
		if !ok {
			continue
		}
		data, ok := items["data"].([]Object)
		if !ok {
			continue
		}
		for i, it := range data {
			if id, _ := it["id"].(string); id == itemID {
				return subID, s, i
			}
		}
	}
	return "", nil, -1
}

func (m *Mock) priceObjectLocked(priceID string, fallbackAmount int64) Object {
	item := Object{"id": priceID, "unit_amount": fallbackAmount, "currency": "usd"}
	if stored, ok := m.prices[priceID]; ok {
		item["object"] = "price"
		item["product"] = stored["product"]
		item["recurring"] = stored["recurring"]
		if amt, ok := stored["unit_amount"]; ok {
			item["unit_amount"] = amt
		}
		if cur, ok := stored["currency"]; ok && cur != "" {
			item["currency"] = cur
		}
	}
	return item
}
