package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/railresolve"

	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// Stripe side of the subscription liveness sync: a read-only provider-truth
// probe (GET /v1/subscriptions/{id}, latest invoice expanded) that repairs
// long webhook outages.

// StripeLivenessRecord is the normalized remote-truth view of one Stripe
// subscription for liveness classification. Found=false means Stripe answered
// that it does not know the subscription (404 resource_missing).
type StripeLivenessRecord struct {
	Found             bool
	Status            string
	CancelAtPeriodEnd bool
	CanceledAt        time.Time
	// CancellationReason is Stripe's cancellation_details.reason
	// (cancellation_requested, payment_failed, payment_disputed); "" when
	// it states none.
	CancellationReason string
	CurrentPeriodStart time.Time
	CurrentPeriodEnd   time.Time
	// StartedAt is when the subscription began, as Stripe states it
	// (start_date); zero when it states none.
	StartedAt time.Time
	// CustomerID is Stripe's cus_… id; Metadata is the subscription metadata
	// (purchase stamps user_id / internal_price_id / order_attempt_id there).
	// PriceID is the first item's Stripe price id. Identity for converge comes
	// from this fetch, never from webhook payloads.
	CustomerID string
	Metadata   map[string]string
	PriceID    string
	// Price is that price as the item states it.
	Price json.RawMessage
	// Items is how many prices it bills: one held on a price bills one.
	Items int
	// Latest invoice evidence (zero values when no invoice is attached).
	// LatestInvoiceTransactionID is the charge, else the PaymentIntent; an
	// invoice id names the bill, never a money movement. LatestBill is the
	// finalized invoice read in full.
	LatestBill                 *StripeBill
	LatestInvoicePaid          bool
	LatestInvoiceID            string
	LatestInvoiceStatus        string
	LatestInvoiceTransactionID string
	LatestInvoiceAmountPaid    int64
	LatestInvoiceAmountDue     int64
	LatestInvoiceCurrency      string
	LatestInvoiceCreated       time.Time
	LatestInvoiceBillingReason string
	// LatestInvoiceCollectionFailed: Stripe tried to collect the invoice
	// and failed. A draft (not yet finalized) or an open invoice with no
	// attempt yet is a renewal in progress, not a decline.
	LatestInvoiceCollectionFailed bool
	// LatestInvoiceRetryExhausted: the invoice is open and Stripe has no
	// further payment attempt scheduled.
	LatestInvoiceRetryExhausted bool
	// LatestInvoicePriceIDs are the Stripe prices the latest invoice bills:
	// a price change is paid only by an invoice for the new price.
	LatestInvoicePriceIDs []string
}

// HTTPStripeLivenessProber is the production prober over the Stripe REST API.
type HTTPStripeLivenessProber struct {
	SecretKey  string
	HTTPClient *http.Client
}

// NewStripeLivenessProber builds a prober from the ctx merchant's armed
// Stripe account, reusing RequireStripeSecretKey for auth. Returns an error
// when Stripe is not armed — callers skip the Stripe slice of the cohort.
func NewStripeLivenessProber(ctx context.Context, src railresolve.Source) (*HTTPStripeLivenessProber, error) {
	_, secretKey, err := RequireStripeSecretKey(ctx, src)
	if err != nil {
		return nil, err
	}
	return &HTTPStripeLivenessProber{SecretKey: secretKey}, nil
}

type stripeLivenessSubscriptionEnvelope struct {
	ID                  string `json:"id"`
	Status              string `json:"status"`
	CancelAtPeriodEnd   bool   `json:"cancel_at_period_end"`
	CanceledAt          int64  `json:"canceled_at"`
	CancellationDetails struct {
		Reason string `json:"reason"`
	} `json:"cancellation_details"`
	CurrentPeriodStart int64             `json:"current_period_start"`
	CurrentPeriodEnd   int64             `json:"current_period_end"`
	StartDate          int64             `json:"start_date"`
	Customer           string            `json:"customer"`
	Metadata           map[string]string `json:"metadata"`
	// Since API 2025-03-31 (and so on the pinned version) the billing period
	// lives on the subscription items; the top-level fields are the legacy
	// shape and are read only when present.
	Items struct {
		Data []struct {
			CurrentPeriodStart int64           `json:"current_period_start"`
			CurrentPeriodEnd   int64           `json:"current_period_end"`
			Price              json.RawMessage `json:"price"`
		} `json:"data"`
	} `json:"items"`
	LatestInvoice struct {
		ID            string `json:"id"`
		Status        string `json:"status"`
		Paid          bool   `json:"paid"`
		Charge        string `json:"charge"`
		PaymentIntent string `json:"payment_intent"`
		// Payments carries the charge/PaymentIntent on the pinned version,
		// where the invoice no longer has top-level charge fields.
		Payments struct {
			Data []struct {
				Status  string `json:"status"`
				Payment struct {
					Charge        string `json:"charge"`
					PaymentIntent string `json:"payment_intent"`
				} `json:"payment"`
			} `json:"data"`
		} `json:"payments"`
		AttemptCount       int64  `json:"attempt_count"`
		NextPaymentAttempt int64  `json:"next_payment_attempt"`
		AmountPaid         int64  `json:"amount_paid"`
		AmountDue          int64  `json:"amount_due"`
		Currency           string `json:"currency"`
		Created            int64  `json:"created"`
		BillingReason      string `json:"billing_reason"`
		// Lines carry the billed price under pricing.price_details on the
		// pinned version.
		Lines struct {
			Data []struct {
				Pricing struct {
					PriceDetails struct {
						Price string `json:"price"`
					} `json:"price_details"`
				} `json:"pricing"`
			} `json:"data"`
		} `json:"lines"`
	} `json:"latest_invoice"`
}

// parseStripeLivenessSubscription decodes one expanded subscription envelope
// into the normalized record. Split from the HTTP path for unit testing.
func parseStripeLivenessSubscription(body []byte) (StripeLivenessRecord, error) {
	var env stripeLivenessSubscriptionEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return StripeLivenessRecord{}, fmt.Errorf("stripe subscription parse failed: %w", err)
	}
	rec := StripeLivenessRecord{
		Found:              strings.TrimSpace(env.ID) != "",
		Status:             strings.TrimSpace(strings.ToLower(env.Status)),
		CancelAtPeriodEnd:  env.CancelAtPeriodEnd,
		CancellationReason: strings.TrimSpace(env.CancellationDetails.Reason),
		CustomerID:         strings.TrimSpace(env.Customer),
		Metadata:           env.Metadata,
	}
	if env.CanceledAt > 0 {
		rec.CanceledAt = time.Unix(env.CanceledAt, 0).UTC()
	}
	if env.StartDate > 0 {
		rec.StartedAt = time.Unix(env.StartDate, 0).UTC()
	}
	if env.CurrentPeriodStart > 0 {
		rec.CurrentPeriodStart = time.Unix(env.CurrentPeriodStart, 0).UTC()
	}
	if env.CurrentPeriodEnd > 0 {
		rec.CurrentPeriodEnd = time.Unix(env.CurrentPeriodEnd, 0).UTC()
	}
	rec.Items = len(env.Items.Data)
	if len(env.Items.Data) > 0 {
		item := env.Items.Data[0]
		var price struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(item.Price, &price)
		rec.PriceID, rec.Price = strings.TrimSpace(price.ID), item.Price
		if env.CurrentPeriodStart == 0 && item.CurrentPeriodStart > 0 {
			rec.CurrentPeriodStart = time.Unix(item.CurrentPeriodStart, 0).UTC()
		}
		if env.CurrentPeriodEnd == 0 && item.CurrentPeriodEnd > 0 {
			rec.CurrentPeriodEnd = time.Unix(item.CurrentPeriodEnd, 0).UTC()
		}
	}
	inv := env.LatestInvoice
	if strings.TrimSpace(inv.ID) != "" {
		charge, intent := inv.Charge, inv.PaymentIntent
		for _, payment := range inv.Payments.Data {
			if strings.EqualFold(strings.TrimSpace(payment.Status), "paid") {
				charge = normalize.FirstNonEmpty(charge, payment.Payment.Charge)
				intent = normalize.FirstNonEmpty(intent, payment.Payment.PaymentIntent)
			}
		}
		rec.LatestInvoicePaid = inv.Paid || strings.EqualFold(strings.TrimSpace(inv.Status), "paid")
		rec.LatestInvoiceID = strings.TrimSpace(inv.ID)
		rec.LatestInvoiceStatus = strings.ToLower(strings.TrimSpace(inv.Status))
		rec.LatestInvoiceTransactionID = normalize.FirstNonEmpty(charge, intent)
		rec.LatestInvoiceAmountPaid = inv.AmountPaid
		rec.LatestInvoiceAmountDue = inv.AmountDue
		rec.LatestInvoiceCurrency = strings.TrimSpace(inv.Currency)
		rec.LatestInvoiceBillingReason = strings.TrimSpace(inv.BillingReason)
		status := strings.ToLower(strings.TrimSpace(inv.Status))
		rec.LatestInvoiceCollectionFailed = !rec.LatestInvoicePaid && (status == "uncollectible" || (status == "open" && inv.AttemptCount > 0))
		rec.LatestInvoiceRetryExhausted = !rec.LatestInvoicePaid && status == "open" && inv.NextPaymentAttempt == 0
		for _, line := range inv.Lines.Data {
			if price := strings.TrimSpace(line.Pricing.PriceDetails.Price); price != "" {
				rec.LatestInvoicePriceIDs = append(rec.LatestInvoicePriceIDs, price)
			}
		}
		if inv.Created > 0 {
			rec.LatestInvoiceCreated = time.Unix(inv.Created, 0).UTC()
		}
	}
	return rec, nil
}

// ProbeSubscription fetches GET /v1/subscriptions/{id} with its latest
// invoice and that invoice's payments expanded. Only a 404 resource_missing
// returns Found=false: any other 404 (a misrouted read) is an error, never
// evidence that the subscription is gone.
func (p *HTTPStripeLivenessProber) ProbeSubscription(ctx context.Context, railSubscriptionID string) (StripeLivenessRecord, error) {
	id := strings.TrimSpace(railSubscriptionID)
	if id == "" {
		return StripeLivenessRecord{}, errors.New("rail subscription id is required")
	}
	if strings.TrimSpace(p.SecretKey) == "" {
		return StripeLivenessRecord{}, errors.New("stripe secret key is required")
	}

	client := p.HTTPClient
	if client == nil {
		// Read-only by design: the prober only GETs; the write-blocked client
		// keeps any future mutation on this path failing loudly at the choke.
		client = stripeapi.ReadOnlyClient(30 * time.Second)
	}

	values := url.Values{}
	values.Add("expand[]", "latest_invoice")
	values.Add("expand[]", "latest_invoice.payments")
	reqURL := stripeapi.APIBase + "/v1/subscriptions/" + url.PathEscape(id) + "?" + values.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return StripeLivenessRecord{}, err
	}
	req.Header.Set("Authorization", "Bearer "+p.SecretKey)

	resp, err := client.Do(req)
	if err != nil {
		return StripeLivenessRecord{}, fmt.Errorf("stripe subscription probe failed: %w", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return StripeLivenessRecord{}, fmt.Errorf("read stripe subscription probe response: %w", readErr)
	}
	if resp.StatusCode >= 400 {
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if resp.StatusCode == http.StatusNotFound && json.Unmarshal(body, &envelope) == nil && envelope.Error.Code == "resource_missing" {
			return StripeLivenessRecord{Found: false}, nil
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return StripeLivenessRecord{}, fmt.Errorf("stripe subscription probe failed (%d): %w: %s", resp.StatusCode, stripeapi.ErrKeyRefused, ParseStripeAPIError(body))
		}
		return StripeLivenessRecord{}, fmt.Errorf("stripe subscription probe failed (%d): %s", resp.StatusCode, ParseStripeAPIError(body))
	}
	rec, err := parseStripeLivenessSubscription(body)
	if err != nil || rec.LatestInvoiceID == "" || rec.LatestInvoiceStatus == "draft" {
		return rec, err
	}
	bill, err := p.ReadBill(ctx, rec.LatestInvoiceID)
	if err != nil {
		return rec, err
	}
	if bill.SubscriptionID != id || bill.CustomerID != rec.CustomerID {
		return rec, errors.New("Stripe latest invoice identity mismatch")
	}
	rec.LatestBill = &bill
	return rec, nil
}
