package config

import (
	"context"

	"github.com/open-rails/helpers/notify"

	"github.com/open-rails/openrails/billing"
)

// NotificationChannels are the embedded host's notice channels, by merchant.
type NotificationChannels interface {
	// Channel is merchant's channel; nil when the host takes none of its
	// notices.
	Channel(merchant billing.MerchantID) *NotificationChannel
}

// NotificationChannel is where one merchant's customer notices go. Publisher
// is called by the notice job, after the fact commits, in no transaction.
// Addresses reports whether a customer of issuer ("" for the host's own
// users) is an inbox user under its customer ID.
type NotificationChannel struct {
	Publisher notify.Publisher
	Addresses func(issuer string) bool
	// Operators resolves the live inbox user IDs told of incidents on each
	// delivery. Nil or an empty slice tells no one.
	Operators func(context.Context) ([]string, error)
	// Endpoint names the destination among the merchant's: "default" or
	// "issuer:<issuer>" for a document endpoint, "host" for the host's.
	// Digest identifies a document endpoint's configuration, so a changed
	// one is tried again.
	Endpoint, Digest string
}
