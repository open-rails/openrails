package openrails

import (
	"slices"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/user-intelligence/notify"
)

// Notifications is merchant's NotificationChannel: publisher is the inbox's
// producer bound to that merchant, and a customer's ID is its inbox user ID
// when it is one of the host's own users or comes from one of issuers,
// compared exactly. Other merchants publish nothing through it.
func Notifications(publisher notify.Publisher, merchant billing.MerchantID, issuers ...string) *NotificationChannel {
	return &NotificationChannel{Merchant: merchant, Publisher: publisher, Issuers: slices.Clone(issuers)}
}
