package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/booktag"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/retry"
)

// Fetcher pulls Stripe state with raw GETs, always through the stripeapi
// read-only transport so any write on this path fails before the network.
// Sources: /v1/subscriptions (status=all), /v1/charges, /v1/refunds and
// /v1/disputes over [Since,Until].
//
// Quirks: current_period_start/end live on the subscription item on current
// API versions (the item wins when the envelope is zero). A charge's
// subscription id needs an invoice expansion, so SubscriptionID stays empty and
// the invoice id stays in Raw. Vault entries come from the expanded
// default_payment_method, not an N+1 /v1/payment_methods sweep.
// invoiceDraftLookback shifts /v1/invoices created[gte] earlier than the pull
// window so renewal invoices pre-created as drafts before Since and finalized
// or paid inside [Since, Until] are captured in the bulk list.
const invoiceDraftLookback = 48 * time.Hour

type Fetcher struct {
	SecretKey string
	// HTTPClient defaults to stripeapi.ReadOnlyClient.
	HTTPClient *http.Client
	// PageLimit is the per-page list size (default and Stripe max: 100).
	PageLimit int
	// maxListResponseBytes overrides stripeapi.MaxListResponseBytes in tests.
	maxListResponseBytes int64
}

// NewFetcher builds a fetcher from a Stripe secret key, on the
// unconditionally write-blocked stripeapi client.
func NewFetcher(secretKey string) *Fetcher {
	return &Fetcher{
		SecretKey:  secretKey,
		HTTPClient: stripeapi.ReadOnlyClient(30 * time.Second),
	}
}

func (f *Fetcher) Name() string { return string(reconcile.ProviderStripe) }

func (f *Fetcher) Capabilities() reconcile.Capabilities {
	return reconcile.Capabilities{
		Subscriptions: true,
		Transactions:  true,
		Refunds:       true,
		Chargebacks:   true,
		Vault:         true,
	}
}

func (f *Fetcher) Fetch(ctx context.Context, params reconcile.FetchParams) (*reconcile.RemoteSnapshot, error) {
	scoped := params.SubscriptionID != "" || params.CustomerID != ""
	if !scoped {
		ctx = stripeapi.Bulk(ctx)
	}
	snap := &reconcile.RemoteSnapshot{
		Provider:     reconcile.ProviderStripe,
		FetchedAt:    reconcile.FetchObservedAt(params),
		Capabilities: f.Capabilities(),
	}
	if params.Reversals {
		return f.fetchReversals(ctx, params, snap)
	}
	snap.Coverage.TransactionsExhaustive = true
	snap.Coverage.TransactionsPaginatedComplete = true
	snap.Coverage.TransactionWindowSince = reconcile.TimePtrIfSet(params.Since)
	snap.Coverage.TransactionWindowUntil = reconcile.TimePtrIfSet(params.Until)

	subPages, err := f.listSubscriptions(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("stripe subscriptions: %w", err)
	}
	subByID := make(map[string]reconcile.RemoteSubscription, len(subPages))
	subCustomers := make(map[string]bool, len(subPages))
	subLatestInvoice := make(map[string]json.RawMessage, len(subPages))
	for _, env := range subPages {
		sub, vault := normalizeStripeSubscription(env)
		snap.Subscriptions = append(snap.Subscriptions, sub)
		if sub.RailSubscriptionID != "" {
			subByID[sub.RailSubscriptionID] = sub
			if latest := stripeSubscriptionLatestInvoice(env); isJSONObject(latest) {
				subLatestInvoice[sub.RailSubscriptionID] = latest
			}
		}
		if sub.CustomerID != "" {
			subCustomers[sub.CustomerID] = true
		}
		if vault != nil {
			snap.PaymentMethods = append(snap.PaymentMethods, *vault)
		}
	}
	// "Exhaustive" is an absence proof: it authorizes canceling every local
	// subscription missing from this list, so it is decided from what came
	// back. An empty 200 is indistinguishable from another account's complete
	// roster (rotated or restricted key, incident), and a customer-filtered
	// roster proves nothing about the book.
	if !scoped && len(snap.Subscriptions) > 0 {
		snap.Coverage.SubscriptionsExhaustive = true
	}

	charges, err := f.listRaw(ctx, "/v1/charges", params, nil)
	if err != nil {
		return nil, fmt.Errorf("stripe charges: %w", err)
	}
	chargeIdx := newStripeChargeIndex(charges)
	txnIdxByChargeID := make(map[string]int, len(charges))
	chargeTxnStart := len(snap.Transactions)
	for _, obj := range charges {
		txn := normalizeStripeCharge(obj)
		if txn.TransactionID != "" {
			txnIdxByChargeID[txn.TransactionID] = len(snap.Transactions)
		}
		snap.Transactions = append(snap.Transactions, txn)
	}
	chargeTxnEnd := len(snap.Transactions)

	if len(subByID) > 0 {
		if err := f.fetchAndAttachBills(ctx, params, snap, subByID, subCustomers, subLatestInvoice, chargeIdx, txnIdxByChargeID, chargeTxnStart, chargeTxnEnd); err != nil {
			return nil, err
		}
	}

	refunds, err := f.listRaw(ctx, "/v1/refunds", params, nil)
	if err != nil {
		return nil, fmt.Errorf("stripe refunds: %w", err)
	}
	for _, obj := range refunds {
		snap.Transactions = append(snap.Transactions, normalizeStripeRefund(obj))
	}

	// /v1/disputes does not accept a customer filter; skip the account-wide
	// scan during single-subscription or single-customer scoped probes.
	if scoped {
		snap.Capabilities.Chargebacks = false
	} else {
		cases, err := f.listRaw(ctx, "/v1/disputes", reconcile.FetchParams{Since: params.Since, Until: params.Until}, nil)
		if err != nil {
			return nil, fmt.Errorf("stripe disputes: %w", err)
		}
		for _, obj := range cases {
			snap.Disputes = append(snap.Disputes, obj)
			if txn, ok := normalizeStripeDispute(obj); ok {
				snap.Transactions = append(snap.Transactions, txn)
			}
		}
	}

	return snap, nil
}

func stripeSubscriptionLatestInvoice(raw json.RawMessage) json.RawMessage {
	var env struct {
		LatestInvoice json.RawMessage `json:"latest_invoice"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil
	}
	return env.LatestInvoice
}

type stripeBillAttacher struct {
	snap              *reconcile.RemoteSnapshot
	reader            *HTTPStripeLivenessProber
	subByID           map[string]reconcile.RemoteSubscription
	txnIdxByChargeID  map[string]int
	chargeIdx         *stripeChargeIndex
	seenInvoices      map[string]bool
	unreadableByInv   map[string]int
	unreadableCharges map[string]bool
}

func (a *stripeBillAttacher) addUnreadableCharges(entry *reconcile.UnreadableBill, chargeIDs []string) {
	for _, ch := range chargeIDs {
		ch = strings.TrimSpace(ch)
		if ch == "" {
			continue
		}
		a.unreadableCharges[ch] = true
		already := false
		for _, existing := range entry.ChargeIDs {
			if existing == ch {
				already = true
				break
			}
		}
		if !already {
			entry.ChargeIDs = append(entry.ChargeIDs, ch)
		}
	}
}

func (a *stripeBillAttacher) recordUnreadable(invID, subID string, chargeIDs []string, err error) {
	invID = strings.TrimSpace(invID)
	subID = strings.TrimSpace(subID)
	if invID != "" {
		if idx, ok := a.unreadableByInv[invID]; ok {
			entry := &a.snap.UnreadableBills[idx]
			if entry.SubscriptionID == "" {
				entry.SubscriptionID = subID
			}
			a.addUnreadableCharges(entry, chargeIDs)
			return
		}
	}
	entry := reconcile.UnreadableBill{
		InvoiceID:      invID,
		SubscriptionID: subID,
		Reason:         err.Error(),
	}
	a.addUnreadableCharges(&entry, chargeIDs)
	a.snap.UnreadableBills = append(a.snap.UnreadableBills, entry)
	if invID != "" {
		a.unreadableByInv[invID] = len(a.snap.UnreadableBills) - 1
	}
}

func (a *stripeBillAttacher) attachBill(bill StripeBill, fallbackCharges []string) {
	sub, ok := a.subByID[bill.SubscriptionID]
	if !ok {
		return
	}
	if bill.CustomerID != sub.CustomerID {
		charges := fallbackCharges
		if len(charges) == 0 {
			charges = extractBillChargeIDs(bill)
		}
		a.recordUnreadable(bill.ID, bill.SubscriptionID, charges, fmt.Errorf("Stripe invoice %s belongs to another customer", bill.ID))
		return
	}
	for _, payment := range bill.Payments {
		if payment.ChargeID != "" {
			if idx, found := a.txnIdxByChargeID[payment.ChargeID]; found {
				copy := bill
				a.snap.Transactions[idx].ProviderBill = &copy
			}
		}
	}
	a.snap.Transactions = append(a.snap.Transactions, StripeBillFact(bill))
}

func (a *stripeBillAttacher) hydrateAndAttachBill(ctx context.Context, raw json.RawMessage, invID, subID string) error {
	bill, err := a.reader.hydrateBill(ctx, raw, a.chargeIdx)
	if err != nil {
		if isStripeBillFatalError(ctx, err) {
			return fmt.Errorf("Stripe finalized invoice history: %w", err)
		}
		a.recordUnreadable(invID, subID, extractRawInvoiceChargeIDs(raw, a.chargeIdx), err)
		return nil
	}
	a.attachBill(bill, nil)
	return nil
}

func (f *Fetcher) fetchAndAttachBills(
	ctx context.Context,
	params reconcile.FetchParams,
	snap *reconcile.RemoteSnapshot,
	subByID map[string]reconcile.RemoteSubscription,
	subCustomers map[string]bool,
	subLatestInvoice map[string]json.RawMessage,
	chargeIdx *stripeChargeIndex,
	txnIdxByChargeID map[string]int,
	chargeTxnStart, chargeTxnEnd int,
) error {
	invoiceExtra := url.Values{
		"expand[]": {"data.payments", "data.amount_paid_off_stripe"},
	}
	invoiceParams := params
	if params.SubscriptionID != "" {
		// Single-subscription probes omit created bounds so older invoices
		// settled late are never dropped.
		invoiceParams = reconcile.FetchParams{CustomerID: params.CustomerID}
		invoiceExtra.Set("subscription", params.SubscriptionID)
	} else if !invoiceParams.Since.IsZero() {
		// Shift created[gte] back to capture drafts pre-created before Since.
		invoiceParams.Since = invoiceParams.Since.Add(-invoiceDraftLookback)
	}
	invoices, err := f.listRaw(ctx, "/v1/invoices", invoiceParams, invoiceExtra)
	if err != nil {
		return fmt.Errorf("Stripe finalized invoice history: %w", err)
	}
	attacher := &stripeBillAttacher{
		snap:              snap,
		reader:            &HTTPStripeLivenessProber{SecretKey: f.SecretKey, HTTPClient: f.client()},
		subByID:           subByID,
		txnIdxByChargeID:  txnIdxByChargeID,
		chargeIdx:         chargeIdx,
		seenInvoices:      make(map[string]bool, len(invoices)),
		unreadableByInv:   map[string]int{},
		unreadableCharges: map[string]bool{},
	}

	for _, raw := range invoices {
		invID, subID, status, err := stripeInvoiceHeader(raw)
		if err != nil {
			attacher.recordUnreadable(stripeID(raw), "", extractRawInvoiceChargeIDs(raw, chargeIdx), err)
			continue
		}
		if status == "draft" {
			continue
		}
		if params.SubscriptionID != "" && subID != params.SubscriptionID {
			return fmt.Errorf("Stripe finalized invoice history: Stripe invoice belongs to a different subscription")
		}
		if _, ok := subByID[subID]; !ok {
			continue
		}
		if invID != "" {
			if attacher.seenInvoices[invID] {
				continue
			}
			attacher.seenInvoices[invID] = true
		}
		if err := attacher.hydrateAndAttachBill(ctx, raw, invID, subID); err != nil {
			return err
		}
	}

	// Check each subscription's already-expanded latest_invoice for
	// long-retry, dunning, or off-stripe settlements whose invoice was
	// created before the bulk invoice window.
	for subID, rawInv := range subLatestInvoice {
		invID, invSubID, status, created, finalizedAt, paidAt, err := stripeInvoiceActivity(rawInv)
		if err != nil {
			attacher.recordUnreadable(stripeID(rawInv), subID, extractRawInvoiceChargeIDs(rawInv, chargeIdx), err)
			continue
		}
		if invID == "" || status == "draft" || attacher.seenInvoices[invID] {
			continue
		}
		if invSubID != "" && invSubID != subID {
			continue
		}
		if params.SubscriptionID == "" && !params.Since.IsZero() &&
			!stripeInvoiceActivityInWindow(created, finalizedAt, paidAt, params.Since, params.Until) {
			continue
		}
		attacher.seenInvoices[invID] = true
		if err := attacher.hydrateAndAttachBill(ctx, rawInv, invID, subID); err != nil {
			return err
		}
	}

	// Close any remaining long-retry / dunning gap: if a succeeded charge
	// for a subscription customer still lacks ProviderBill, resolve its
	// invoice once via /v1/invoice_payments -> ReadBill.
	for i := chargeTxnStart; i < chargeTxnEnd; i++ {
		txn := snap.Transactions[i]
		if txn.Type != reconcile.TransactionTypeSale || !txn.Success || txn.ProviderBill != nil {
			continue
		}
		vc, ok := chargeIdx.byChargeID[txn.TransactionID]
		if !ok || vc.Customer == "" || !subCustomers[vc.Customer] || attacher.unreadableCharges[vc.ID] {
			continue
		}
		invID, err := attacher.reader.findInvoiceIDForPayment(ctx, vc.ID, vc.PaymentIntentID)
		if err != nil {
			if isStripeBillFatalError(ctx, err) {
				return fmt.Errorf("Stripe finalized invoice history: %w", err)
			}
			attacher.recordUnreadable("", "", []string{vc.ID}, err)
			continue
		}
		if invID == "" {
			continue
		}
		if idx, bad := attacher.unreadableByInv[invID]; bad {
			attacher.addUnreadableCharges(&snap.UnreadableBills[idx], []string{vc.ID})
			continue
		}
		if attacher.seenInvoices[invID] {
			continue
		}
		attacher.seenInvoices[invID] = true
		bill, err := attacher.reader.readBillWithCharges(ctx, invID, chargeIdx)
		if err != nil {
			if isStripeBillFatalError(ctx, err) {
				return fmt.Errorf("Stripe finalized invoice history: %w", err)
			}
			attacher.recordUnreadable(invID, "", []string{vc.ID}, err)
			continue
		}
		if params.SubscriptionID != "" && bill.SubscriptionID != params.SubscriptionID {
			continue
		}
		attacher.attachBill(bill, []string{vc.ID})
	}
	return nil
}

// isStripeBillFatalError reports errors that affect the whole PSP read
// (canceled context, transient Stripe outage, network drop, or revoked API
// key) rather than a single permanently unreadable invoice.
func isStripeBillFatalError(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	var transportErr *billTransportError
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, retry.ErrUnavailable) ||
		errors.Is(err, rails.ErrKeyRefused) ||
		errors.Is(err, stripeapi.ErrKeyRefused) ||
		errors.As(err, &transportErr)
}

func extractRawInvoiceChargeIDs(raw json.RawMessage, chargeIdx *stripeChargeIndex) []string {
	var env struct {
		Charge        json.RawMessage `json:"charge"`
		PaymentIntent json.RawMessage `json:"payment_intent"`
		Payments      *struct {
			Data []struct {
				Payment struct {
					Charge json.RawMessage `json:"charge"`
					Intent json.RawMessage `json:"payment_intent"`
				} `json:"payment"`
			} `json:"data"`
		} `json:"payments"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	addIntent := func(piID string) {
		if chargeIdx == nil || piID == "" {
			return
		}
		for _, c := range chargeIdx.byPaymentIntentID[piID] {
			add(c.ID)
		}
	}
	add(stripeObjectID(env.Charge))
	addIntent(stripeObjectID(env.PaymentIntent))
	if env.Payments != nil {
		for _, p := range env.Payments.Data {
			add(stripeObjectID(p.Payment.Charge))
			addIntent(stripeObjectID(p.Payment.Intent))
		}
	}
	return out
}

func extractBillChargeIDs(bill StripeBill) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range bill.Payments {
		id := strings.TrimSpace(p.ChargeID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func stripeInvoiceHeader(raw json.RawMessage) (invoiceID, subscriptionID, status string, err error) {
	var head struct {
		ID           string          `json:"id"`
		Status       string          `json:"status"`
		Subscription json.RawMessage `json:"subscription"`
		Parent       struct {
			SubscriptionDetails struct {
				Subscription json.RawMessage `json:"subscription"`
			} `json:"subscription_details"`
		} `json:"parent"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return "", "", "", fmt.Errorf("decode Stripe invoice list entry: %w", err)
	}
	subID := stripeObjectID(head.Parent.SubscriptionDetails.Subscription)
	if subID == "" {
		subID = stripeObjectID(head.Subscription)
	}
	return strings.TrimSpace(head.ID), subID, head.Status, nil
}

func stripeInvoiceActivity(raw json.RawMessage) (invoiceID, subscriptionID, status string, created, finalizedAt, paidAt time.Time, err error) {
	var head struct {
		ID           string          `json:"id"`
		Status       string          `json:"status"`
		Created      int64           `json:"created"`
		Subscription json.RawMessage `json:"subscription"`
		Parent       struct {
			SubscriptionDetails struct {
				Subscription json.RawMessage `json:"subscription"`
			} `json:"subscription_details"`
		} `json:"parent"`
		Transitions struct {
			FinalizedAt int64 `json:"finalized_at"`
			PaidAt      int64 `json:"paid_at"`
		} `json:"status_transitions"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return "", "", "", time.Time{}, time.Time{}, time.Time{}, err
	}
	subID := stripeObjectID(head.Parent.SubscriptionDetails.Subscription)
	if subID == "" {
		subID = stripeObjectID(head.Subscription)
	}
	return strings.TrimSpace(head.ID), subID, head.Status,
		stripeBillTime(head.Created), stripeBillTime(head.Transitions.FinalizedAt), stripeBillTime(head.Transitions.PaidAt), nil
}

func stripeInvoiceActivityInWindow(created, finalizedAt, paidAt, since, until time.Time) bool {
	inRange := func(t time.Time) bool {
		if t.IsZero() {
			return false
		}
		if !since.IsZero() && t.Before(since) {
			return false
		}
		if !until.IsZero() && t.After(until) {
			return false
		}
		return true
	}
	return inRange(paidAt) || inRange(finalizedAt) || inRange(created)
}

// fetchReversals reads the window's refunds and disputes, and the charge each
// names so the diff checks it against its PaymentIntent as a full read does.
// It reads no roster, vault or bills and claims no coverage.
func (f *Fetcher) fetchReversals(ctx context.Context, params reconcile.FetchParams, snap *reconcile.RemoteSnapshot) (*reconcile.RemoteSnapshot, error) {
	snap.Capabilities.Subscriptions, snap.Capabilities.Vault = false, false
	refunds, err := f.listRaw(ctx, "/v1/refunds", reconcile.FetchParams{Since: params.Since, Until: params.Until}, nil)
	if err != nil {
		return nil, fmt.Errorf("stripe refunds: %w", err)
	}
	for _, obj := range refunds {
		snap.Transactions = append(snap.Transactions, normalizeStripeRefund(obj))
	}
	cases, err := f.listRaw(ctx, "/v1/disputes", reconcile.FetchParams{Since: params.Since, Until: params.Until}, nil)
	if err != nil {
		return nil, fmt.Errorf("stripe disputes: %w", err)
	}
	for _, obj := range cases {
		snap.Disputes = append(snap.Disputes, obj)
		if txn, ok := normalizeStripeDispute(obj); ok {
			snap.Transactions = append(snap.Transactions, txn)
		}
	}
	read := map[string]bool{}
	for _, t := range snap.Transactions {
		charge := reconcile.DecodeBreadcrumbs(t.Raw).Charge
		if charge == "" || read[charge] {
			continue
		}
		read[charge] = true
		body, err := f.get(ctx, "/v1/charges/"+url.PathEscape(charge))
		if err != nil {
			return nil, fmt.Errorf("stripe charge %s: %w", charge, err)
		}
		snap.Transactions = append(snap.Transactions, normalizeStripeCharge(body))
	}
	return snap, nil
}

func (f *Fetcher) client() *http.Client {
	if f.HTTPClient != nil {
		return f.HTTPClient
	}
	return stripeapi.ReadOnlyClient(30 * time.Second)
}

func (f *Fetcher) pageLimit() int {
	if f.PageLimit > 0 && f.PageLimit <= 100 {
		return f.PageLimit
	}
	return 100
}

// stripeListEnvelope is the generic Stripe list page shape; items are kept
// raw so each normalizer extracts its own fields and the full object is
// preserved for forensics.
type stripeListEnvelope struct {
	HasMore bool              `json:"has_more"`
	Data    []json.RawMessage `json:"data"`
}

// stripeID pulls the "id" out of a raw Stripe object for cursoring.
func stripeID(obj json.RawMessage) string {
	var v struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(obj, &v)
	return v.ID
}

func (f *Fetcher) listResponseLimit() int64 {
	if f.maxListResponseBytes > 0 {
		return f.maxListResponseBytes
	}
	return stripeapi.MaxListResponseBytes
}

// listRaw cursor-paginates a Stripe list endpoint, applying created[gte/lte]
// from Since/Until and a customer filter when set. extra adds endpoint-
// specific query params. If a list page exceeds MaxListResponseBytes, it halves
// the page limit and retries cleanly down to limit=1.
func (f *Fetcher) listRaw(ctx context.Context, path string, params reconcile.FetchParams, extra url.Values) ([]json.RawMessage, error) {
	var (
		all           []json.RawMessage
		startingAfter string
	)
	limit := f.pageLimit()
	for {
		values := url.Values{}
		for k, vs := range extra {
			for _, v := range vs {
				values.Add(k, v)
			}
		}
		values.Set("limit", strconv.Itoa(limit))
		if !params.Since.IsZero() {
			values.Set("created[gte]", strconv.FormatInt(params.Since.Unix(), 10))
		}
		if !params.Until.IsZero() {
			values.Set("created[lte]", strconv.FormatInt(params.Until.Unix(), 10))
		}
		if params.CustomerID != "" {
			values.Set("customer", params.CustomerID)
		}
		if startingAfter != "" {
			values.Set("starting_after", startingAfter)
		}

		body, _, err := f.getStatusWithLimit(ctx, path+"?"+values.Encode(), f.listResponseLimit())
		if err != nil {
			if errors.Is(err, stripeapi.ErrResponseTooLarge) && limit > 1 {
				limit = max(1, limit/2)
				continue
			}
			return nil, err
		}
		var page stripeListEnvelope
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("parse %s page: %w", path, err)
		}
		all = append(all, page.Data...)
		if !page.HasMore || len(page.Data) == 0 {
			break
		}
		startingAfter = stripeID(page.Data[len(page.Data)-1])
		if startingAfter == "" {
			return nil, fmt.Errorf("stripe %s page has has_more=true but last object has no id", path)
		}
	}
	return all, nil
}

// listSubscriptions pages /v1/subscriptions?status=all with the price, default
// payment method and latest invoice expanded; a SubscriptionID filter is a
// single GET. The roster is point-in-time state, so it takes no created window.
func (f *Fetcher) listSubscriptions(ctx context.Context, params reconcile.FetchParams) ([]json.RawMessage, error) {
	if params.SubscriptionID != "" {
		body, err := f.get(ctx, "/v1/subscriptions/"+url.PathEscape(params.SubscriptionID)+"?expand[]=default_payment_method&expand[]=latest_invoice")
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{body}, nil
	}

	extra := url.Values{}
	extra.Set("status", "all")
	extra.Add("expand[]", "data.default_payment_method")
	extra.Add("expand[]", "data.latest_invoice")
	// No created window for the roster: pass only the customer filter.
	return f.listRaw(ctx, "/v1/subscriptions", reconcile.FetchParams{CustomerID: params.CustomerID}, extra)
}

func (f *Fetcher) get(ctx context.Context, pathAndQuery string) ([]byte, error) {
	body, _, err := f.getStatus(ctx, pathAndQuery)
	return body, err
}

// StripeGet reads one object by its path (/v1/prices/price_…); found is
// false only when Stripe answers that the object is missing (404
// resource_missing). Any other 404 is an error, not evidence of deletion.
func (f *Fetcher) StripeGet(ctx context.Context, path string) (json.RawMessage, bool, error) {
	body, _, err := f.getStatus(ctx, path)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound && apiErr.Code == "resource_missing" {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return body, true, nil
}

// ReadDisputeByID reads one Stripe dispute (/v1/disputes/{id}) or early fraud
// warning (/v1/radar/early_fraud_warnings/{id}). found is false only when
// Stripe answers 404 resource_missing.
func (f *Fetcher) ReadDisputeByID(ctx context.Context, kind billing.DisputeKind, providerRef string) (json.RawMessage, bool, error) {
	ref := strings.TrimSpace(providerRef)
	if ref == "" {
		return nil, false, nil
	}
	path := "/v1/disputes/" + url.PathEscape(ref)
	if kind == billing.DisputeFraudWarning {
		path = "/v1/radar/early_fraud_warnings/" + url.PathEscape(ref)
	}
	return f.StripeGet(stripeapi.Bulk(ctx), path)
}

func (f *Fetcher) getStatus(ctx context.Context, pathAndQuery string) ([]byte, int, error) {
	return f.getStatusWithLimit(ctx, pathAndQuery, stripeapi.MaxResponseBytes)
}

func (f *Fetcher) getStatusWithLimit(ctx context.Context, pathAndQuery string, maxBytes int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stripeapi.APIBase+pathAndQuery, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+f.SecretKey)

	resp, err := f.client().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := stripeapi.ReadBody(resp.Body, maxBytes)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &envelope)
		return nil, resp.StatusCode, &APIError{Status: resp.StatusCode, Code: envelope.Error.Code, Message: envelope.Error.Message}
	}
	return body, resp.StatusCode, nil
}

// APIError is a Stripe refusal: its status and error code.
type APIError struct {
	Status        int
	Code, Message string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("stripe API error (%d): %s", e.Status, e.Message)
	}
	return fmt.Sprintf("stripe API error (%d)", e.Status)
}

// Is makes a busy, timed-out, or failing Stripe (408, 429, 5xx)
// retry.ErrUnavailable and an auth/permission refusal (401, 403)
// stripeapi.ErrKeyRefused.
func (e *APIError) Is(target error) bool {
	if target == retry.ErrUnavailable {
		return e.Status == http.StatusRequestTimeout || retry.IsTransientStatus(e.Status)
	}
	if target == stripeapi.ErrKeyRefused {
		return e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
	}
	return false
}

type stripeSubscriptionJSON struct {
	ID                string `json:"id"`
	Status            string `json:"status"`
	Customer          string `json:"customer"`
	CancelAtPeriodEnd bool   `json:"cancel_at_period_end"`
	Currency          string `json:"currency"`
	Items             struct {
		Data []struct {
			CurrentPeriodStart int64 `json:"current_period_start"`
			CurrentPeriodEnd   int64 `json:"current_period_end"`
			Price              struct {
				ID         string `json:"id"`
				UnitAmount int64  `json:"unit_amount"`
				Currency   string `json:"currency"`
			} `json:"price"`
		} `json:"data"`
	} `json:"items"`
	DefaultPaymentMethod json.RawMessage   `json:"default_payment_method"`
	LatestInvoice        json.RawMessage   `json:"latest_invoice"`
	Created              int64             `json:"created"`
	StartDate            int64             `json:"start_date"`
	Metadata             map[string]string `json:"metadata"`
	CanceledAt           int64             `json:"canceled_at"`
	CancellationDetails  struct {
		Reason string `json:"reason"`
	} `json:"cancellation_details"`
}

type stripePaymentMethodJSON struct {
	ID   string `json:"id"`
	Card struct {
		Last4    string `json:"last4"`
		ExpMonth int    `json:"exp_month"`
		ExpYear  int    `json:"exp_year"`
	} `json:"card"`
}

// stripeInvoiceRetryExhausted reports an expanded latest invoice that is open
// with no further payment attempt scheduled: Stripe has stopped retrying. An
// unexpanded (string) invoice proves nothing.
func stripeInvoiceRetryExhausted(raw json.RawMessage) bool {
	var inv struct {
		ID                 string `json:"id"`
		Status             string `json:"status"`
		NextPaymentAttempt int64  `json:"next_payment_attempt"`
	}
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &inv) != nil || inv.ID == "" {
		return false
	}
	return inv.Status == "open" && inv.NextPaymentAttempt == 0
}

func normalizeStripeSubscription(obj json.RawMessage) (reconcile.RemoteSubscription, *reconcile.RemotePaymentMethod) {
	var s stripeSubscriptionJSON
	_ = json.Unmarshal(obj, &s)

	sub := reconcile.RemoteSubscription{
		RailSubscriptionID: s.ID,
		Status:             StripeRemoteStatus(s.Status, stripeInvoiceRetryExhausted(s.LatestInvoice)),
		RawStatus:          s.Status,
		Paused:             s.Status == "paused",
		CustomerID:         s.Customer,
		Currency:           strings.ToUpper(s.Currency),
		BookID:             strings.TrimSpace(s.Metadata[booktag.StripeKey]),
		Raw:                obj,
	}
	if s.Created > 0 {
		sub.CreatedAt = time.Unix(s.Created, 0).UTC()
	}
	if s.StartDate > 0 {
		at := time.Unix(s.StartDate, 0).UTC()
		sub.StartedAt = &at
	}
	// Only a subscription Stripe ended states a cancel: an unpaid or paused
	// one, or one with a cancel scheduled, carries canceled_at while it lives.
	if s.Status == "canceled" || s.Status == "incomplete_expired" {
		if s.CanceledAt > 0 {
			at := time.Unix(s.CanceledAt, 0).UTC()
			sub.CanceledAt = &at
		}
		sub.EndReason = StripeEndReason(s.CancellationDetails.Reason)
	}
	var periodStart, periodEnd int64
	sub.Items = len(s.Items.Data)
	if len(s.Items.Data) > 0 {
		item := s.Items.Data[0]
		sub.PlanID = item.Price.ID
		sub.AmountCents = item.Price.UnitAmount
		if sub.Currency == "" {
			sub.Currency = strings.ToUpper(item.Price.Currency)
		}
		periodStart = item.CurrentPeriodStart
		periodEnd = item.CurrentPeriodEnd
	}
	if periodStart > 0 {
		t := time.Unix(periodStart, 0).UTC()
		sub.LastBilledAt = &t
	}
	if periodEnd > 0 {
		t := time.Unix(periodEnd, 0).UTC()
		sub.NextBillingAt = &t
	}

	var vault *reconcile.RemotePaymentMethod
	if len(s.DefaultPaymentMethod) > 0 && string(s.DefaultPaymentMethod) != "null" {
		var pm stripePaymentMethodJSON
		if err := json.Unmarshal(s.DefaultPaymentMethod, &pm); err == nil && pm.ID != "" {
			entry := reconcile.RemotePaymentMethod{
				RailCustomerRef: s.Customer,
				CardLast4:       pm.Card.Last4,
				Raw:             s.DefaultPaymentMethod,
			}
			if pm.Card.ExpMonth > 0 && pm.Card.ExpYear > 0 {
				entry.CardExpiry = fmt.Sprintf("%02d%02d", pm.Card.ExpMonth, pm.Card.ExpYear%100)
			}
			vault = &entry
		}
	}
	return sub, vault
}

func normalizeStripeCharge(obj json.RawMessage) reconcile.RemoteTransaction {
	var c struct {
		ID             string            `json:"id"`
		Amount         int64             `json:"amount"`
		Currency       string            `json:"currency"`
		Created        int64             `json:"created"`
		Paid           bool              `json:"paid"`
		Status         string            `json:"status"` // succeeded | pending | failed
		Captured       bool              `json:"captured"`
		FailureCode    string            `json:"failure_code"`
		FailureMessage string            `json:"failure_message"`
		Metadata       map[string]string `json:"metadata"`
	}
	_ = json.Unmarshal(obj, &c)

	txn := reconcile.RemoteTransaction{
		TransactionID: c.ID,
		Type:          reconcile.TransactionTypeSale,
		Success:       c.Status == "succeeded",
		AmountCents:   c.Amount,
		Currency:      strings.ToUpper(c.Currency),
		BookID:        strings.TrimSpace(c.Metadata[booktag.StripeKey]),
		Raw:           obj,
	}
	if c.Created > 0 {
		txn.OccurredAt = time.Unix(c.Created, 0).UTC()
	}
	if c.Status == "failed" {
		txn.Type = reconcile.TransactionTypeDecline
		txn.DeclineReason = strings.TrimSpace(strings.TrimSpace(c.FailureCode + " " + c.FailureMessage))
		txn.DeclineCode = strings.TrimSpace(c.FailureCode)
	} else if c.Status == "succeeded" && !c.Captured {
		txn.Type = reconcile.TransactionTypeAuth
	}
	return txn
}

func normalizeStripeRefund(obj json.RawMessage) reconcile.RemoteTransaction {
	var r struct {
		ID       string            `json:"id"`
		Amount   int64             `json:"amount"`
		Currency string            `json:"currency"`
		Created  int64             `json:"created"`
		Status   string            `json:"status"` // succeeded | pending | failed | canceled
		Metadata map[string]string `json:"metadata"`
	}
	_ = json.Unmarshal(obj, &r)

	txn := reconcile.RemoteTransaction{
		TransactionID: r.ID,
		Type:          reconcile.TransactionTypeRefund,
		Success:       r.Status == "succeeded",
		AmountCents:   r.Amount,
		Currency:      strings.ToUpper(r.Currency),
		BookID:        strings.TrimSpace(r.Metadata[booktag.StripeKey]),
		Raw:           obj,
	}
	if r.Created > 0 {
		txn.OccurredAt = time.Unix(r.Created, 0).UTC()
	}
	return txn
}

// Chargeback is the proved withdrawal reported on a Stripe dispute.
func Chargeback(obj json.RawMessage) (reconcile.RemoteTransaction, bool) {
	return normalizeStripeDispute(obj)
}

func normalizeStripeDispute(obj json.RawMessage) (reconcile.RemoteTransaction, bool) {
	var d disputes.StripeDispute
	if json.Unmarshal(obj, &d) != nil || d.Kind() != billing.DisputeChargeback {
		return reconcile.RemoteTransaction{}, false
	}
	for _, movement := range d.BalanceTransactions {
		if movement.Category != "dispute" || movement.Amount >= 0 || movement.Amount == math.MinInt64 ||
			movement.ID == "" || movement.Created <= 0 || movement.Currency == "" {
			continue
		}
		return reconcile.RemoteTransaction{
			TransactionID: movement.ID, OriginalTransactionID: d.Charge,
			Type: reconcile.TransactionTypeChargeback, Success: true,
			AmountCents: -movement.Amount, Currency: strings.ToUpper(movement.Currency),
			OccurredAt: time.Unix(movement.Created, 0).UTC(), Raw: obj,
		}, true
	}
	return reconcile.RemoteTransaction{}, false
}

// StripeRoster reads the account's subscriptions in every status, each
// normalized beside its raw object.
func (f *Fetcher) StripeRoster(ctx context.Context) ([]reconcile.RemoteSubscription, []json.RawMessage, error) {
	raws, err := f.listSubscriptions(ctx, reconcile.FetchParams{})
	if err != nil {
		return nil, nil, err
	}
	subs := make([]reconcile.RemoteSubscription, 0, len(raws))
	for _, raw := range raws {
		sub, _ := normalizeStripeSubscription(raw)
		subs = append(subs, sub)
	}
	return subs, raws, nil
}

// StripeList pages one Stripe list endpoint: objects created in [since,
// until] (zero bounds read everything), for one customer when set.
func (f *Fetcher) StripeList(ctx context.Context, path string, since, until time.Time, customer string, extra url.Values) ([]json.RawMessage, error) {
	return f.listRaw(ctx, path, reconcile.FetchParams{Since: since, Until: until, CustomerID: customer}, extra)
}

// Charges normalizes charges and refunds as the pull reads them.
func Charges(charges, refunds []json.RawMessage) []reconcile.RemoteTransaction {
	out := make([]reconcile.RemoteTransaction, 0, len(charges)+len(refunds))
	for _, c := range charges {
		out = append(out, normalizeStripeCharge(c))
	}
	for _, r := range refunds {
		out = append(out, normalizeStripeRefund(r))
	}
	return out
}

// Bills is the fetcher's invoice reader.
func (f *Fetcher) Bills() *HTTPStripeLivenessProber {
	return &HTTPStripeLivenessProber{SecretKey: f.SecretKey, HTTPClient: f.client()}
}

// OperationOf reads the metadata of a Stripe charge's PaymentIntent, which
// every PaymentIntent OpenRails creates carries.
func (f *Fetcher) OperationOf(ctx context.Context, t *reconcile.RemoteTransaction) (uuid.UUID, error) {
	pi := reconcile.DecodeBreadcrumbs(t.Raw).PaymentIntent
	if pi == "" {
		return uuid.Nil, nil
	}
	body, err := f.get(ctx, "/v1/payment_intents/"+url.PathEscape(pi))
	if err != nil {
		return uuid.Nil, err
	}
	var intent struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(body, &intent); err != nil {
		return uuid.Nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(intent.Metadata[StripeOperationMetadata]))
	if err != nil {
		return uuid.Nil, nil
	}
	return id, nil
}
