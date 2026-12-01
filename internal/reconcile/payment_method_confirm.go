package reconcile

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/logx"
)

// confirmPaymentMethodFindings re-judges each vault's payment-method findings
// that contradict the stored card (another card, or none in the vault)
// against a fresh read of that vault. One that only fills what OpenRails
// never recorded (an imported card's details) stands as read. A vault whose
// re-read fails keeps no finding this pass; the next pass judges it again.
func confirmPaymentMethodFindings(ctx context.Context, logger *slog.Logger, provider Provider, fetcher RailFetcher, local *LocalState, findings []Finding) []Finding {
	if k, ok := fetcher.(keyedFetcher); ok {
		fetcher = k.RailFetcher
	}
	confirmer, ok := fetcher.(*NMIFetcher)
	if !ok {
		return findings
	}
	cards := make(map[uuid.UUID]models.Card, len(local.PaymentMethods))
	for _, pm := range local.PaymentMethods {
		cards[pm.ID] = pm.Card
	}
	vaults := map[string]bool{}
	for i := range findings {
		if findings[i].Type == FindingPaymentMethodMismatch && !fillsUnknownCard(&findings[i], cards) {
			vaults[findings[i].SubjectKey] = true
		}
	}
	if len(vaults) == 0 {
		return findings
	}
	out := make([]Finding, 0, len(findings))
	for i := range findings {
		if findings[i].Type != FindingPaymentMethodMismatch || !vaults[findings[i].SubjectKey] {
			out = append(out, findings[i])
		}
	}
	traits := traitsFor(provider)
	failed := failures.New("vaults")
	defer func() {
		if err := failed.Err(); err != nil {
			logger.WarnContext(ctx, "reconcile: vault re-read failed; payment-method finding deferred to the next pass", logx.Err(err))
		}
	}()
	for vault := range vaults {
		fresh, err := confirmer.ConfirmPaymentMethods(ctx, vault)
		if err != nil {
			failed.Add(vault, err)
			continue
		}
		scoped := &LocalState{}
		for j := range local.PaymentMethods {
			if local.PaymentMethods[j].RailCustomerRef == vault {
				scoped.PaymentMethods = append(scoped.PaymentMethods, local.PaymentMethods[j])
			}
		}
		// The re-read is exhaustive for this one vault.
		traits.paymentMethodsExhaustive = true
		out = append(out, diffPaymentMethods(provider, scoped, buildRemoteIndex(&RemoteSnapshot{PaymentMethods: fresh}), traits)...)
	}
	return out
}

// fillsUnknownCard reports a finding that adopts the vault's card details
// where the stored card states none, contradicting nothing it states.
func fillsUnknownCard(f *Finding, cards map[uuid.UUID]models.Card) bool {
	if f.Apply == nil || f.Apply.AdoptPaymentMethod == nil {
		return false
	}
	stored, ok := cards[f.Apply.AdoptPaymentMethod.PaymentMethodID]
	if !ok {
		return false
	}
	read := f.Apply.AdoptPaymentMethod.Card
	last4 := stored.Last4 != "" && read.Last4 != "" && stored.Last4 != read.Last4
	expiry := stored.ExpYear != 0 && read.ExpYear != 0 && (stored.ExpMonth != read.ExpMonth || stored.ExpYear != read.ExpYear)
	return !last4 && !expiry
}
