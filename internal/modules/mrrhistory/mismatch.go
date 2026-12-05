// Package mrrhistory is the one writer of MRR facts, billing.mrr_log: each
// subscription's level, cancel decisions and risk reason as they change.
// Every writer of a subscription calls Record in its transaction; a read of a
// provider that settles subscriptions calls Restate. Movements, churn,
// cancellations and at-risk MRR are computed when read (read.go).
package mrrhistory

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// TermsMismatch prefixes the subscription.terms subject of one cause of
// misconfiguration for an operator: a price whose live subscriptions their
// provider bills on other terms (amount for the seats, currency or cycle)
// than it states. One incident per price and terms, its subscriptions
// counted as reads settle them, resolved when none remain. Their MRR is the
// provider's terms meanwhile.
const TermsMismatch = "price_mismatch:"

// mismatch is one cause: a price and the other terms its provider bills.
type mismatch struct {
	price    uuid.UUID
	amount   int64
	currency string
	cycle    string
}

func (m mismatch) subject() string {
	return fmt.Sprintf("price:%s:%d:%s:%s", m.price, m.amount, m.currency, m.cycle)
}

func parseMismatch(subject string) (mismatch, bool) {
	parts := strings.Split(subject, ":")
	if len(parts) != 5 || parts[0] != "price" {
		return mismatch{}, false
	}
	price, err := uuid.Parse(parts[1])
	amount, aerr := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || aerr != nil {
		return mismatch{}, false
	}
	return mismatch{price: price, amount: amount, currency: parts[3], cycle: parts[4]}, true
}

// syncMismatches keeps true at at the causes the subscriptions touch: those
// they are on then, and the open ones of their prices, which one may have
// left.
func syncMismatches(ctx context.Context, q *gen.Queries, merchant uuid.UUID, subs []gen.BillingSubscription, at time.Time) error {
	var priceIDs []uuid.UUID
	for i := range subs {
		if subs[i].PriceID != nil && subs[i].DeletedAt == nil {
			priceIDs = append(priceIDs, *subs[i].PriceID)
		}
	}
	prices, err := loadPrices(ctx, q, merchant, priceIDs)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, 0, len(subs))
	for i := range subs {
		ids = append(ids, subs[i].ID)
	}
	versions, err := loadVersions(ctx, q, merchant, ids)
	if err != nil {
		return err
	}
	causes := map[mismatch]bool{}
	for i := range subs {
		s := &subs[i]
		if s.PriceID == nil || s.DeletedAt != nil || prices[*s.PriceID] == nil {
			continue
		}
		if m, ok := mismatchOf(s.Quantity, prices[*s.PriceID], termsAt(versions[s.ID], *s.PriceID, at)); ok {
			causes[m] = true
		}
	}
	open, err := q.ListOpenIncidentSubjects(ctx, gen.ListOpenIncidentSubjectsParams{MerchantID: merchant, Type: incidents.SubscriptionTerms, Prefix: TermsMismatch})
	if err != nil {
		return err
	}
	for _, subject := range open {
		if m, ok := parseMismatch(subject); ok && prices[m.price] != nil {
			causes[m] = true
		}
	}
	keys := make([]mismatch, 0, len(causes))
	for m := range causes {
		keys = append(keys, m)
	}
	slices.SortFunc(keys, func(a, b mismatch) int { return strings.Compare(a.subject(), b.subject()) })
	for _, m := range keys {
		if err := syncMismatch(ctx, q, merchant, m, prices[m.price], at); err != nil {
			return err
		}
	}
	return nil
}

// mismatchOf is the cause a subscription of quantity seats on p is on: its
// provider terms t, when they differ from its price.
func mismatchOf(quantity *int32, p *gen.BillingPrice, t *Terms) (mismatch, bool) {
	if !TermsDiffer(quantity, p, t) {
		return mismatch{}, false
	}
	return mismatch{price: p.ID, amount: t.Amount, currency: t.Currency, cycle: Cadence(t.Months, t.Hours)}, true
}

// syncMismatch raises or recounts one cause from its live subscriptions'
// terms at at, and resolves it when none remain.
func syncMismatch(ctx context.Context, q *gen.Queries, merchant uuid.UUID, m mismatch, price *gen.BillingPrice, at time.Time) error {
	subs, err := q.ListPriceTermsSubscriptions(ctx, gen.ListPriceTermsSubscriptionsParams{MerchantID: merchant, PriceID: m.price})
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, 0, len(subs))
	for i := range subs {
		ids = append(ids, subs[i].ID)
	}
	versions, err := loadVersions(ctx, q, merchant, ids)
	if err != nil {
		return err
	}
	var examples, psps []string
	count, seen := 0, map[uuid.UUID]bool{}
	for i := range subs {
		s := &subs[i]
		if on, ok := mismatchOf(s.Quantity, price, termsAt(versions[s.ID], m.price, at)); !ok || on != m {
			continue
		}
		count++
		if len(examples) < 20 {
			examples = append(examples, billing.SubscriptionID(subs[i].ID).String())
		}
		if !seen[subs[i].PspID] {
			seen[subs[i].PspID] = true
			psps = append(psps, subs[i].PspID.String())
		}
	}
	if count == 0 {
		_, err := incidents.Resolve(ctx, q, merchant, incidents.SubscriptionTerms, nil, TermsMismatch+m.subject())
		return err
	}
	slices.Sort(psps)
	priceCycle := PriceCadence(price)
	evidence, err := json.Marshal(map[string]any{
		"subscriptions": count,
		"examples":      examples,
		"psp_ids":       psps,
		"provider":      map[string]any{"amount": string(moneyutil.FormatWire(m.amount, m.currency)), "currency": m.currency, "cycle": m.cycle},
		"price":         map[string]any{"id": price.PublicID, "amount": string(moneyutil.FormatWire(models.DerefInt64(price.Amount), models.DerefStr(price.Currency))), "currency": price.Currency, "cycle": priceCycle},
	})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("%d subscriptions on %s are billed %s %s at their provider; the catalog says %s %s (possible misconfiguration). "+
		"Map them to the price they are charged, or correct the price. Their MRR counts what the provider charges.",
		count, price.PublicID, moneyutil.FormatAmount(m.amount, m.currency), every(m.cycle),
		moneyutil.FormatAmount(models.DerefInt64(price.Amount), models.DerefStr(price.Currency)), every(priceCycle))
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: merchant, Type: incidents.SubscriptionTerms, Subject: TermsMismatch + m.subject(),
		Action: action, Evidence: evidence}, incidents.Item{Key: m.subject(), Body: evidence})
	return err
}

// every names a Cadence ("1M", "168H") in words.
func every(cycle string) string {
	if len(cycle) < 2 {
		return "per cycle"
	}
	k, err := strconv.Atoi(cycle[:len(cycle)-1])
	if err != nil {
		return "per cycle"
	}
	switch {
	case cycle[len(cycle)-1] == 'M' && k == 1:
		return "a month"
	case cycle[len(cycle)-1] == 'M' && k == 12:
		return "a year"
	case cycle[len(cycle)-1] == 'M':
		return fmt.Sprintf("every %d months", k)
	case k == 168:
		return "a week"
	case k == 24:
		return "a day"
	case k%24 == 0:
		return fmt.Sprintf("every %d days", k/24)
	}
	return fmt.Sprintf("every %d hours", k)
}
