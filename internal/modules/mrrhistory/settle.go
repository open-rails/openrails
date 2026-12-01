// Package mrrhistory writes a subscription's MRR history from what its
// provider records once a read of the provider settles it, the same way for
// every rail.
package mrrhistory

import (
	"bytes"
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
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// FindingTermsMismatch is one cause of misconfiguration for an operator: a
// price whose live subscriptions their provider bills on other terms (amount
// for the seats, currency or cycle) than it states. One finding per price
// and terms, its subscriptions counted as reads settle them, resolved when
// none remain. Their MRR is the provider's terms meanwhile.
const FindingTermsMismatch = "life.subscription.price_mismatch"

// Settle writes the named subscriptions' MRR history again from the facts a
// read of their provider recorded (start, paid bills, end, stated terms) and
// keeps the life.subscription.price_mismatch finding of each price and terms
// they touch true. q is the transaction that recorded those facts, so the
// commit settles nothing of them twice.
func Settle(ctx context.Context, q *gen.Queries, merchant uuid.UUID, subscriptions []uuid.UUID, asOf time.Time) error {
	if len(subscriptions) == 0 {
		return nil
	}
	ids := slices.Clone(subscriptions)
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	ids = slices.Compact(ids)
	// What it adds now follows what the read recorded: a bill it paid begins
	// one whose start no source recorded.
	if err := q.RefreshSubscriptionsMRR(ctx, gen.RefreshSubscriptionsMRRParams{At: asOf.UTC(), MerchantID: merchant, Ids: ids}); err != nil {
		return fmt.Errorf("mrr history: refresh: %w", err)
	}
	if err := q.RestateMRRHistory(ctx, gen.RestateMRRHistoryParams{MerchantID: merchant, SubscriptionIds: ids, AsOf: asOf.UTC()}); err != nil {
		return fmt.Errorf("mrr history: %w", err)
	}
	rows, err := q.ListSubscriptionTermsAgainstPrice(ctx, gen.ListSubscriptionTermsAgainstPriceParams{MerchantID: merchant, Ids: ids})
	if err != nil {
		return fmt.Errorf("mrr history: read terms: %w", err)
	}
	if err := syncMismatches(ctx, q, merchant, rows); err != nil {
		return fmt.Errorf("mrr history: price mismatch: %w", err)
	}
	return nil
}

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

// syncMismatches keeps true the causes the rows touch: those they are on
// now, and the open ones of their prices, which a row may have left.
func syncMismatches(ctx context.Context, q *gen.Queries, merchant uuid.UUID, rows []gen.ListSubscriptionTermsAgainstPriceRow) error {
	prices := map[uuid.UUID]gen.ListSubscriptionTermsAgainstPriceRow{}
	causes := map[mismatch]bool{}
	for _, r := range rows {
		prices[r.PriceID] = r
		if r.Differs && r.ProviderAmount != nil && r.ProviderCurrency != nil {
			causes[mismatch{price: r.PriceID, amount: *r.ProviderAmount, currency: *r.ProviderCurrency, cycle: r.ProviderCycle}] = true
		}
	}
	open, err := q.ListPriceMismatchSubjects(ctx, gen.ListPriceMismatchSubjectsParams{MerchantID: merchant, FindingType: FindingTermsMismatch})
	if err != nil {
		return err
	}
	for _, subject := range open {
		if m, ok := parseMismatch(subject); ok {
			if _, touched := prices[m.price]; touched {
				causes[m] = true
			}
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

// syncMismatch raises or recounts one cause from its live subscriptions,
// and resolves it when none remain.
func syncMismatch(ctx context.Context, q *gen.Queries, merchant uuid.UUID, m mismatch, price gen.ListSubscriptionTermsAgainstPriceRow) error {
	found, err := q.PriceTermsMismatch(ctx, gen.PriceTermsMismatchParams{MerchantID: merchant, PriceID: m.price, Amount: m.amount, Currency: m.currency, Cycle: m.cycle})
	if err != nil {
		return err
	}
	if found.Subscriptions == 0 {
		_, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: merchant, FindingType: FindingTermsMismatch, SubjectKey: m.subject()})
		return err
	}
	examples := make([]string, 0, len(found.Examples))
	for _, id := range found.Examples {
		examples = append(examples, billing.SubscriptionID(id).String())
	}
	psps := make([]string, 0, len(found.PspIds))
	for _, id := range found.PspIds {
		psps = append(psps, id.String())
	}
	evidence, err := json.Marshal(map[string]any{
		"subscriptions": found.Subscriptions,
		"examples":      examples,
		"psp_ids":       psps,
		"provider":      map[string]any{"amount": strconv.FormatInt(m.amount, 10), "currency": m.currency, "cycle": m.cycle},
		"price":         map[string]any{"id": price.Price, "amount": strconv.FormatInt(price.PriceAmount, 10), "currency": price.PriceCurrency, "cycle": price.PriceCycle},
	})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("%d subscriptions on %s are billed %s %s at their provider; the catalog says %s %s (possible misconfiguration). "+
		"Map them to the price they are charged, or correct the price. Their MRR counts what the provider charges.",
		found.Subscriptions, price.Price, moneyutil.FormatAmount(m.amount, m.currency), every(m.cycle),
		moneyutil.FormatAmount(price.PriceAmount, price.PriceCurrency), every(price.PriceCycle))
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: merchant, FindingType: FindingTermsMismatch, SubjectKey: m.subject(),
		Severity: "medium", Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
	return err
}

// every names a billing.cadence cycle ("1M", "168H") in words.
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
