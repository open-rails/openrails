package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// Stripe side of the subscription liveness sync: a read-only provider-truth
// probe (GET /v1/subscriptions/{id}, latest invoice expanded) that repairs
// long webhook outages.

// StripeLivenessItem is one recurring item (si_…) on a fetched Stripe
// subscription.
type StripeLivenessItem struct {
	ID                 string
	PriceID            string
	Price              json.RawMessage
	Quantity           *int
	CurrentPeriodStart time.Time
	CurrentPeriodEnd   time.Time
}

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
	// Price is that price as the first item states it.
	Price json.RawMessage
	// Items holds every recurring item (si_…) billed on this subscription.
	Items        []StripeLivenessItem
	itemsHasMore bool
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
	latestInvoiceRaw      json.RawMessage
	// Raw preserves the verbatim Stripe subscription JSON object returned by
	// GET /v1/subscriptions/{id} for provider_schedules mirroring.
	Raw json.RawMessage
}

// HTTPStripeLivenessProber is the production prober over the Stripe REST API.
type HTTPStripeLivenessProber struct {
	SecretKey  string
	HTTPClient *http.Client
}

func (p *HTTPStripeLivenessProber) httpClient() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	return stripeapi.ReadOnlyClient(30 * time.Second)
}

// NewStripeLivenessProber builds a prober from the ctx merchant's armed
// Stripe account, reusing RequireStripeSecretKey for auth. Returns an error
// when Stripe is not armed — callers skip the Stripe slice of the cohort.
func NewStripeLivenessProber(ctx context.Context, src railresolve.Source, clients *stripeapi.Factory) (*HTTPStripeLivenessProber, error) {
	_, secretKey, err := RequireStripeSecretKey(ctx, src)
	if err != nil {
		return nil, err
	}
	return &HTTPStripeLivenessProber{
		SecretKey:  secretKey,
		HTTPClient: clients.ReadOnlyClient(0),
	}, nil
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
		HasMore bool `json:"has_more"`
		Data    []struct {
			ID                 string          `json:"id"`
			Quantity           *int            `json:"quantity"`
			CurrentPeriodStart int64           `json:"current_period_start"`
			CurrentPeriodEnd   int64           `json:"current_period_end"`
			Price              json.RawMessage `json:"price"`
		} `json:"data"`
	} `json:"items"`
	LatestInvoice json.RawMessage `json:"latest_invoice"`
}

type stripeLivenessInvoiceEnvelope struct {
	ID            string          `json:"id"`
	Status        string          `json:"status"`
	Paid          bool            `json:"paid"`
	Charge        json.RawMessage `json:"charge"`
	PaymentIntent json.RawMessage `json:"payment_intent"`
	// Payments carries the charge/PaymentIntent on the pinned version,
	// where the invoice no longer has top-level charge fields.
	Payments struct {
		Data []struct {
			Status  string `json:"status"`
			Payment struct {
				Charge        json.RawMessage `json:"charge"`
				PaymentIntent json.RawMessage `json:"payment_intent"`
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
		Raw:                append(json.RawMessage(nil), body...),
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
	rec.itemsHasMore = env.Items.HasMore
	rec.Items = make([]StripeLivenessItem, 0, len(env.Items.Data))
	for _, rawItem := range env.Items.Data {
		var price struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rawItem.Price, &price)
		it := StripeLivenessItem{
			ID:      strings.TrimSpace(rawItem.ID),
			PriceID: strings.TrimSpace(price.ID),
			Price:   rawItem.Price,
		}
		if rawItem.Quantity != nil && *rawItem.Quantity > 0 {
			q := *rawItem.Quantity
			it.Quantity = &q
		}
		if rawItem.CurrentPeriodStart > 0 {
			it.CurrentPeriodStart = time.Unix(rawItem.CurrentPeriodStart, 0).UTC()
		}
		if rawItem.CurrentPeriodEnd > 0 {
			it.CurrentPeriodEnd = time.Unix(rawItem.CurrentPeriodEnd, 0).UTC()
		}
		rec.Items = append(rec.Items, it)
	}
	if len(rec.Items) > 0 {
		first := rec.Items[0]
		rec.PriceID, rec.Price = first.PriceID, first.Price
		if env.CurrentPeriodStart == 0 && !first.CurrentPeriodStart.IsZero() {
			rec.CurrentPeriodStart = first.CurrentPeriodStart
		}
		if env.CurrentPeriodEnd == 0 && !first.CurrentPeriodEnd.IsZero() {
			rec.CurrentPeriodEnd = first.CurrentPeriodEnd
		}
	}
	if isJSONObject(env.LatestInvoice) {
		var inv stripeLivenessInvoiceEnvelope
		if err := json.Unmarshal(env.LatestInvoice, &inv); err != nil {
			return StripeLivenessRecord{}, fmt.Errorf("stripe subscription latest_invoice parse failed: %w", err)
		}
		if strings.TrimSpace(inv.ID) != "" {
			rec.latestInvoiceRaw = env.LatestInvoice
			charge, intent := stripeObjectID(inv.Charge), stripeObjectID(inv.PaymentIntent)
			for _, payment := range inv.Payments.Data {
				if strings.EqualFold(strings.TrimSpace(payment.Status), "paid") {
					charge = normalize.FirstNonEmpty(charge, stripeObjectID(payment.Payment.Charge))
					intent = normalize.FirstNonEmpty(intent, stripeObjectID(payment.Payment.PaymentIntent))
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
	} else if id := stripeObjectID(env.LatestInvoice); id != "" {
		rec.LatestInvoiceID = id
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

	values := url.Values{}
	values.Add("expand[]", "latest_invoice")
	values.Add("expand[]", "latest_invoice.payments")
	values.Add("expand[]", "latest_invoice.amount_paid_off_stripe")
	reqURL := stripeapi.APIBase + "/v1/subscriptions/" + url.PathEscape(id) + "?" + values.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return StripeLivenessRecord{}, err
	}
	req.Header.Set("Authorization", "Bearer "+p.SecretKey)

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return StripeLivenessRecord{}, fmt.Errorf("stripe subscription probe failed: %w", err)
	}
	body, readErr := stripeapi.ReadBody(resp.Body, 0)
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
		_ = json.Unmarshal(body, &envelope)
		if resp.StatusCode == http.StatusNotFound && envelope.Error.Code == "resource_missing" {
			return StripeLivenessRecord{Found: false}, nil
		}
		apiErr := &APIError{Status: resp.StatusCode, Code: envelope.Error.Code, Message: ParseStripeAPIError(body)}
		return StripeLivenessRecord{}, fmt.Errorf("stripe subscription probe failed: %w", apiErr)
	}
	rec, err := parseStripeLivenessSubscription(body)
	if err != nil {
		return rec, err
	}
	if rec.itemsHasMore {
		var fullItems []StripeLivenessItem
		if listErr := p.visitBillList(ctx, "/v1/subscription_items", url.Values{"subscription": {id}}, func(raw json.RawMessage) error {
			var rawItem struct {
				ID                 string          `json:"id"`
				Quantity           *int            `json:"quantity"`
				CurrentPeriodStart int64           `json:"current_period_start"`
				CurrentPeriodEnd   int64           `json:"current_period_end"`
				Price              json.RawMessage `json:"price"`
			}
			if err := json.Unmarshal(raw, &rawItem); err != nil {
				return fmt.Errorf("decode stripe subscription item: %w", err)
			}
			var price struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(rawItem.Price, &price)
			it := StripeLivenessItem{
				ID:      strings.TrimSpace(rawItem.ID),
				PriceID: strings.TrimSpace(price.ID),
				Price:   rawItem.Price,
			}
			if rawItem.Quantity != nil && *rawItem.Quantity > 0 {
				q := *rawItem.Quantity
				it.Quantity = &q
			}
			if rawItem.CurrentPeriodStart > 0 {
				it.CurrentPeriodStart = time.Unix(rawItem.CurrentPeriodStart, 0).UTC()
			}
			if rawItem.CurrentPeriodEnd > 0 {
				it.CurrentPeriodEnd = time.Unix(rawItem.CurrentPeriodEnd, 0).UTC()
			}
			fullItems = append(fullItems, it)
			return nil
		}); listErr != nil {
			return rec, fmt.Errorf("stripe subscription items list failed: %w", listErr)
		}
		rec.Items = fullItems
		rec.itemsHasMore = false
		if len(rec.Items) > 0 {
			rec.PriceID, rec.Price = rec.Items[0].PriceID, rec.Items[0].Price
		}
	}
	if rec.LatestInvoiceID == "" || rec.LatestInvoiceStatus == "draft" {
		return rec, nil
	}
	var bill StripeBill
	if isJSONObject(rec.latestInvoiceRaw) {
		bill, err = p.hydrateBill(ctx, rec.latestInvoiceRaw, nil)
	} else {
		bill, err = p.ReadBill(ctx, rec.LatestInvoiceID)
	}
	if err != nil {
		return rec, err
	}
	if bill.ID != rec.LatestInvoiceID || bill.SubscriptionID != id || bill.CustomerID != rec.CustomerID {
		return rec, errors.New("Stripe latest invoice identity mismatch")
	}
	rec.LatestBill = &bill
	return rec, nil
}

// StripeRemoteStatus maps a Stripe-owned subscription's status. Stripe runs
// the retries of the subscriptions it owns, so its word is final: unpaid
// grants nothing, and past_due is live only while Stripe will still retry the
// open invoice.
func StripeRemoteStatus(status string, retryExhausted bool) reconcile.SubscriptionStatus {
	switch status {
	case "active", "trialing":
		return reconcile.SubscriptionStatusActive
	case "canceled":
		return reconcile.SubscriptionStatusCanceled
	case "incomplete_expired", "unpaid":
		return reconcile.SubscriptionStatusExpired
	case "past_due":
		if retryExhausted {
			return reconcile.SubscriptionStatusExpired
		}
		return reconcile.SubscriptionStatusPastDue
	default: // incomplete, anything new
		return reconcile.SubscriptionStatusUnknown
	}
}

// StripeEndReason is why Stripe says a subscription ended, in OpenRails'
// end_reason vocabulary; "" when it does not say.
func StripeEndReason(reason string) string {
	switch reason {
	case "cancellation_requested":
		return string(models.EndReasonUser)
	case "payment_failed":
		return string(models.EndReasonDunningExhausted)
	case "payment_disputed":
		return string(models.EndReasonChargeback)
	}
	return ""
}

// StripeBillFact is the invoice obligation, separate from its real captures.
// A retry counter or paid flag without a verified invoice is not this fact.
func StripeBillFact(bill StripeBill) reconcile.RemoteTransaction {
	var start, end time.Time
	for _, line := range bill.Lines {
		if !line.PeriodStart.IsZero() && line.PeriodEnd.After(line.PeriodStart) {
			if start.IsZero() || line.PeriodStart.Before(start) {
				start = line.PeriodStart
			}
			if line.PeriodEnd.After(end) {
				end = line.PeriodEnd
			}
		}
	}
	fact := reconcile.RemoteTransaction{
		TransactionID:   bill.ID,
		SubscriptionID:  bill.SubscriptionID,
		Type:            reconcile.TransactionTypeSettlement,
		Success:         bill.Status == "paid" && bill.AmountRemaining == 0,
		Currency:        bill.Currency,
		OccurredAt:      start,
		ProviderBill:    &bill,
		BillPeriodStart: &start,
		BillPeriodEnd:   &end,
	}
	// An adjustment never grants another subscription period.
	if bill.Reason != "subscription_create" && bill.Reason != "subscription_cycle" {
		fact.SubscriptionID = ""
	}
	return fact
}

// StripeSnapshotFromLiveness maps one fetched Stripe subscription record onto a
// narrow RemoteSnapshot for the decider. Shared by the Verifier's probe and
// the webhook fetch-and-converge path.
func StripeSnapshotFromLiveness(railSubID string, rec StripeLivenessRecord, now time.Time) *reconcile.RemoteSnapshot {
	snap := &reconcile.RemoteSnapshot{
		Provider:  reconcile.ProviderStripe,
		FetchedAt: now,
		// Found=false is Stripe's resource_missing: exhaustive for this subject.
		Coverage:     reconcile.SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: reconcile.Capabilities{Subscriptions: true, Transactions: true},
	}
	if !rec.Found {
		return snap
	}
	sub := reconcile.RemoteSubscription{
		RailSubscriptionID: railSubID,
		Status:             StripeRemoteStatus(rec.Status, rec.LatestInvoiceRetryExhausted),
		RawStatus:          rec.Status,
		Paused:             rec.Status == "paused",
		CustomerID:         rec.CustomerID,
		PlanID:             rec.PriceID,
		Raw:                rec.Raw,
	}
	if !rec.CurrentPeriodEnd.IsZero() {
		end := rec.CurrentPeriodEnd
		sub.NextBillingAt = &end
	}
	if !rec.CurrentPeriodStart.IsZero() {
		start := rec.CurrentPeriodStart
		sub.PeriodStart = &start
	}
	if !rec.StartedAt.IsZero() {
		began := rec.StartedAt
		sub.StartedAt = &began
	}
	// Only a subscription Stripe ended states its cancel, as the full read
	// does: whose and when.
	if rec.Status == "canceled" || rec.Status == "incomplete_expired" {
		if !rec.CanceledAt.IsZero() {
			at := rec.CanceledAt
			sub.CanceledAt = &at
		}
		sub.EndReason = StripeEndReason(rec.CancellationReason)
	}
	snap.Subscriptions = []reconcile.RemoteSubscription{sub}
	// Invoice settlement is an obligation fact, not a fabricated Charge.
	// Actual cash is verified and recorded from each invoice payment.
	if rec.LatestBill != nil {
		snap.Transactions = append(snap.Transactions, StripeBillFact(*rec.LatestBill))
	}
	// Stripe's failed collection attempt on the latest invoice is decline
	// evidence and the cycle's attempt history, dated by the invoice and named
	// by its charge, else its invoice. It is never money. A dead
	// subscription's failed invoice is no decline in progress, and an unpaid
	// proration (a tier change) is no declined renewal.
	attempt := normalize.FirstNonEmpty(rec.LatestInvoiceTransactionID, rec.LatestInvoiceID)
	if rec.LatestBill != nil && rec.LatestInvoiceCollectionFailed && rec.LatestInvoiceAmountDue > 0 && sub.Status != reconcile.SubscriptionStatusExpired &&
		!strings.EqualFold(rec.LatestInvoiceBillingReason, "subscription_update") &&
		attempt != "" && !rec.LatestInvoiceCreated.IsZero() {
		snap.Transactions = append(snap.Transactions, reconcile.RemoteTransaction{
			TransactionID:  "failed:" + attempt,
			ProviderBill:   rec.LatestBill,
			SubscriptionID: railSubID,
			Type:           reconcile.TransactionTypeDecline,
			AmountCents:    rec.LatestInvoiceAmountDue,
			Currency:       rec.LatestInvoiceCurrency,
			OccurredAt:     rec.LatestInvoiceCreated,
		})
	}

	return snap
}
