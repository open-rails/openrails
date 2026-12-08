package subscriptions

import (
	"testing"

	"github.com/open-rails/openrails/internal/db/models"
)

func TestEndReasonForAccessRevoke(t *testing.T) {
	for revoke, want := range map[models.AccessRevokeReason]SubscriptionEndReason{
		"":                            SubscriptionEndReasonAccessEnded,
		models.AccessRevokeAdmin:      SubscriptionEndReasonAccessEnded,
		models.AccessRevokeDunning:    SubscriptionEndReasonAccessEnded,
		models.AccessRevokeDowngrade:  SubscriptionEndReasonAccessEnded,
		models.AccessRevokeSuperseded: SubscriptionEndReasonAccessEnded,
		models.AccessRevokeRefund:     SubscriptionEndReasonRefund,
		models.AccessRevokeChargeback: SubscriptionEndReasonChargeback,
		models.AccessRevokeFraud:      SubscriptionEndReasonChargeback,
	} {
		if got := EndReasonForAccessRevoke(revoke); got != want {
			t.Errorf("EndReasonForAccessRevoke(%q) = %q, want %q", revoke, got, want)
		}
	}
}
