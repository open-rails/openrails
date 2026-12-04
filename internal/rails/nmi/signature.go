package nmi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var (
	errPayloadInvalid   = errors.New("invalid webhook payload")
	errEventIDMissing   = errors.New("missing webhook event id")
	errSecretMissing    = errors.New("nmi webhook secret not configured")
	errSignatureMissing = errors.New("missing webhook signature")
	errSignatureInvalid = errors.New("invalid webhook signature")
)

// delivery is an NMI webhook whose signature verified.
type delivery struct {
	EventID   string
	EventType string
	Body      []byte
	Signature string
}

// verifyDelivery checks an NMI delivery's signature with secret and reads its
// event id and type.
func verifyDelivery(body []byte, secret, header string) (delivery, error) {
	if strings.TrimSpace(secret) == "" {
		return delivery{}, errSecretMissing
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return delivery{}, errSignatureMissing
	}
	if err := verifySignature(secret, header, body); err != nil {
		return delivery{}, fmt.Errorf("%w: %v", errSignatureInvalid, err)
	}
	var payload struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return delivery{}, fmt.Errorf("%w: %v", errPayloadInvalid, err)
	}
	payload.EventID = strings.TrimSpace(payload.EventID)
	if payload.EventID == "" {
		return delivery{}, errEventIDMissing
	}
	return delivery{EventID: payload.EventID, EventType: strings.TrimSpace(payload.EventType), Body: body, Signature: header}, nil
}

// parseSignatureHeader splits an NMI Webhook-Signature header,
// "t=<nonce>,s=<hex>", as NMI's sample reads it: the nonce runs to the last
// ",s=". The nonce is opaque; it only enters the HMAC.
func parseSignatureHeader(header string) (string, string, error) {
	header = strings.TrimSpace(header)
	cut := strings.LastIndex(header, ",s=")
	if !strings.HasPrefix(header, "t=") || cut < len("t=") {
		return "", "", fmt.Errorf("unrecognized webhook signature format")
	}
	nonce, sig := header[len("t="):cut], header[cut+len(",s="):]
	if nonce == "" || sig == "" {
		return "", "", fmt.Errorf("unrecognized webhook signature format")
	}
	return nonce, sig, nil
}

// verifySignature authenticates an NMI webhook: HMAC-SHA256 over
// "<nonce>.<body>". NMI's t is a nonce, not a time, so there is no replay
// window; a replay is the same event_id, which webhook deduplication answers
// once.
func verifySignature(secret, header string, body []byte) error {
	nonce, signature, err := parseSignatureHeader(header)
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(nonce + "."))
	_, _ = mac.Write(body)
	providedSig, err := hex.DecodeString(strings.ToLower(signature))
	if err != nil {
		return fmt.Errorf("invalid webhook signature")
	}
	if !hmac.Equal(providedSig, mac.Sum(nil)) {
		return fmt.Errorf("invalid webhook signature")
	}
	return nil
}
