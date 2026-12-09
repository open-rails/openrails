package reconcile

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

// diffPaymentMethods covers PS-7.
func diffPaymentMethods(provider Provider, local *LocalState, ridx *remoteIndex, traits ProviderTraits) []Finding {
	var findings []Finding
	for i := range local.PaymentMethods {
		pm := &local.PaymentMethods[i]
		if pm.ErasedAt != nil || pm.RailCustomerRef == "" {
			continue
		}
		remote, ok := ridx.remoteByRailCustomerRef[pm.RailCustomerRef]
		if ok && pm.RailMethodRef != "" && remote.RailMethodRef != "" {
			// A multi-card vault: compare this card, not the vault's primary.
			remote, ok = ridx.remoteByMethod[pm.RailCustomerRef+"\x1f"+pm.RailMethodRef]
		}
		if !ok {
			if !traits.PaymentMethodsExhaustive {
				continue // partial vault listing: absence proves nothing
			}
			findings = append(findings, Finding{
				Provider:   provider,
				Type:       FindingPaymentMethodMismatch,
				SubjectKey: pm.RailCustomerRef,
				Severity:   SeverityMedium,
				Status:     FindingStatusReconcileRequired,
				LocalEvidence: map[string]any{
					"payment_method_id": billing.PaymentMethodID(pm.ID).String(),
					"customer_id":       pm.CustomerID.String(),
					"vault_id":          pm.RailCustomerRef,
					"card":              pm.Card.Details(),
				},
				RemoteEvidence:    map[string]any{"absent_from_vault": true},
				RecommendedAction: "stored payment method no longer exists in the rail vault; future charges with it will fail — re-collect the card or remove the method (manual)",
			})
			continue
		}
		remoteCard := models.ParseCard("", remote.CardLast4, remote.CardExpiry)
		last4Differs := remoteCard.Last4 != "" && pm.Card.Last4 != "" && remoteCard.Last4 != pm.Card.Last4
		expDiffers := remoteCard.ExpYear != 0 && pm.Card.ExpYear != 0 && (remoteCard.ExpMonth != pm.Card.ExpMonth || remoteCard.ExpYear != pm.Card.ExpYear)
		missingLocal := (pm.Card.Last4 == "" && remoteCard.Last4 != "") || (pm.Card.ExpYear == 0 && remoteCard.ExpYear != 0)
		if !last4Differs && !expDiffers && !missingLocal {
			continue
		}
		findings = append(findings, Finding{
			Provider:   provider,
			Type:       FindingPaymentMethodMismatch,
			SubjectKey: pm.RailCustomerRef,
			Severity:   SeverityMedium,
			Status:     FindingStatusReconcileRequired,
			LocalEvidence: map[string]any{
				"payment_method_id": billing.PaymentMethodID(pm.ID).String(),
				"customer_id":       pm.CustomerID.String(),
				"vault_id":          pm.RailCustomerRef,
				"card":              pm.Card.Details(),
			},
			RemoteEvidence: map[string]any{
				"card_last4":  remote.CardLast4,
				"card_expiry": remote.CardExpiry,
				"email":       remote.Email,
			},
			RecommendedAction: "stored card metadata disagrees with the rail vault (likely an account-updater change); enforce adopts the rail record",
			Apply: &ApplyAction{AdoptPaymentMethod: &AdoptPaymentMethodAction{
				PaymentMethodID: pm.ID,
				Card:            remoteCard,
				FillMissingOnly: !last4Differs && !expDiffers,
			}},
		})
	}
	return findings
}
