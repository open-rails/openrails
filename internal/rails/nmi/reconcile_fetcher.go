package nmi

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"encoding/json"
	"github.com/google/uuid"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Fetcher pulls NMI state: GET /v5/subscriptions (live recurring
// schedules), query.php report_type=transaction (date-ranged, declines
// included) and GET /v5/customers (stored payment methods).
//
// Quirks:
//   - NMI deletes canceled subscriptions (v5 GET answers 404), so every listed
//     one is live; status is inferred from next_billing_date (today or later
//     active, past past_due, unparseable unknown) and RawStatus stays empty.
//   - v5 subscriptions carry no email/name: identity joins from the vault by
//     customer_vault_id, so the vault pull runs first.
//   - Transactions carry no subscription_id; rebills inherit the schedule's
//     order_id/ponumber (a local identifier set at signup), kept in Raw.
//   - Declines are action_type=sale with success=0; response_text is the reason.
//   - Neither API exposes chargebacks (Chargebacks=false).
type Fetcher struct {
	Client *nmiint.NMIClient
}

// NewFetcher builds a fetcher over an existing NMI client (query API only).
func NewFetcher(client *nmiint.NMIClient) *Fetcher {
	return &Fetcher{Client: client}
}

func (f *Fetcher) Name() string { return string(reconcile.ProviderNMI) }

func (f *Fetcher) Capabilities() reconcile.Capabilities {
	return reconcile.Capabilities{
		Subscriptions: true,
		Transactions:  true,
		Refunds:       true,
		Chargebacks:   false,
		Vault:         true,
	}
}

// nmiV5PageLimit is the per_page for v5 cursor pagination.
const nmiV5PageLimit = 100

func (f *Fetcher) Fetch(ctx context.Context, params reconcile.FetchParams) (*reconcile.RemoteSnapshot, error) {
	now := reconcile.FetchObservedAt(params)
	snap := &reconcile.RemoteSnapshot{
		Provider:     reconcile.ProviderNMI,
		FetchedAt:    now,
		Capabilities: f.Capabilities(),
	}

	// Vault first: the subscription mapping joins email/name from it.
	vault, identity, err := f.fetchPaymentMethods(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("nmi customer roster: %w", err)
	}
	snap.PaymentMethods = vault

	subs, err := f.fetchSubscriptions(ctx, params, identity, now)
	if err != nil {
		return nil, fmt.Errorf("nmi subscription roster: %w", err)
	}
	snap.Subscriptions = subs
	// "Exhaustive" is an absence proof: it authorizes canceling every local
	// subscription missing from this list. An empty GET /v5/subscriptions is
	// indistinguishable from an empty gateway (misdeclared account_id,
	// credential rotated onto a sibling account, incident), so a roster proves
	// absence only when it returned rows.
	if params.SubscriptionID == "" && len(subs) > 0 {
		snap.Coverage.SubscriptionsExhaustive = true
	}

	txns, err := f.fetchTransactions(ctx, params, nmiint.QueryFilter{})
	if err != nil {
		return nil, fmt.Errorf("nmi transaction query: %w", err)
	}
	snap.Transactions = txns
	// Exhaustive for the window when its read has no end (fetchTransactions);
	// a chain link lists what changed in it.
	snap.Coverage.TransactionsExhaustive = params.Chain != reconcile.ChainLink
	snap.Coverage.TransactionsPaginatedComplete = true
	snap.Coverage.TransactionWindowSince = reconcile.TimePtrIfSet(params.Since)
	snap.Coverage.TransactionWindowUntil = reconcile.TimePtrIfSet(params.Until)

	return snap, nil
}

// nmiCustomerIdentity is the email/name joined onto subscriptions by vault id.
type nmiCustomerIdentity struct {
	Email    string
	Username string
	// Book is the billing book the vault carries.
	Book string
}

func (f *Fetcher) fetchSubscriptions(ctx context.Context, params reconcile.FetchParams, identity map[string]nmiCustomerIdentity, now time.Time) ([]reconcile.RemoteSubscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var subs []nmiint.V5Subscription
	if params.SubscriptionID != "" {
		sub, found, err := f.Client.GetSubscription(ctx, params.SubscriptionID)
		if err != nil {
			return nil, err
		}
		if found {
			subs = append(subs, sub)
		}
	} else {
		roster, err := readNMIRoster(ctx, f.Client)
		if err != nil {
			return nil, err
		}
		subs = roster
	}

	out := make([]reconcile.RemoteSubscription, 0, len(subs))
	for _, s := range subs {
		sub, err := RemoteSubscription(s, now)
		if err != nil {
			return nil, err
		}
		if who, ok := identity[sub.CustomerID]; ok {
			sub.Email = who.Email
			sub.Username = who.Username
			if sub.BookID == "" {
				sub.BookID = who.Book
			}
		}
		out = append(out, sub)
	}
	return out, nil
}

// readNMIRoster reads every page of GET /v5/subscriptions. Live-verified
// pagination contract: next_cursor is a string and empty pages mid-stream are
// legal; the read stops only on has_more=false. A page claiming more rows
// without a cursor, or repeating one, is refused: an incomplete roster must
// never pass for an exhaustive one.
func readNMIRoster(ctx context.Context, client *nmiint.NMIClient) ([]nmiint.V5Subscription, error) {
	var out []nmiint.V5Subscription
	cursor, seen := "", map[string]bool{}
	for {
		page, err := client.ListSubscriptionsPage(ctx, cursor, nmiV5PageLimit)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Subscriptions...)
		next := string(page.NextCursor)
		if !page.HasMore {
			return out, nil
		}
		if next == "" {
			return nil, fmt.Errorf("nmi subscription pagination omitted the next cursor")
		}
		if seen[next] {
			return nil, fmt.Errorf("nmi subscription pagination repeated cursor %s; refusing incomplete snapshot", next)
		}
		seen[next], cursor = true, next
	}
}

// reconcile.RemoteSubscription is one v5 subscription as a pull reads it at now.
// NMI states no status: one billing today or later is active, earlier past
// due, paused or undated unknown. Email and username join from its vault.
func RemoteSubscription(s nmiint.V5Subscription, now time.Time) (reconcile.RemoteSubscription, error) {
	if strings.TrimSpace(s.ID) == "" {
		return reconcile.RemoteSubscription{}, fmt.Errorf("nmi subscription roster row has no identity")
	}
	sub := reconcile.RemoteSubscription{
		RailSubscriptionID: strings.TrimSpace(s.ID),
		// NMI declares no per-subscription status (see fetcher doc);
		// RawStatus stays empty on purpose.
		Status:     reconcile.SubscriptionStatusUnknown,
		CustomerID: strings.TrimSpace(s.CustomerVaultID),
		Currency:   "", // the subscription resource does not echo currency
		Raw:        reconcile.RawJSON(map[string]any{"source": "nmi_recurring_v5", "subscription": s}),
	}
	sub.Paused = nmiFlag(s.PausedSubscription)
	sub.BookID = s.BookID()
	sub.CreatedAt = nmiDate(s.StartDate)
	if s.Plan != nil {
		sub.PlanID = strings.TrimSpace(s.Plan.ID)
		sub.IntervalDays, _ = strconv.Atoi(strings.TrimSpace(s.Plan.DayFrequency))
		sub.IntervalMonths, _ = strconv.Atoi(strings.TrimSpace(s.Plan.MonthFrequency))
	}
	sub.Amount = s.DeclaredAmount()
	if next, err := parseNMIV5Date(s.NextBillingDate); err == nil {
		sub.NextBillingAt = &next
		if next.Before(now.Truncate(24 * time.Hour)) {
			sub.Status = reconcile.SubscriptionStatusPastDue
		} else {
			sub.Status = reconcile.SubscriptionStatusActive
		}
	}
	if sub.Paused {
		// A paused schedule bills nothing and is not dead: neither live
		// nor terminal, so status comparison skips it and the drift check
		// reports it.
		sub.Status, sub.RawStatus = reconcile.SubscriptionStatusUnknown, "paused"
	}
	return sub, nil
}

// parseNMIV5Date accepts the date shapes v5 emits (ISO 8601 timestamp or bare
// date) and returns a UTC time.
func parseNMIV5Date(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("empty date")
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if ts, err := time.ParseInLocation(layout, trimmed, time.UTC); err == nil {
			return ts.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized v5 date %q", raw)
}

// fetchTransactions reads the charges, declines and refunds NMI dated in
// [Since, Until], and the voids made in it. NMI's start_date and end_date
// select a transaction by its last change, which a later action (settlement,
// refund, void) moves past any window: the read has no end and keeps, page by
// page, the actions dated inside the window. A chain link instead ends at
// Until and keeps every action; the chain's end keeps every action dated up
// to Until, whatever a link before it could not list (Chain). No condition or
// action_type is sent, so declines are included.
func (f *Fetcher) fetchTransactions(ctx context.Context, params reconcile.FetchParams, filter nmiint.QueryFilter) ([]reconcile.RemoteTransaction, error) {
	if !params.Since.IsZero() {
		filter.StartDate = params.Since.UTC().Format(nmiint.QueryTimeFormat)
	}
	if params.Chain == reconcile.ChainLink {
		filter.EndDate = params.Until.UTC().Add(-time.Second).Format(nmiint.QueryTimeFormat) // end_date is inclusive
		return f.readTransactions(ctx, filter, time.Time{}, nil)
	}
	since, until := params.Since.Truncate(time.Second), params.Until
	if params.Chain == reconcile.ChainEnd {
		since = time.Time{}
	}
	in := func(at time.Time) bool {
		return !at.IsZero() && (since.IsZero() || !at.Before(since)) && (until.IsZero() || !at.After(until))
	}
	return f.readTransactions(ctx, filter, reconcile.FetchObservedAt(params), func(t nmiint.QueryTransaction, txn reconcile.RemoteTransaction) bool {
		return in(txn.OccurredAt) || txn.Type == reconcile.TransactionTypeVoid && in(nmiVoidedAt(t))
	})
}

// nmiVoidedAt dates a voided transaction's void by its own action, or by the
// transaction's last action when the report shows only the canceled
// condition. A void record keeps its sale's date (normalizeNMITransaction).
func nmiVoidedAt(t nmiint.QueryTransaction) time.Time {
	var voided, last time.Time
	for _, action := range t.Actions {
		at, ok := action.At()
		if !ok {
			continue
		}
		if at.After(last) {
			last = at
		}
		if action.Is("void") && action.Succeeded() {
			voided = at
		}
	}
	if voided.IsZero() {
		return last
	}
	return voided
}

// readTransactions reads the transaction report filter selects
// (nmiint.PageTransactions, an open one through asOf and then its tail), each
// transaction's actions normalized, keeping those keep accepts (nil keeps
// every one) as each page arrives. A transaction read twice is kept once, as
// it was read last.
func (f *Fetcher) readTransactions(ctx context.Context, filter nmiint.QueryFilter, asOf time.Time, keep func(nmiint.QueryTransaction, reconcile.RemoteTransaction) bool) ([]reconcile.RemoteTransaction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var order []string
	byID := map[string][]reconcile.RemoteTransaction{}
	if err := f.Client.PageTransactions(ctx, filter, asOf, func(page []nmiint.QueryTransaction) error {
		for _, t := range page {
			if err := qualifyNMITransaction(t); err != nil {
				return err
			}
			id := strings.TrimSpace(t.TransactionID)
			if _, seen := byID[id]; !seen {
				order = append(order, id)
			}
			kept := []reconcile.RemoteTransaction{}
			for _, txn := range normalizeNMITransaction(t) {
				if keep == nil || keep(t, txn) {
					kept = append(kept, txn)
				}
			}
			byID[id] = kept
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var out []reconcile.RemoteTransaction
	for _, id := range order {
		out = append(out, byID[id]...)
	}
	return out, nil
}

// ChangedTransactions reads every action of the transactions NMI last
// changed in [since, until); a zero until reads through now, asOf being the
// read's start. Consecutive windows read through now list each transaction
// once, in the window of its last change, wherever its actions are dated.
func ChangedTransactions(ctx context.Context, client *nmiint.NMIClient, since, until, asOf time.Time) ([]reconcile.RemoteTransaction, error) {
	var filter nmiint.QueryFilter
	if !since.IsZero() {
		filter.StartDate = since.UTC().Format(nmiint.QueryTimeFormat)
	}
	if !until.IsZero() {
		filter.EndDate = until.UTC().Add(-time.Second).Format(nmiint.QueryTimeFormat) // end_date is inclusive
	}
	return NewFetcher(client).readTransactions(ctx, filter, asOf, nil)
}

// SubscriptionTransactions reads one subscription's transactions dated
// since since, normalized as the pull reads them.
func SubscriptionTransactions(ctx context.Context, client *nmiint.NMIClient, subscriptionID string, since time.Time) ([]reconcile.RemoteTransaction, error) {
	return NewFetcher(client).fetchTransactions(ctx, reconcile.FetchParams{Since: since}, nmiint.QueryFilter{SubscriptionID: subscriptionID})
}

// TransactionsByID reads transactions by id, nmiint.MaxQueryIDs per Query API
// request, each as its charge action (chargeAction). An id NMI does not
// report, or reports unreadably, is absent from the result.
func (f *Fetcher) TransactionsByID(ctx context.Context, ids []string) (map[string]reconcile.RemoteTransaction, error) {
	out := make(map[string]reconcile.RemoteTransaction, len(ids))
	for len(ids) > 0 {
		n := min(len(ids), nmiint.MaxQueryIDs)
		raw, err := f.Client.SearchTransactions(ctx, nmiint.QueryFilter{TransactionID: strings.Join(ids[:n], ",")})
		if err != nil {
			return nil, err
		}
		report, err := nmiint.ParseTransactionReport(raw)
		if err != nil {
			return nil, err
		}
		for _, t := range report.Transactions {
			if qualifyNMITransaction(t) != nil {
				continue
			}
			if charge := chargeAction(t); charge != nil {
				out[charge.TransactionID] = *charge
			}
		}
		ids = ids[n:]
	}
	return out, nil
}

// chargeAction is a transaction's charge: its sale, decline or void.
func chargeAction(t nmiint.QueryTransaction) *reconcile.RemoteTransaction {
	for _, c := range normalizeNMITransaction(t) {
		if c.Type == reconcile.TransactionTypeSale || c.Type == reconcile.TransactionTypeDecline || c.Type == reconcile.TransactionTypeVoid {
			return &c
		}
	}
	return nil
}

// An unreadable money fact cannot disappear while its window is marked read.
// Non-financial actions and additional fields retain their existing semantics.
func qualifyNMITransaction(t nmiint.QueryTransaction) error {
	if err := moneyutil.RequireFiatCurrency(t.Currency); err != nil {
		return err
	}
	if strings.TrimSpace(t.TransactionID) == "" {
		return fmt.Errorf("nmi transaction has no identity")
	}
	for _, action := range t.Actions {
		if _, relevant := normalizeNMIAction(strings.TrimSpace(strings.ToLower(action.ActionType))); !relevant {
			continue
		}
		if strings.TrimSpace(action.Success) != "0" && strings.TrimSpace(action.Success) != "1" {
			return fmt.Errorf("nmi transaction %s has unreadable outcome", t.TransactionID)
		}
		if _, err := moneyutil.DecimalToRailMinor(t.Currency, action.Amount); err != nil {
			return fmt.Errorf("nmi transaction %s has unreadable amount", t.TransactionID)
		}
		if _, ok := action.At(); !ok {
			return fmt.Errorf("nmi transaction %s has unreadable action time", t.TransactionID)
		}
		if strings.TrimSpace(t.Currency) == "" {
			return fmt.Errorf("nmi transaction %s has no currency", t.TransactionID)
		}
	}
	return nil
}

func normalizeNMITransaction(t nmiint.QueryTransaction) []reconcile.RemoteTransaction {
	// A reversed sale is neither a payment nor a decline. A void must still
	// be observed: a retained local allocation may need reconciliation. Keep
	// its original sale reference, amount and date, not an invented refund.
	reversed := t.Reversed()
	voided := strings.EqualFold(strings.TrimSpace(t.Condition), "canceled")
	for _, action := range t.Actions {
		voided = voided || action.Is("void") && action.Succeeded()
	}
	original := strings.TrimSpace(t.OriginalTransactionID)
	if original == "" {
		for _, action := range t.Actions {
			if action.Is("sale") && action.Succeeded() {
				original = strings.TrimSpace(t.TransactionID)
				break
			}
		}
	}
	voidRecorded := false
	var out []reconcile.RemoteTransaction
	for _, a := range t.Actions {
		txnType, ok := normalizeNMIAction(strings.TrimSpace(strings.ToLower(a.ActionType)))
		if ok && reversed && txnType == reconcile.TransactionTypeSale {
			amount, err := moneyutil.DecimalToRailMinor(t.Currency, a.Amount)
			if !voided || voidRecorded || !a.Succeeded() || err != nil || amount <= 0 {
				continue
			}
			txnType, voidRecorded = reconcile.TransactionTypeVoid, true
		}
		if !ok {
			// settle/check/void/etc. — settlement plumbing, not a
			// charge-level event the diff engine consumes.
			continue
		}
		success := a.Succeeded()
		if txnType == reconcile.TransactionTypeSale && !success {
			txnType = reconcile.TransactionTypeDecline
		}
		txn := reconcile.RemoteTransaction{
			TransactionID: strings.TrimSpace(t.TransactionID),
			// Most NMI reports omit schedule identity; preserve it when present
			// instead of weakening exact attribution into a vault match.
			SubscriptionID: strings.TrimSpace(t.SubscriptionID),
			BookID:         t.BookID(),
			OrderID:        strings.TrimSpace(t.OrderID),
			CustomerRef:    t.Vault(),
			Email:          strings.TrimSpace(t.Email),
			Type:           txnType,
			Success:        success,
			Currency:       strings.TrimSpace(t.Currency),
			Answer:         t.Evidence(a),
			Raw: reconcile.RawJSON(map[string]any{
				"source":            "nmi_transaction",
				"condition":         strings.TrimSpace(t.Condition),
				"order_id":          strings.TrimSpace(t.OrderID),
				"order_description": strings.TrimSpace(t.OrderDescription),
				"customerid":        strings.TrimSpace(t.CustomerID),
				"customer_vault_id": t.Vault(),
				"email":             strings.TrimSpace(t.Email),
				"action":            a,
				"actions":           t.Actions,
			}),
		}
		if txnType == reconcile.TransactionTypeRefund {
			txn.OriginalTransactionID = original
		}
		txn.SetAmount(a.Amount)
		if ts, ok := a.At(); ok {
			txn.OccurredAt = ts
		}
		if !success {
			txn.DeclineReason, txn.DeclineCode = txn.Answer.Text, txn.Answer.Code
		}
		out = append(out, txn)
	}
	return out
}
func normalizeNMIAction(actionType string) (reconcile.TransactionType, bool) {
	switch actionType {
	case "sale":
		return reconcile.TransactionTypeSale, true
	case "auth":
		return reconcile.TransactionTypeAuth, true
	case "refund", "credit":
		return reconcile.TransactionTypeRefund, true
	default:
		return "", false
	}
}

func (f *Fetcher) fetchPaymentMethods(ctx context.Context, params reconcile.FetchParams) ([]reconcile.RemotePaymentMethod, map[string]nmiCustomerIdentity, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var customers []nmiint.V5Customer
	if id := strings.TrimSpace(params.CustomerID); id != "" {
		customer, found, err := f.Client.GetCustomer(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		if found {
			customers = append(customers, customer)
		}
		return f.paymentMethodsFromCustomers(customers)
	}
	cursor := ""
	seenCursor := map[string]bool{}
	for {
		page, err := f.Client.ListCustomersPage(ctx, cursor, nmiV5PageLimit, params.CustomerID)
		if err != nil {
			return nil, nil, err
		}
		customers = append(customers, page.Customers...)
		next := string(page.NextCursor)
		if !page.HasMore {
			break
		}
		if next == "" {
			return nil, nil, fmt.Errorf("nmi customer pagination omitted the next cursor")
		}
		if seenCursor[next] {
			return nil, nil, fmt.Errorf("nmi customer pagination repeated cursor %s; refusing incomplete snapshot", next)
		}
		seenCursor[next] = true
		cursor = next
	}
	return f.paymentMethodsFromCustomers(customers)
}

// ConfirmPaymentMethods re-reads one vault (GET /v5/customers/{id}); an
// absent vault yields no cards.
func (f *Fetcher) ConfirmPaymentMethods(ctx context.Context, railCustomerRef string) ([]reconcile.RemotePaymentMethod, error) {
	customer, found, err := f.Client.GetCustomer(ctx, railCustomerRef)
	if err != nil || !found {
		return nil, err
	}
	out, _, err := f.paymentMethodsFromCustomers([]nmiint.V5Customer{customer})
	return out, err
}

func (f *Fetcher) paymentMethodsFromCustomers(customers []nmiint.V5Customer) ([]reconcile.RemotePaymentMethod, map[string]nmiCustomerIdentity, error) {
	out := make([]reconcile.RemotePaymentMethod, 0, len(customers))
	identity := make(map[string]nmiCustomerIdentity, len(customers))
	for _, c := range customers {
		cards, err := RemotePaymentMethods(c)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, cards...)
		if primary := c.PrimaryBilling(); primary != nil {
			identity[strings.TrimSpace(c.ID)] = nmiCustomerIdentity{
				Email:    strings.TrimSpace(primary.Email),
				Username: strings.TrimSpace(strings.TrimSpace(primary.FirstName) + " " + strings.TrimSpace(primary.LastName)),
				Book:     c.BookID(),
			}
		}
	}
	return out, identity, nil
}

// RemotePaymentMethods is one v5 customer vault as a pull reads it: one
// entry per card, primary first; a vault without cards is one bare entry.
func RemotePaymentMethods(c nmiint.V5Customer) ([]reconcile.RemotePaymentMethod, error) {
	if strings.TrimSpace(c.ID) == "" {
		return nil, fmt.Errorf("nmi customer roster row has no identity")
	}
	entry := reconcile.RemotePaymentMethod{
		RailCustomerRef: strings.TrimSpace(c.ID),
		Raw:             reconcile.RawJSON(map[string]any{"source": "nmi_customer_vault_v5", "customer": c}),
	}
	primary := c.PrimaryBilling()
	if primary == nil {
		return []reconcile.RemotePaymentMethod{entry}, nil
	}
	// A multi-card vault's other cards are compared on their own billing ids.
	billings := []*nmiint.V5CustomerBilling{primary}
	for i := range c.Billing {
		if &c.Billing[i] != primary {
			billings = append(billings, &c.Billing[i])
		}
	}
	out := make([]reconcile.RemotePaymentMethod, 0, len(billings))
	for _, billing := range billings {
		card := entry
		card.RailMethodRef = strings.TrimSpace(billing.ID)
		card.CardLast4 = cardLast4(billing.PaymentDetails.CardNumber)
		card.CardExpiry = strings.TrimSpace(billing.PaymentDetails.CardExp)
		card.Email = strings.TrimSpace(billing.Email)
		out = append(out, card)
	}
	return out, nil
}

// cardLast4 extracts the trailing four digits from a masked PAN such as
// "4xxxxxxxxxxx1111".
func cardLast4(masked string) string {
	masked = strings.TrimSpace(masked)
	if len(masked) < 4 {
		return ""
	}
	last4 := masked[len(masked)-4:]
	for _, r := range last4 {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return last4
}

// nmiFlag reads a v5 boolean NMI serializes as "0"/"1", a number or a bool.
func nmiFlag(v any) bool {
	text := strings.TrimSpace(fmt.Sprint(v))
	return text == "1" || strings.EqualFold(text, "true")
}

// nmiDate reads a v5 date (a day, or a full time); zero when it is neither.
func nmiDate(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// ConfirmRosterAbsence re-reads one schedule omitted from the recurring roster
// to distinguish a deletion tombstone from an unheld key.
func (f *Fetcher) ConfirmRosterAbsence(ctx context.Context, railSubscriptionID string) (found, deleted bool, err error) {
	if f.Client == nil {
		return true, false, nil
	}
	live, err := f.Client.GetRecurringLiveness(ctx, railSubscriptionID)
	if err != nil {
		return false, false, err
	}
	return live.Found, live.Deleted, nil
}

// OperationOf reads an NMI sale's order description, which an engine renewal
// sets to name its operation.
func (f *Fetcher) OperationOf(_ context.Context, t *reconcile.RemoteTransaction) (uuid.UUID, error) {
	var raw struct {
		OrderDescription string `json:"order_description"`
	}
	if json.Unmarshal(t.Raw, &raw) != nil {
		return uuid.Nil, nil
	}
	id, ok := subscriptions.ParseSubscriptionCollectionDescription(raw.OrderDescription)
	if !ok {
		return uuid.Nil, nil
	}
	return id, nil
}
