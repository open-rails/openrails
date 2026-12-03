package openrails

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/user-intelligence/notify/webhook"
)

// VerifyEventNotice checks an event notice's Standard Webhooks headers and
// signature against secret (the merchant document's
// event_notices.secrets.signing_secret), its timestamp within five minutes of
// now, and decodes its body. A notice says only that the log moved: read on
// from your cursor.
func VerifyEventNotice(header http.Header, body []byte, secret string) (billing.EventNotice, error) {
	var notice billing.EventNotice
	key, err := webhook.ParseSecret(secret)
	if err != nil {
		return notice, err
	}
	if _, err := webhook.Verify(header, body, time.Now(), key); err != nil {
		return notice, err
	}
	if err := json.Unmarshal(body, &notice); err != nil {
		return notice, fmt.Errorf("event notice: %w", err)
	}
	if notice.Type != billing.EventLogUpdated || notice.Data.MerchantID.IsZero() {
		return notice, fmt.Errorf("event notice: not an %s notice", billing.EventLogUpdated)
	}
	return notice, nil
}
