// Package disputerules classifies card disputes and fraud reports and holds the
// card networks' monitoring programs. It reads nothing, so every rail, the
// reconcile pull and the metrics classify alike.
package disputerules

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
)

// StripeKind classifies a Stripe dispute by its status, then its card
// case_type. An inquiry the issuer escalated keeps no warning_ status, so the
// status wins over a case_type of inquiry. A status Stripe had not reported
// before is unknown: it books nothing.
func StripeKind(status, caseType string) billing.DisputeKind {
	status = strings.ToLower(strings.TrimSpace(status))
	caseType = strings.ToLower(strings.TrimSpace(caseType))
	switch {
	case status == "prevented", caseType == "resolution", caseType == "block":
		return billing.DisputePrevented
	case strings.HasPrefix(status, "warning_"):
		return billing.DisputeInquiry
	case status == "needs_response", status == "under_review", status == "won", status == "lost":
		return billing.DisputeChargeback
	case caseType == "inquiry":
		return billing.DisputeInquiry
	}
	return billing.DisputeUnknownKind
}

// RDRRefundLead is how long before its dispute object Stripe may make an RDR
// resolution's refund. Stripe's ordering is unconfirmed; one refund is
// booked whichever arrives first.
const RDRRefundLead = 5 * time.Minute

// StripePreventionRefunds reports whether a prevented Stripe dispute returned
// the money: an RDR resolution does, a CE 3.0 block does not.
func StripePreventionRefunds(caseType string) bool {
	return strings.EqualFold(strings.TrimSpace(caseType), "resolution")
}

// StripeStatus is a Stripe dispute's status in OpenRails' terms.
func StripeStatus(status string) billing.DisputeStatus {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "won":
		return billing.DisputeWon
	case "lost":
		return billing.DisputeLost
	case "warning_closed", "prevented":
		return billing.DisputeClosed
	}
	return billing.DisputeOpen
}

// networks are the spellings of each card network, as a brand's letters in
// lower case.
var networks = map[string]billing.CardNetwork{
	"": billing.NetworkUnknown, "unknown": billing.NetworkUnknown,
	"visa":       billing.NetworkVisa,
	"mastercard": billing.NetworkMastercard, "mc": billing.NetworkMastercard,
	"amex": billing.NetworkAmex, "americanexpress": billing.NetworkAmex,
	"discover": billing.NetworkDiscover, "disc": billing.NetworkDiscover,
	"jcb":    billing.NetworkJCB,
	"diners": billing.NetworkDiners, "dinersclub": billing.NetworkDiners,
	"unionpay": billing.NetworkUnionPay, "chinaunionpay": billing.NetworkUnionPay,
}

// Network is the card network a brand as a provider spells it belongs to.
func Network(brand string) billing.CardNetwork {
	var b strings.Builder
	for _, r := range strings.ToLower(brand) {
		if r >= 'a' && r <= 'z' {
			b.WriteRune(r)
		}
	}
	if n, ok := networks[b.String()]; ok {
		return n
	}
	return billing.NetworkOther
}

// NetworkSQL is Network over the SQL expression brand, for a read grouped by
// network.
func NetworkSQL(brand string) string {
	var b strings.Builder
	b.WriteString("CASE lower(regexp_replace(coalesce(" + brand + ", ''), '[^A-Za-z]', '', 'g'))")
	for _, spelling := range slices.Sorted(maps.Keys(networks)) {
		b.WriteString(" WHEN '" + spelling + "' THEN '" + string(networks[spelling]) + "'")
	}
	b.WriteString(" ELSE '" + string(billing.NetworkOther) + "' END")
	return b.String()
}
