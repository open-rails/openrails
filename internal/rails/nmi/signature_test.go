package nmi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/open-rails/openrails/internal/merchants"
)

func nmiHeader(secret, nonce string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(nonce + "."))
	mac.Write(body)
	return "t=" + nonce + ",s=" + hex.EncodeToString(mac.Sum(nil))
}

func TestSignatureNonceIsOpaque(t *testing.T) {
	body := []byte(`{"event_id":"evt_1"}`)
	for _, nonce := range []string{"a1b2c3d4e5f6", "1000000000", "x,s=y", "nonce with spaces"} {
		header := nmiHeader("secret", nonce, body)
		got, _, err := parseSignatureHeader(header)
		if err != nil || got != nonce {
			t.Fatalf("nonce %q parsed as %q: %v", nonce, got, err)
		}
		if err := verifySignature("secret", header, body); err != nil {
			t.Fatalf("nonce %q: %v", nonce, err)
		}
	}
	upper := nmiHeader("secret", "n", body)
	cut := strings.LastIndex(upper, ",s=") + 3
	if err := verifySignature("secret", upper[:cut]+strings.ToUpper(upper[cut:]), body); err != nil {
		t.Fatalf("upper-case hex: %v", err)
	}
}

func TestSignatureRefuses(t *testing.T) {
	body := []byte(`{"event_id":"evt_1"}`)
	good := nmiHeader("secret", "nonce", body)
	for name, header := range map[string]string{
		"other secret":  nmiHeader("other", "nonce", body),
		"other nonce":   strings.Replace(good, "t=nonce", "t=nonce2", 1),
		"no nonce":      strings.Replace(good, "t=nonce", "t=", 1),
		"no signature":  "t=nonce,s=",
		"no t":          strings.TrimPrefix(good, "t=nonce,"),
		"not hex":       "t=nonce,s=zz",
		"empty":         "",
		"stripe format": "t=1,v1=" + good[strings.LastIndex(good, "=")+1:],
	} {
		if err := verifySignature("secret", header, body); err == nil {
			t.Errorf("%s: verified", name)
		}
	}
	if err := verifySignature("secret", good, append(body, ' ')); err == nil {
		t.Error("another body verified")
	}
}

func TestDeliveryRefusals(t *testing.T) {
	body := []byte(`{"event_id":"evt_1","event_type":"transaction.sale.success"}`)
	for name, tc := range map[string]struct {
		secret, header string
		body           []byte
		want           error
	}{
		"no secret":    {"", nmiHeader("secret", "n", body), body, errSecretMissing},
		"no header":    {"secret", "", body, errSignatureMissing},
		"other secret": {"secret", nmiHeader("other", "n", body), body, errSignatureInvalid},
		"not json":     {"secret", nmiHeader("secret", "n", []byte("x")), []byte("x"), errPayloadInvalid},
		"no event id":  {"secret", nmiHeader("secret", "n", []byte(`{}`)), []byte(`{}`), errEventIDMissing},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := verifyDelivery(tc.body, tc.secret, tc.header); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	d, err := verifyDelivery(body, "secret", nmiHeader("secret", "n", body))
	if err != nil || d.EventID != "evt_1" || d.EventType != "transaction.sale.success" {
		t.Fatalf("verified %+v: %v", d, err)
	}
}

func TestVerifyWithOverlap(t *testing.T) {
	body := []byte(`{"event_id":"evt_overlap","event_type":"transaction.sale.success"}`)
	sigCurrent := nmiHeader("nmi_new", "n1", body)
	sigPrevious := nmiHeader("nmi_old", "n2", body)
	sigUnknown := nmiHeader("nmi_other", "n3", body)

	// During overlap: both current and previous verify and preserve the verifying key.
	during := merchants.NMIWebhookSecrets{Current: "nmi_new", Previous: "nmi_old"}
	got, err := verifyWithOverlap(body, during, sigCurrent)
	if err != nil || got.key != "nmi_new" {
		t.Fatalf("current during overlap: key=%q err=%v", got.key, err)
	}
	got, err = verifyWithOverlap(body, during, sigPrevious)
	if err != nil || got.key != "nmi_old" {
		t.Fatalf("previous during overlap: key=%q err=%v", got.key, err)
	}
	if _, err := verifyWithOverlap(body, during, sigUnknown); !errors.Is(err, errSignatureInvalid) {
		t.Fatalf("unknown during overlap: err=%v, want %v", err, errSignatureInvalid)
	}

	// After overlap expires (Previous cleared by LoadNMIWebhookSecrets): previous is rejected.
	after := merchants.NMIWebhookSecrets{Current: "nmi_new"}
	if _, err := verifyWithOverlap(body, after, sigPrevious); !errors.Is(err, errSignatureInvalid) {
		t.Fatalf("previous after overlap: err=%v, want %v", err, errSignatureInvalid)
	}
	got, err = verifyWithOverlap(body, after, sigCurrent)
	if err != nil || got.key != "nmi_new" {
		t.Fatalf("current after overlap: key=%q err=%v", got.key, err)
	}
}
