package openrails

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func TestSignStandardWebhookInteropsWithVerifyEventNotice(t *testing.T) {
	makeSecret := func() string {
		raw := make([]byte, 32)
		_, err := rand.Read(raw)
		require.NoError(t, err)
		return "whsec_" + base64.StdEncoding.EncodeToString(raw)
	}

	activeSecret := makeSecret()
	previousSecret := makeSecret()
	wrongSecret := makeSecret()

	merchantID := billing.MerchantID(uuid.New())
	body, err := json.Marshal(billing.EventNotice{
		Type: billing.EventLogUpdated,
		Data: billing.EventNoticeData{
			MerchantID: merchantID,
			Position:   42,
		},
	})
	require.NoError(t, err)

	now := time.Now().UTC()
	msgID := "msg_dual_rotation_test"
	header := http.Header{}
	header.Set("webhook-id", msgID)
	header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
	header.Set("webhook-signature", billing.SignStandardWebhook(msgID, now, body, activeSecret, previousSecret))

	// Both active and previous secrets verify during the rotation grace window.
	notice, err := VerifyEventNotice(header, body, activeSecret)
	require.NoError(t, err)
	require.Equal(t, merchantID, notice.Data.MerchantID)
	require.Equal(t, int64(42), notice.Data.Position)

	noticePrev, err := VerifyEventNotice(header, body, previousSecret)
	require.NoError(t, err)
	require.Equal(t, merchantID, noticePrev.Data.MerchantID)
	require.Equal(t, int64(42), noticePrev.Data.Position)

	// Unrelated secret fails verification.
	_, err = VerifyEventNotice(header, body, wrongSecret)
	require.Error(t, err)
}
