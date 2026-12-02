package config

import (
	"context"
	"errors"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/user-intelligence/notify"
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
}

// ErrNoFromAddress is a send refused because neither the message nor the
// sender names a From address.
var ErrNoFromAddress = errors.New("no from address")

// EmailSender delivers rendered email and reports whether it can.
type EmailSender interface {
	Send(context.Context, Email) error
	CheckHealth(context.Context) error
}

// Email is one rendered message.
type Email struct {
	// From is empty for the deployment's own mail; the sender then uses its
	// own address. A field left empty is the sender's.
	From    EmailAddress
	To      string
	Subject string
	Text    string
	HTML    string
}

// EmailAddress is a mailbox and its display name.
type EmailAddress struct {
	Name    string `yaml:"name" json:"name"`
	Address string `yaml:"address" json:"address"`
}
