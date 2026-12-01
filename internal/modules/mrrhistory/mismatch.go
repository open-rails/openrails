// Package mrrhistory is the one writer of MRR facts: each subscription's
// level (subscription_mrr), its customer's movements and their lines, and its
// risk cases and episodes. Every writer of a subscription calls Track in its
// transaction; a read of a provider that settles subscriptions calls Restate.
// The metrics read the facts with SQL.
package mrrhistory

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// FindingTermsMismatch is one cause of misconfiguration for an operator: a
// price whose live subscriptions their provider bills on other terms (amount
// for the seats, currency or cycle) than it states. One finding per price
// and terms, its subscriptions counted as reads settle them, resolved when
// none remain. Their MRR is the provider's terms meanwhile.
const FindingTermsMismatch = "life.subscription.price_mismatch"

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

// syncMismatches keeps true the causes the subscriptions touch: those they
// are on now, and the open ones of their prices, which one may have left.
func syncMismatches(ctx context.Context, q *gen.Queries, merchant uuid.UUID, subs []gen.BillingSubscription) error {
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
	causes := map[mismatch]bool{}
	for i := range subs {
		s := &subs[i]
		if s.PriceID == nil || s.DeletedAt != nil || prices[*s.PriceID] == nil {
			continue
		}
		if m, ok := mismatchOf(s, prices[*s.PriceID]); ok {
			causes[m] = true
		}
	}
	open, err := q.ListPriceMismatchSubjects(ctx, gen.ListPriceMismatchSubjectsParams{MerchantID: merchant, FindingType: FindingTermsMismatch})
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
		if err := syncMismatch(ctx, q, merchant, m, prices[m.price]); err != nil {
			return err
		}
	}
	return nil
}

// mismatchOf is the cause s is on: the terms its provider states, when they
// differ from its price.
func mismatchOf(s *gen.BillingSubscription, p *gen.BillingPrice) (mismatch, bool) {
	if !TermsDiffer(s, p) || s.ProviderCurrency == nil {
		return mismatch{}, false
	}
	return mismatch{price: p.ID, amount: *s.ProviderAmount, currency: *s.ProviderCurrency, cycle: Cadence(s.ProviderIntervalMonths, s.ProviderIntervalHours)}, true
}

// syncMismatch raises or recounts one cause from its live subscriptions,
// and resolves it when none remain.
func syncMismatch(ctx context.Context, q *gen.Queries, merchant uuid.UUID, m mismatch, price *gen.BillingPrice) error {
	subs, err := q.ListPriceTermsSubscriptions(ctx, gen.ListPriceTermsSubscriptionsParams{MerchantID: merchant, PriceID: m.price})
	if err != nil {
		return err
	}
	var examples, psps []string
	count, seen := 0, map[uuid.UUID]bool{}
	for i := range subs {
		if on, ok := mismatchOf(&subs[i], price); !ok || on != m {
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
		_, err := findings.Clear(ctx, q, merchant, FindingTermsMismatch, m.subject())
		return err
	}
	slices.Sort(psps)
	priceCycle := PriceCadence(price)
	evidence, err := json.Marshal(map[string]any{
		"subscriptions": count,
		"examples":      examples,
		"psp_ids":       psps,
		"provider":      map[string]any{"amount": strconv.FormatInt(m.amount, 10), "currency": m.currency, "cycle": m.cycle},
		"price":         map[string]any{"id": price.PublicID, "amount": strconv.FormatInt(models.DerefInt64(price.Amount), 10), "currency": price.Currency, "cycle": priceCycle},
	})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("%d subscriptions on %s are billed %s %s at their provider; the catalog says %s %s (possible misconfiguration). "+
		"Map them to the price they are charged, or correct the price. Their MRR counts what the provider charges.",
		count, price.PublicID, moneyutil.FormatAmount(m.amount, m.currency), every(m.cycle),
		moneyutil.FormatAmount(models.DerefInt64(price.Amount), models.DerefStr(price.Currency)), every(priceCycle))
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: merchant, FindingType: FindingTermsMismatch, SubjectKey: m.subject(),
		Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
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
