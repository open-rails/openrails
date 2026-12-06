package openrails

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestVerifyEventNoticeParityWithHelpersWebhook(t *testing.T) {
	makeSecret := func(n int) string {
		raw := make([]byte, n)
		_, err := rand.Read(raw)
		require.NoError(t, err)
		return "whsec_" + base64.StdEncoding.EncodeToString(raw)
	}

	activeSecret := makeSecret(32)
	previousSecret := makeSecret(32)
	shortSecret := makeSecret(23)
	longSecret := makeSecret(65)
	unprefixedSecret := strings.TrimPrefix(activeSecret, "whsec_")

	merchantID := billing.MerchantID(uuid.New())
	body, err := json.Marshal(billing.EventNotice{
		Type: billing.EventLogUpdated,
		Data: billing.EventNoticeData{
			MerchantID: merchantID,
			Position:   99,
		},
	})
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Second)

	makeHeader := func(id string, at time.Time, sig string) http.Header {
		h := http.Header{}
		if id != "" {
			h.Set("webhook-id", id)
		}
		if !at.IsZero() {
			h.Set("webhook-timestamp", strconv.FormatInt(at.Unix(), 10))
		}
		if sig != "" {
			h.Set("webhook-signature", sig)
		}
		return h
	}

	validDualSig := billing.SignStandardWebhook("msg_1", now, body, activeSecret, previousSecret)
	helperKey, err := webhook.ParseSecret(activeSecret)
	require.NoError(t, err)
	helperSignedHeader := http.Header{}
	webhook.Sign(helperSignedHeader, helperKey, "msg_helper", now, body)

	cases := []struct {
		name   string
		header http.Header
		body   []byte
		secret string
		wantOK bool
	}{
		{
			name:   "valid active key in multi-sig header",
			header: makeHeader("msg_1", now, validDualSig),
			body:   body,
			secret: activeSecret,
			wantOK: true,
		},
		{
			name:   "valid previous key in multi-sig header",
			header: makeHeader("msg_1", now, validDualSig),
			body:   body,
			secret: previousSecret,
			wantOK: true,
		},
		{
			name:   "valid unprefixed secret",
			header: makeHeader("msg_1", now, validDualSig),
			body:   body,
			secret: unprefixedSecret,
			wantOK: true,
		},
		{
			name:   "valid signed by helpers/notify/webhook.Sign",
			header: helperSignedHeader,
			body:   body,
			secret: activeSecret,
			wantOK: true,
		},
		{
			name:   "valid with non-v1 and malformed sig entries alongside valid v1",
			header: makeHeader("msg_1", now, "v2,AAAA v1,not-base64 "+validDualSig),
			body:   body,
			secret: activeSecret,
			wantOK: true,
		},
		{
			name:   "timestamp at +4m59s accepted",
			header: makeHeader("msg_future", now.Add(4*time.Minute+59*time.Second), billing.SignStandardWebhook("msg_future", now.Add(4*time.Minute+59*time.Second), body, activeSecret)),
			body:   body,
			secret: activeSecret,
			wantOK: true,
		},
		{
			name:   "timestamp at -4m59s accepted",
			header: makeHeader("msg_past", now.Add(-(4*time.Minute + 59*time.Second)), billing.SignStandardWebhook("msg_past", now.Add(-(4*time.Minute+59*time.Second)), body, activeSecret)),
			body:   body,
			secret: activeSecret,
			wantOK: true,
		},
		{
			name:   "timestamp outside +5m rejected",
			header: makeHeader("msg_too_future", now.Add(5*time.Minute+time.Second), billing.SignStandardWebhook("msg_too_future", now.Add(5*time.Minute+time.Second), body, activeSecret)),
			body:   body,
			secret: activeSecret,
			wantOK: false,
		},
		{
			name:   "timestamp outside -5m rejected",
			header: makeHeader("msg_too_past", now.Add(-(5*time.Minute + time.Second)), billing.SignStandardWebhook("msg_too_past", now.Add(-(5*time.Minute+time.Second)), body, activeSecret)),
			body:   body,
			secret: activeSecret,
			wantOK: false,
		},
		{
			name:   "tampered body rejected",
			header: makeHeader("msg_1", now, validDualSig),
			body:   append(append([]byte(nil), body...), ' '),
			secret: activeSecret,
			wantOK: false,
		},
		{
			name:   "missing id rejected",
			header: makeHeader("", now, validDualSig),
			body:   body,
			secret: activeSecret,
			wantOK: false,
		},
		{
			name:   "id with space rejected",
			header: makeHeader("msg 1", now, billing.SignStandardWebhook("msg 1", now, body, activeSecret)),
			body:   body,
			secret: activeSecret,
			wantOK: false,
		},
		{
			name:   "id longer than 256 rejected",
			header: makeHeader(strings.Repeat("a", 257), now, billing.SignStandardWebhook(strings.Repeat("a", 257), now, body, activeSecret)),
			body:   body,
			secret: activeSecret,
			wantOK: false,
		},
		{
			name:   "missing timestamp rejected",
			header: makeHeader("msg_1", time.Time{}, validDualSig),
			body:   body,
			secret: activeSecret,
			wantOK: false,
		},
		{
			name:   "missing signature rejected",
			header: makeHeader("msg_1", now, ""),
			body:   body,
			secret: activeSecret,
			wantOK: false,
		},
		{
			name:   "only v2 signature rejected",
			header: makeHeader("msg_1", now, "v2,"+base64.StdEncoding.EncodeToString(make([]byte, 32))),
			body:   body,
			secret: activeSecret,
			wantOK: false,
		},
		{
			name:   "secret shorter than 24 bytes rejected",
			header: makeHeader("msg_1", now, validDualSig),
			body:   body,
			secret: shortSecret,
			wantOK: false,
		},
		{
			name:   "secret longer than 64 bytes rejected",
			header: makeHeader("msg_1", now, validDualSig),
			body:   body,
			secret: longSecret,
			wantOK: false,
		},
		{
			name:   "malformed base64 secret rejected",
			header: makeHeader("msg_1", now, validDualSig),
			body:   body,
			secret: "whsec_not-valid-base64!!!",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Check parity between helpers/notify/webhook and our pure stdlib verifier.
			refSecret, refErr := webhook.ParseSecret(tc.secret)
			if refErr == nil {
				_, refErr = webhook.Verify(tc.header, tc.body, now, refSecret)
			}

			notice, gotErr := verifyEventNoticeAt(tc.header, tc.body, tc.secret, now)

			require.Equal(t, tc.wantOK, refErr == nil, "helpers/notify/webhook unexpected result: %v", refErr)
			require.Equal(t, tc.wantOK, gotErr == nil, "verifyEventNoticeAt parity mismatch (helpers err=%v, got err=%v)", refErr, gotErr)
			if tc.wantOK {
				require.Equal(t, merchantID, notice.Data.MerchantID)
				require.Equal(t, int64(99), notice.Data.Position)
			}
		})
	}
}
