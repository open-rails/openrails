package stripe

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/secretset"
)

func stripeHeader(secret string, at time.Time, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(mac.Sum(nil)))
}

func TestDeliveryVerifiesWithAnyDeclaredSecret(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"invoice.paid"}`)
	now := time.Now()
	d, err := verifyDeliveryAny(body, []string{"whsec_snapshot", "whsec_thin"}, stripeHeader("whsec_thin", now, body))
	if err != nil {
		t.Fatal(err)
	}
	if d.EventID != "evt_1" || d.EventType != "invoice.paid" {
		t.Fatalf("read %+v", d)
	}
}

func TestDeliveryRefuses(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"invoice.paid"}`)
	now := time.Now()
	for name, tc := range map[string]struct {
		secrets []string
		header  string
		body    []byte
		want    error
	}{
		"another secret":     {[]string{"whsec_a"}, stripeHeader("whsec_b", now, body), body, errSignatureInvalid},
		"past the tolerance": {[]string{"whsec_a"}, stripeHeader("whsec_a", now.Add(-signatureTolerance-time.Minute), body), body, errSignatureInvalid},
		"ahead of tolerance": {[]string{"whsec_a"}, stripeHeader("whsec_a", now.Add(signatureTolerance+time.Minute), body), body, errSignatureInvalid},
		"another body":       {[]string{"whsec_a"}, stripeHeader("whsec_a", now, body), append(body, ' '), errSignatureInvalid},
		"no header":          {[]string{"whsec_a"}, "", body, errSignatureMissing},
		"no secret":          {nil, stripeHeader("whsec_a", now, body), body, errSignatureRequired},
		"no event id":        {[]string{"whsec_a"}, stripeHeader("whsec_a", now, []byte(`{"type":"x"}`)), []byte(`{"type":"x"}`), errPayloadInvalid},
		"nmi's header":       {[]string{"whsec_a"}, "t=nonce,s=00", body, errSignatureInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := verifyDeliveryAny(tc.body, tc.secrets, tc.header); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestWebhookSigningSecretsRing(t *testing.T) {
	body := []byte(`{"id":"evt_overlap","type":"invoice.paid"}`)
	now := time.Now().UTC()
	sigCurrent := stripeHeader("whsec_new_1234", now, body)
	sigOld1 := stripeHeader("whsec_old1_5678", now, body)
	sigOld2 := stripeHeader("whsec_old2_9012", now, body)

	var ring secretset.Ring
	_, _ = ring.Rotate("whsec_old2_9012", now.Add(-2*time.Hour), 24*time.Hour)
	_, _ = ring.Rotate("whsec_old1_5678", now.Add(-time.Hour), 24*time.Hour)
	_, _ = ring.Rotate("whsec_new_1234", now, 24*time.Hour)

	// During overlap: current and ALL unexpired retiring secrets verify.
	during := webhookSigningSecrets(merchants.StripeCredentials{
		WebhookSigningSecret: "whsec_new_1234",
		WebhookSigningRing:   &ring,
		Now:                  now,
	})
	if _, err := verifyDeliveryAny(body, during, sigCurrent); err != nil {
		t.Fatalf("current during overlap: %v", err)
	}
	if _, err := verifyDeliveryAny(body, during, sigOld1); err != nil {
		t.Fatalf("old1 during overlap: %v", err)
	}
	if _, err := verifyDeliveryAny(body, during, sigOld2); err != nil {
		t.Fatalf("old2 during overlap: %v", err)
	}

	// After retiring secrets expire: only current verifies.
	after := webhookSigningSecrets(merchants.StripeCredentials{
		WebhookSigningSecret: "whsec_new_1234",
		WebhookSigningRing:   &ring,
		Now:                  now.Add(25 * time.Hour),
	})
	if _, err := verifyDeliveryAny(body, after, sigOld1); !errors.Is(err, errSignatureInvalid) {
		t.Fatalf("old1 after expiry: err=%v, want %v", err, errSignatureInvalid)
	}
	if _, err := verifyDeliveryAny(body, after, sigOld2); !errors.Is(err, errSignatureInvalid) {
		t.Fatalf("old2 after expiry: err=%v, want %v", err, errSignatureInvalid)
	}
	if _, err := verifyDeliveryAny(body, after, sigCurrent); err != nil {
		t.Fatalf("current after expiry: %v", err)
	}
}
