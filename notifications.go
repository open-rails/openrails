package openrails

import (
	"context"
	"fmt"
	"slices"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/user-intelligence/notify"
)

// Notifications is the NotificationChannel of one merchant whose customers'
// IDs are the inbox's user IDs: the host's own users and those of the listed
// issuers, compared exactly. publisher is the inbox's producer bound to this
// merchant; other merchants and issuers publish nothing. Identity is never
// matched by email or name.
func Notifications(publisher notify.Publisher, merchant billing.MerchantID, issuers ...string) *NotificationChannel {
	allowed := slices.Clone(issuers)
	return &NotificationChannel{Sink: publisher, Recipient: func(_ context.Context, source NotificationRecipient) (string, bool, error) {
		if merchant.IsZero() || source.MerchantID.IsZero() {
			return "", false, fmt.Errorf("notification channel requires an explicit merchant binding")
		}
		if source.MerchantID != merchant {
			return "", false, nil
		}
		if source.Issuer != "" && !slices.Contains(allowed, source.Issuer) {
			return "", false, nil
		}
		if source.CustomerID.IsZero() {
			return "", false, fmt.Errorf("notification recipient requires merchant and customer identity")
		}
		return source.CustomerID.UUID().String(), true, nil
	}}
}
