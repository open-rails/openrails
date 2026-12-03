package hostdeps

import (
	"cmp"
	"errors"
	"strings"

	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/message/email"
	"github.com/open-rails/helpers/smtp"

	"github.com/open-rails/openrails/server/internal/hostconfig"
)

// NewEmailSender is the email_smtp section's sender: helpers' email layout
// over SMTP, headed by the From mailbox's name. It does not connect.
func NewEmailSender(c hostconfig.SMTPConfig) (message.Sender, error) {
	from := strings.TrimSpace(c.From)
	name := ""
	if from != "" {
		mailbox, err := smtp.ParseMailbox(from)
		if err != nil {
			return nil, errors.New("email_smtp.from (EMAIL_SMTP_FROM): " + err.Error())
		}
		name = mailbox.Name
	}
	transport, err := smtp.New(smtp.Config{Host: c.Host, Port: c.Port, Username: c.Username, Password: c.Password, From: from})
	if err != nil {
		return nil, err
	}
	return email.New(email.Config{Transport: transport, Brand: email.Brand{Name: cmp.Or(strings.TrimSpace(name), "OpenRails")}})
}
