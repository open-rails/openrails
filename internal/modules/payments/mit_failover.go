package payments

import (
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

// MITFailoverReason explains why a candidate PSP was accepted or skipped for
// off-session merchant-initiated cascading failover.
type MITFailoverReason string

const (
	MITFailoverEligible          MITFailoverReason = ""
	MITFailoverDisabled          MITFailoverReason = "mit_failover_disabled"
	MITFailoverNotNeutralVault   MITFailoverReason = "not_neutral_vault"
	MITFailoverNoSourceMandate   MITFailoverReason = "no_source_mandate"
	MITFailoverTargetUnreachable MITFailoverReason = "target_unreachable"
	MITFailoverMandateIneligible MITFailoverReason = "mit_mandate_ineligible"
)

// MITFailoverTarget identifies one candidate backup PSP for an off-session MIT charge.
type MITFailoverTarget struct {
	PSPID uuid.UUID
	Key   string
	Rail  string
}

// MITFailoverInput supplies the policy, saved card, source mandate, card
// mandates, and candidate target PSP for MIT failover evaluation.
type MITFailoverInput struct {
	Policy        *models.PaymentFailoverConfiguration
	Method        gen.BillingPaymentMethod
	SourceMandate *charge.Mandate
	CardMandates  []gen.BillingMandate
	Target        MITFailoverTarget
	Agreement     charge.Agreement
}

// MITFailoverDecision is the eligibility verdict and the mandate/network
// transaction ID to present if eligible.
type MITFailoverDecision struct {
	Eligible             bool
	Reason               MITFailoverReason
	Mandate              *charge.Mandate
	NetworkTransactionID string
}

// EvaluateMITFailover decides whether an off-session MIT renewal or usage
// collection may fail over onto in.Target while honoring network stored-
// credential and mandate rules:
//   - Requires PaymentFailover.Enabled && AllowMIT, neutral vault custody, and
//     an active source mandate.
//   - Target Stripe: eligible with an active mandate on Target.PSPID OR a
//     non-empty scheme network_transaction_id (carried via
//     mit_exemption[network_transaction_id]).
//   - Target NMI: eligible ONLY if the card already holds an active mandate on
//     Target.PSPID for the required agreement sequence (NMI initial_transaction_id
//     is gateway-account-scoped).
func EvaluateMITFailover(in MITFailoverInput) MITFailoverDecision {
	if in.Policy == nil || !in.Policy.Enabled || !in.Policy.AllowMIT {
		return MITFailoverDecision{Reason: MITFailoverDisabled}
	}
	if in.Method.PspID != nil {
		return MITFailoverDecision{Reason: MITFailoverNotNeutralVault}
	}
	custodian, ok := custodians.Of(in.Method.Custodian)
	if !ok || custodian.Bound() {
		return MITFailoverDecision{Reason: MITFailoverNotNeutralVault}
	}
	if in.SourceMandate == nil || strings.TrimSpace(in.SourceMandate.InitialTransactionID) == "" {
		return MITFailoverDecision{Reason: MITFailoverNoSourceMandate}
	}
	for _, m := range in.CardMandates {
		if m.Status == MandateStatusRequiresReconsent {
			return MITFailoverDecision{Reason: MITFailoverMandateIneligible}
		}
		if in.SourceMandate.ID != uuid.Nil && m.ID == in.SourceMandate.ID && m.Status != MandateStatusActive {
			return MITFailoverDecision{Reason: MITFailoverMandateIneligible}
		}
	}
	targetRail := models.Rail(strings.ToLower(strings.TrimSpace(in.Target.Rail)))
	if in.Target.PSPID == uuid.Nil || !custodian.Reaches(targetRail) {
		return MITFailoverDecision{Reason: MITFailoverTargetUnreachable}
	}

	ntid := strings.TrimSpace(in.SourceMandate.NetworkTransactionID)
	if ntid == "" && in.Method.NetworkTransactionID != nil {
		ntid = strings.TrimSpace(*in.Method.NetworkTransactionID)
	}

	switch targetRail {
	case models.RailStripe:
		kinds := CitableMandateKinds(string(models.RailStripe), in.Agreement)
		if cited := CiteMandate(in.CardMandates, in.Target.PSPID, kinds); cited != nil {
			if strings.TrimSpace(cited.NetworkTransactionID) != "" {
				ntid = strings.TrimSpace(cited.NetworkTransactionID)
			}
			return MITFailoverDecision{
				Eligible:             true,
				Mandate:              cited,
				NetworkTransactionID: ntid,
			}
		}
		if ntid == "" {
			return MITFailoverDecision{Reason: MITFailoverMandateIneligible}
		}
		// Reuse the source mandate's active row while carrying the scheme
		// network_transaction_id onto Stripe's mit_exemption parameter.
		cited := *in.SourceMandate
		if cited.NetworkTransactionID == "" {
			cited.NetworkTransactionID = ntid
		}
		return MITFailoverDecision{
			Eligible:             true,
			Mandate:              &cited,
			NetworkTransactionID: ntid,
		}

	case models.RailNMI:
		kinds := CitableMandateKinds(string(models.RailNMI), in.Agreement)
		cited := CiteMandate(in.CardMandates, in.Target.PSPID, kinds)
		if cited == nil {
			return MITFailoverDecision{Reason: MITFailoverMandateIneligible}
		}
		return MITFailoverDecision{
			Eligible:             true,
			Mandate:              cited,
			NetworkTransactionID: ntid,
		}

	default:
		return MITFailoverDecision{Reason: MITFailoverTargetUnreachable}
	}
}
