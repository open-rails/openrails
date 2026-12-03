package alerting

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/helpers/message"

	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// MailSender emails the merchant's operator its alerts through the
// deployment's sender.
type MailSender struct {
	sender   message.Sender
	profiles *merchantconfig.Store
}

func NewMailSender(sender message.Sender, profiles *merchantconfig.Store) *MailSender {
	return &MailSender{sender: sender, profiles: profiles}
}

func (s *MailSender) IsEnabled() bool { return s != nil && s.sender != nil }

// Send emails alert to to, from the merchant's profile address when it has
// one.
func (s *MailSender) Send(ctx context.Context, to string, alert Alert) error {
	if !s.IsEnabled() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	m := message.Message{To: message.Recipient{Email: to}, Category: "openrails.alert", Title: alertTitle(alert), Body: alert.Summary, Locale: "en"}
	if u, err := url.Parse(alert.DashboardLink); err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
		m.Link = &message.Link{Label: "Open dashboard", URL: alert.DashboardLink}
	} else if alert.DashboardLink != "" {
		m.Body += "\n\nDashboard: " + alert.DashboardLink
	}
	if s.profiles != nil {
		if cfg, _, err := s.profiles.Get(ctx); err == nil {
			if from := strings.TrimSpace(cfg.Profile.FromEmail); from != "" {
				m.From = &message.Address{Name: strings.TrimSpace(cfg.Profile.DisplayName), Email: from}
			}
		}
	}
	return s.sender.Send(ctx, m)
}
