// Package mrrhistory writes a subscription's MRR history from what its
// provider records once a read of the provider settles it, the same way for
// every rail.
package mrrhistory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// FindingTermsMismatch is a provider-run subscription its provider charges
// other than its mapped catalog price says: a possible misconfiguration for
// an operator. Its MRR is the provider's terms meanwhile.
const FindingTermsMismatch = "catalog.price.mismatch"

const termsAction = "Its provider charges this subscription other terms than its catalog price states (possible misconfiguration): map it to the price it is charged, or correct the price. Its MRR counts what the provider charges."

// Settle writes the named subscriptions' MRR history again from the facts a
// read of their provider recorded (start, paid bills, end, stated terms)
// and keeps each one's catalog.price.mismatch finding true to its terms. q is
// the transaction that recorded those facts, so the commit settles nothing of
// them twice.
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
	for _, r := range rows {
		if err := syncTermsFinding(ctx, q, merchant, r); err != nil {
			return fmt.Errorf("mrr history: terms finding: %w", err)
		}
	}
	return nil
}

func syncTermsFinding(ctx context.Context, q *gen.Queries, merchant uuid.UUID, r gen.ListSubscriptionTermsAgainstPriceRow) error {
	subject := "subscription:" + r.ID.String()
	psp := r.PspID
	if !r.Differs || r.ProviderAmount == nil || r.ProviderCurrency == nil {
		_, err := q.AutoResolveProviderFinding(ctx, gen.AutoResolveProviderFindingParams{MerchantID: merchant, FindingType: FindingTermsMismatch, PspID: psp, SubjectKey: subject})
		return err
	}
	evidence, err := json.Marshal(map[string]any{
		"subscription": billing.SubscriptionID(r.ID).String(),
		"quantity":     r.Quantity,
		"provider":     map[string]any{"amount": strconv.FormatInt(*r.ProviderAmount, 10), "currency": *r.ProviderCurrency, "cycle": r.ProviderCycle},
		"price": map[string]any{"id": r.Price, "amount": strconv.FormatInt(r.PriceAmount*int64(max(r.Quantity, 1)), 10), "currency": r.PriceCurrency,
			"cycle": r.PriceCycle},
	})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(evidence)
	digest := hex.EncodeToString(sum[:])
	action := termsAction
	_, err = q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: merchant, FindingType: FindingTermsMismatch, SubjectKey: subject,
		Severity: "medium", Status: "requires_review", RecommendedAction: &action, Evidence: evidence, PspID: &psp, EvidenceDigest: &digest})
	return err
}
