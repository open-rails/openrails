package openrails

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/helpers/eventlog"

	"github.com/open-rails/openrails/billing"
)

const (
	standardWebhookHeaderID        = "webhook-id"
	standardWebhookHeaderTimestamp = "webhook-timestamp"
	standardWebhookHeaderSignature = "webhook-signature"
	standardWebhookSecretPrefix    = "whsec_"
	standardWebhookTolerance       = 5 * time.Minute
)

var (
	errWebhookSignature = errors.New("webhook: no valid signature")
	errWebhookTimestamp = errors.New("webhook: timestamp outside tolerance")
)

// VerifyEventNotice checks an event notice's Standard Webhooks headers and
// signature against secret (the merchant document's
// event_notices.secrets.signing_secret), its timestamp within five minutes of
// now, and decodes its body. A notice says only that the log moved: read on
// from your cursor.
func VerifyEventNotice(header http.Header, body []byte, secret string) (billing.EventNotice, error) {
	return verifyEventNoticeAt(header, body, secret, time.Now())
}

func verifyEventNoticeAt(header http.Header, body []byte, secret string, now time.Time) (billing.EventNotice, error) {
	var notice billing.EventNotice
	key, err := parseStandardWebhookSecret(secret)
	if err != nil {
		return notice, err
	}
	if err := verifyStandardWebhook(header, body, now, key); err != nil {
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

func parseStandardWebhookSecret(secret string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, standardWebhookSecretPrefix))
	if err != nil || len(key) < 24 || len(key) > 64 {
		return nil, errors.New("webhook: a secret is whsec_ and the base64 of 24-64 bytes")
	}
	return key, nil
}

func verifyStandardWebhook(header http.Header, body []byte, now time.Time, key []byte) error {
	id := header.Get(standardWebhookHeaderID)
	ts, err := strconv.ParseInt(header.Get(standardWebhookHeaderTimestamp), 10, 64)
	if err != nil || !validStandardWebhookID(id) {
		return errWebhookSignature
	}
	var signatures [][]byte
	for _, entry := range strings.Fields(header.Get(standardWebhookHeaderSignature)) {
		if version, sig, ok := strings.Cut(entry, ","); ok && version == "v1" {
			if got, err := base64.StdEncoding.DecodeString(sig); err == nil && len(got) == sha256.Size {
				signatures = append(signatures, got)
			}
		}
	}
	if len(signatures) == 0 {
		return errWebhookSignature
	}
	if d := now.Sub(time.Unix(ts, 0)); d > standardWebhookTolerance || d < -standardWebhookTolerance {
		return fmt.Errorf("%w: %s from the receiver's clock", errWebhookTimestamp, d.Round(time.Second))
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + strconv.FormatInt(ts, 10) + "."))
	mac.Write(body)
	expected := mac.Sum(nil)
	for _, got := range signatures {
		if subtle.ConstantTimeCompare(got, expected) == 1 {
			return nil
		}
	}
	return errWebhookSignature
}

func validStandardWebhookID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] <= ' ' || id[i] > '~' {
			return false
		}
	}
	return true
}

// Events reads the event log for this client's merchant and its environment
// (book), by cursor.
func (c *Client) Events() eventlog.Reader {
	return eventlog.ReaderFunc(func(ctx context.Context, q eventlog.Query) (eventlog.Page, error) {
		q, err := eventlog.Normalize(q)
		if err != nil {
			return eventlog.Page{}, err
		}
		params := billing.EventListParams{Cursor: q.After, Types: q.Types, Limit: q.Limit}
		p, err := call[billing.EventPage](ctx, c, "GET /v1/events", nil, "", params)
		var status *billing.StatusError
		switch {
		case errors.As(err, &status) && status.Code == billing.CodeInvalidCursor:
			return eventlog.Page{}, errors.Join(eventlog.ErrInvalidCursor, err)
		case errors.As(err, &status) && status.Code == billing.CodeEventCursorExpired:
			return eventlog.Page{}, errors.Join(eventlog.ErrExpiredCursor, err)
		case err != nil:
			return eventlog.Page{}, err
		}
		out := eventlog.Page{Events: []eventlog.Event{}, NextCursor: p.NextCursor, HasMore: p.HasMore, RetentionSeconds: p.RetentionSeconds}
		for _, e := range p.Data {
			out.Events = append(out.Events, eventlog.Event{ID: e.ID, Source: e.Source, Scope: e.MerchantID.String(), Type: e.Type, Version: e.Version, OccurredAt: e.OccurredAt, RecordedAt: e.RecordedAt, Subject: eventlog.Subject{Type: e.Subject.Type, ID: e.Subject.ID}, Data: e.Data})
		}
		return out, nil
	})
}
