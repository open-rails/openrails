package guide

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/message/email"
	"github.com/open-rails/helpers/smtp"
	"github.com/open-rails/user-intelligence/inbox"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
)

// EmbeddedEmail wires User Intelligence's direct email outbox into OpenRails' Deps.Notifications.
func EmbeddedEmail(ctx context.Context, db *pgxpool.Pool, merchantID billing.MerchantID, contacts message.Contacts, deps *embedded.Deps, user, pass string) (*inbox.DirectEmail, error) {
	// guide:embedded-email
	transport, err := smtp.New(smtp.Config{Host: "smtp.example.com", Port: 587, Username: user, Password: pass, From: "Shop <billing@shop.example>"})
	if err != nil {
		return nil, err
	}
	sender, err := email.New(email.Config{Transport: transport, Brand: email.Brand{Name: "Shop"}})
	if err != nil {
		return nil, err
	}
	de, err := inbox.NewDirectEmail(inbox.DirectEmailConfig{
		Pool:     db,
		Schema:   "billing_messages",
		Scope:    merchantID.String(),
		System:   "openrails",
		Email:    sender,
		Contacts: contacts,
	})
	if err != nil {
		return nil, err
	}
	if err := de.Migrate(ctx); err != nil {
		return nil, err
	}
	pub, err := de.Publisher(merchantID.String())
	if err != nil {
		return nil, err
	}
	deps.Notifications = embedded.Notifications(pub, merchantID, "*")
	// guide:end
	return de, nil
}
