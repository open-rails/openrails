package stripe

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// signatureTolerance is how far a signature's timestamp may be from now.
const signatureTolerance = 5 * time.Minute

var (
	errPayloadInvalid    = errors.New("invalid webhook payload")
	errSignatureInvalid  = errors.New("invalid webhook signature")
	errSignatureMissing  = errors.New("missing webhook signature")
	errSignatureRequired = errors.New("webhook signature required")
)

// delivery is a Stripe webhook whose signature verified.
type delivery struct {
	EventID   string
	EventType string
	Body      []byte
	Signature string
}

// verifyDeliveryAny verifies the delivery against each secret, accepting the
// first that validates. Snapshot and thin Event Destinations sign the same
// payload with their own secret, so one endpoint tries both. An error that is
// not a signature mismatch (missing header, invalid payload) is not
// secret-specific and ends the search.
func verifyDeliveryAny(body []byte, secrets []string, header string) (delivery, error) {
	if len(secrets) == 0 {
		return verifyDelivery(body, "", header)
	}
	var lastErr error
	for _, secret := range secrets {
		d, err := verifyDelivery(body, secret, header)
		if err == nil {
			return d, nil
		}
		lastErr = err
		if !errors.Is(err, errSignatureInvalid) {
			return delivery{}, err
		}
	}
	return delivery{}, lastErr
}

// verifyDelivery checks a Stripe delivery's signature with secret and reads
// its event id and type.
func verifyDelivery(body []byte, secret, header string) (delivery, error) {
	if strings.TrimSpace(secret) == "" {
		return delivery{}, errSignatureRequired
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return delivery{}, errSignatureMissing
	}
	if err := verifySignature(secret, header, body); err != nil {
		return delivery{}, fmt.Errorf("%w: %v", errSignatureInvalid, err)
	}
	eventID, eventType, err := eventMeta(body)
	if err != nil {
		return delivery{}, fmt.Errorf("%w: %v", errPayloadInvalid, err)
	}
	return delivery{EventID: eventID, EventType: eventType, Body: body, Signature: header}, nil
}

// eventMeta reads a Stripe event's id and type.
func eventMeta(body []byte) (string, string, error) {
	var payload struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(payload.ID) == "" || strings.TrimSpace(payload.Type) == "" {
		return "", "", fmt.Errorf("missing event id or type")
	}
	return payload.ID, payload.Type, nil
}

// parseSignatureHeader extracts the timestamp and the v1 signatures from a
// Stripe-Signature header ("t=...,v1=...,v1=...").
func parseSignatureHeader(header string) (string, []string) {
	parts := strings.Split(header, ",")
	var ts string
	sigs := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "t=") {
			ts = strings.TrimPrefix(part, "t=")
			continue
		}
		if strings.HasPrefix(part, "v1=") {
			sigs = append(sigs, strings.TrimPrefix(part, "v1="))
		}
	}
	return ts, sigs
}

// verifySignature authenticates a Stripe webhook's HMAC and refuses a
// timestamp outside signatureTolerance.
func verifySignature(secret, header string, body []byte) error {
	timestamp, signatures := parseSignatureHeader(header)
	if timestamp == "" || len(signatures) == 0 {
		return fmt.Errorf("invalid stripe signature header")
	}
	tsInt, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid stripe signature timestamp")
	}
	now := time.Now().Unix() //openrails:clock Stripe signs deliveries on physical wall time
	tol := int64(signatureTolerance.Seconds())
	if now-tsInt > tol || tsInt-now > tol {
		return fmt.Errorf("stripe signature timestamp outside tolerance")
	}

	signedPayload := fmt.Sprintf("%s.%s", timestamp, string(body))
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(signedPayload))
	expected := hex.EncodeToString(mac.Sum(nil))
	for _, sig := range signatures {
		if hmac.Equal([]byte(expected), []byte(sig)) {
			return nil
		}
	}
	return fmt.Errorf("stripe signature mismatch")
}
