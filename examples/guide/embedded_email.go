package guide

import (
	"github.com/open-rails/helpers/message/email"
	"github.com/open-rails/helpers/smtp"

	"github.com/open-rails/openrails/embedded"
)

// EmbeddedEmail sends OpenRails' messages straight to an SMTP server.
func EmbeddedEmail(deps *embedded.Deps, user, pass string) error {
	// guide:embedded-email
	transport, err := smtp.New(smtp.Config{Host: "smtp.example.com", Port: 587, Username: user, Password: pass, From: "Shop <billing@shop.example>"})
	if err != nil {
		return err
	}
	sender, err := email.New(email.Config{Transport: transport, Brand: email.Brand{Name: "Shop"}})
	if err != nil {
		return err
	}
	deps.Email = sender
	// guide:end
	return nil
}
