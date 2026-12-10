package nmi

import (
	"context"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/booktag"
	"github.com/open-rails/openrails/internal/decline"
)

// TransactionReport is the Query API's transaction report (query.php,
// report_type=transaction), the one shape every reader parses.
type TransactionReport struct {
	XMLName       xml.Name           `xml:"nm_response"`
	Transactions  []QueryTransaction `xml:"transaction"`
	ErrorResponse string             `xml:"error_response"`
}

// QueryTransaction is one transaction of the report: the card it used and
// every action taken on it.
type QueryTransaction struct {
	TransactionID         string `xml:"transaction_id"`
	OriginalTransactionID string `xml:"original_transaction_id"`
	// SubscriptionID is set only when NMI names the schedule; live accounts
	// usually do not.
	SubscriptionID   string `xml:"subscription_id"`
	OrderID          string `xml:"order_id"`
	OrderDescription string `xml:"order_description"`
	CustomerID       string `xml:"customerid"`
	CustomerVaultID  string `xml:"customer_vault_id"`
	Email            string `xml:"email"`
	// MerchantDefinedFields are the merchant-defined fields, by id.
	MerchantDefinedFields []MerchantDefinedField `xml:"merchant_defined_field"`
	Condition             string                 `xml:"condition"`
	Currency              string                 `xml:"currency"`
	// CCNumber is masked (first six and last four digits).
	CCNumber    string `xml:"cc_number"`
	CCBin       string `xml:"cc_bin"`
	CCType      string `xml:"cc_type"`
	AVSResponse string `xml:"avs_response"`
	CSCResponse string `xml:"csc_response"`
	// PartialPaymentBalance is what a partially approved sale left unpaid.
	PartialPaymentBalance string        `xml:"partial_payment_balance"`
	Actions               []QueryAction `xml:"action"`
}

// MerchantDefinedField is one merchant-defined field of a query report.
type MerchantDefinedField struct {
	ID    string `xml:"id,attr"`
	Value string `xml:",chardata"`
}

// BookID is the billing book the transaction carries, "" for none.
func (t QueryTransaction) BookID() string {
	for _, f := range t.MerchantDefinedFields {
		if strings.TrimSpace(f.ID) == booktag.NMIFieldID {
			return strings.TrimSpace(f.Value)
		}
	}
	return ""
}

// Vault is the customer vault the transaction charged: the report names it
// customerid (customer_vault_id on older reports).
func (t QueryTransaction) Vault() string {
	if v := strings.TrimSpace(t.CustomerVaultID); v != "" {
		return v
	}
	return strings.TrimSpace(t.CustomerID)
}

// RecurringScheduleID is the recurring schedule that made the transaction,
// "" for none. Live NMI transaction reports leave subscription_id empty on
// recurring engine charges and instead put the schedule id in
// original_transaction_id alongside a sale or auth action whose source is
// "recurring"; refunds and voids carry the refunded sale's transaction id in
// original_transaction_id and never match.
func (t QueryTransaction) RecurringScheduleID() string {
	if s := strings.TrimSpace(t.SubscriptionID); s != "" {
		return s
	}
	orig := strings.TrimSpace(t.OriginalTransactionID)
	if orig == "" {
		return ""
	}
	for _, a := range t.Actions {
		if (a.Is("sale") || a.Is("auth")) && strings.EqualFold(strings.TrimSpace(a.Source), "recurring") {
			return orig
		}
	}
	return ""
}

// QueryAction is one action on a transaction: a sale, validate, refund, void.
type QueryAction struct {
	Amount     string `xml:"amount"`
	ActionType string `xml:"action_type"`
	Date       string `xml:"date"`
	Success    string `xml:"success"`
	// Source is how the action was made: api, recurring, virtual_terminal...
	Source       string `xml:"source"`
	ResponseCode string `xml:"response_code"`
	ResponseText string `xml:"response_text"`
	// ProcessorResponseCode/Text are the issuer's raw answer.
	ProcessorResponseCode string `xml:"processor_response_code"`
	ProcessorResponseText string `xml:"processor_response_text"`
	NetworkTokenUsed      string `xml:"network_token_used"`
}

// ParseTransactionReport parses a transaction report; an error_response is
// an error.
func ParseTransactionReport(raw string) (TransactionReport, error) {
	var report TransactionReport
	if err := unmarshalNMIXML(raw, &report); err != nil {
		return report, fmt.Errorf("parse transaction query response: %w", err)
	}
	if msg := strings.TrimSpace(report.ErrorResponse); msg != "" {
		return report, queryError("transaction query", msg)
	}
	return report, nil
}

// PageTransactions reads every page of filter's transaction report, oldest
// first (result_order=standard), handing each to page as it arrives; a
// transaction may be handed twice. NMI selects by last change, which only
// moves later. A report with an end_date only loses transactions while it is
// read, and those after a lost one shift a place toward the first page: its
// pages are read last to first, the ones still to read below, so a
// transaction that stays is never skipped at a page boundary. One with no end
// is read so through asOf, the read's own start on NMI's clock, then the
// short tail after it first to last, which only gains transactions, each at
// its own place. UNCONFIRMED: NMI's guide orders a report "oldest to newest"
// without naming the date; for the tail, the transaction's own, which a
// change does not move, is assumed. A zero asOf reads all of an open report
// first to last.
func (c *NMIClient) PageTransactions(ctx context.Context, filter QueryFilter, asOf time.Time, page func([]QueryTransaction) error) error {
	if filter.EndDate == "" && !asOf.IsZero() {
		end := asOf.UTC().Truncate(time.Second)
		bounded, tail := filter, filter
		bounded.EndDate = end.Format(QueryTimeFormat)
		tail.StartDate = end.Add(time.Second).Format(QueryTimeFormat)
		if start, err := time.Parse(QueryTimeFormat, filter.StartDate); err != nil || !start.After(end) {
			if err := c.PageTransactions(ctx, bounded, time.Time{}, page); err != nil {
				return err
			}
		}
		return c.PageTransactions(ctx, tail, time.Time{}, page)
	}
	filter.ResultLimit, filter.ResultOrder = QueryPageLimit, "standard"
	// A forward read refuses a page NMI lists again at another number (a
	// page_number it ignored). The last-to-first pass does not: transactions
	// leaving the report shift pages toward the first, a page's first among
	// them, which it is read last to first to tolerate.
	firsts := map[string]int{}
	fetch := func(n int, forward bool) ([]QueryTransaction, error) {
		filter.PageNumber = n
		report, err := c.TransactionReport(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("nmi transactions, page %d: %w", n, err)
		}
		if forward && len(report.Transactions) > 0 {
			first := strings.TrimSpace(report.Transactions[0].TransactionID)
			if at, seen := firsts[first]; seen && at != n {
				return nil, fmt.Errorf("nmi transaction pagination repeated page starting at transaction_id=%s; refusing incomplete snapshot", first)
			}
			firsts[first] = n
		}
		return report.Transactions, nil
	}
	txns, err := fetch(0, true)
	if err != nil {
		return err
	}
	if len(txns) < QueryPageLimit || filter.EndDate == "" {
		for n := 1; ; n++ {
			if err := page(txns); err != nil || len(txns) < QueryPageLimit {
				return err
			}
			if txns, err = fetch(n, true); err != nil {
				return err
			}
		}
	}
	// Cache only the terminal partial page returned by lastPage (0 < len <
	// QueryPageLimit): it is the most recently fetched page, so every earlier
	// page n < last is read fresh afterwards, preserving
	// time(last) <= time(last-1) <= ... <= time(0) so shrinking windows never
	// skip a shifted transaction.
	lastPartialPage := -1
	var lastPartial []QueryTransaction
	last, err := lastPage(func(n int) (int, error) {
		txns, err := fetch(n, true)
		if err != nil {
			return 0, err
		}
		if len(txns) > 0 && len(txns) < QueryPageLimit {
			lastPartialPage = n
			lastPartial = txns
		}
		return len(txns), nil
	})
	if err != nil {
		return err
	}
	for n := last; n >= 0; n-- {
		var txns []QueryTransaction
		if n == lastPartialPage {
			txns, lastPartial = lastPartial, nil
		} else if txns, err = fetch(n, false); err != nil {
			return err
		}
		if err := page(txns); err != nil {
			return err
		}
	}
	return nil
}

// lastPage finds the last page holding a transaction, page 0 being full:
// doubling to a page that is not, then halving back to the last.
func lastPage(read func(int) (int, error)) (int, error) {
	full, probe := 0, 1
	for {
		got, err := read(probe)
		switch {
		case err != nil:
			return 0, err
		case got == QueryPageLimit:
			full, probe = probe, 2*probe
			continue
		case got > 0:
			return probe, nil
		}
		break
	}
	for empty := probe; empty-full > 1; {
		mid := full + (empty-full)/2
		got, err := read(mid)
		switch {
		case err != nil:
			return 0, err
		case got == 0:
			empty = mid
		case got < QueryPageLimit:
			return mid, nil
		default:
			full = mid
		}
	}
	return full, nil
}

// TransactionReport reads one page of the transaction report.
func (c *NMIClient) TransactionReport(ctx context.Context, filter QueryFilter) (TransactionReport, error) {
	if report, ok, err := c.batchOrderReport(ctx, filter); ok {
		return report, err
	}
	raw, err := c.SearchTransactions(ctx, filter)
	if err != nil {
		return TransactionReport{}, err
	}
	return ParseTransactionReport(raw)
}

// Is reports whether the action is of kind ("sale", "validate", ...).
func (a QueryAction) Is(kind string) bool {
	return strings.EqualFold(strings.TrimSpace(a.ActionType), kind)
}

// Succeeded reports an approved action.
func (a QueryAction) Succeeded() bool { return strings.TrimSpace(a.Success) == "1" }

// DefinitiveDecline distinguishes a completed refusal from errors, unreadable
// outcomes, and transactions the gateway can still execute.
func (a QueryAction) DefinitiveDecline(condition string) (int, bool) {
	if strings.TrimSpace(a.Success) != "0" {
		return 0, false
	}
	state := strings.ToLower(strings.TrimSpace(condition))
	code, err := strconv.Atoi(strings.TrimSpace(a.ResponseCode))
	return code, err == nil && (code >= 200 && code < 300 || a.Is("sale") && IsSaleRefusalCode(code) && !duplicateRefusal(code, a.ResponseText)) &&
		(state == "" || state == "failed" || state == "complete")
}

// At is the action's time; false when the report garbled it.
func (a QueryAction) At() (time.Time, bool) {
	at, err := time.ParseInLocation(QueryTimeFormat, strings.TrimSpace(a.Date), time.UTC)
	return at, err == nil
}

// Authorization is the action that asked the issuer: the sale, validate or
// auth.
func (t QueryTransaction) Authorization() (QueryAction, bool) {
	for _, a := range t.Actions {
		if a.Is("sale") || a.Is("validate") || a.Is("auth") {
			return a, true
		}
	}
	return QueryAction{}, false
}

// Reversed reports whether the transaction's approved sale was taken back.
func (t QueryTransaction) Reversed() bool {
	actions := make([]TransactionAction, 0, len(t.Actions))
	for _, a := range t.Actions {
		actions = append(actions, TransactionAction{Type: a.ActionType, Success: a.Success, Amount: a.Amount})
	}
	return SaleReversed(t.Condition, actions)
}

// Evidence is what the report says about one of the transaction's actions:
// the answer and the card.
func (t QueryTransaction) Evidence(a QueryAction) decline.Evidence {
	bin := strings.TrimSpace(t.CCBin)
	if bin == "" {
		bin = BINOf(t.CCNumber)
	}
	return decline.Evidence{
		Rail: "nmi", Code: strings.TrimSpace(a.ResponseCode), Text: strings.TrimSpace(a.ResponseText),
		AVS: strings.TrimSpace(t.AVSResponse), CVV: strings.TrimSpace(t.CSCResponse),
		IssuerCode: strings.TrimSpace(a.ProcessorResponseCode), IssuerText: strings.TrimSpace(a.ProcessorResponseText),
		CardBIN: bin, CardBrand: cardBrand(t.CCType, t.CCNumber), CardLast4: last4Of(t.CCNumber),
		NetworkToken: flagSet(a.NetworkTokenUsed),
	}
}

// TransactionsByID reads transactions by id, MaxQueryIDs a request. One NMI
// does not hold is absent.
func (c *NMIClient) TransactionsByID(ctx context.Context, ids []string) (map[string]QueryTransaction, error) {
	out := make(map[string]QueryTransaction, len(ids))
	for len(ids) > 0 {
		n := min(len(ids), MaxQueryIDs)
		list, err := idList(ids[:n])
		if err != nil {
			return nil, err
		}
		report, err := c.TransactionReport(ctx, QueryFilter{TransactionID: list})
		if err != nil {
			return nil, err
		}
		for _, t := range report.Transactions {
			out[strings.TrimSpace(t.TransactionID)] = t
		}
		ids = ids[n:]
	}
	return out, nil
}

// TransactionCard is the brand and last four of the card one transaction
// charged or tried, as the gateway's own report shows them.
func (c *NMIClient) TransactionCard(ctx context.Context, transactionID string) (brand, last4 string, err error) {
	report, err := c.scoped().TransactionReport(ctx, QueryFilter{TransactionID: transactionID})
	if err != nil {
		return "", "", err
	}
	if len(report.Transactions) != 1 || report.Transactions[0].TransactionID != transactionID {
		return "", "", fmt.Errorf("transaction %s lookup is not exact", transactionID)
	}
	txn := report.Transactions[0]
	return cardBrand(txn.CCType, txn.CCNumber), last4Of(txn.CCNumber), nil
}

// IssuerAnswer is what the Query API reports of one transaction that a
// Direct Post answer leaves out: the issuer's raw code and text, and the
// card's BIN, with the gateway's response text.
func (c *NMIClient) IssuerAnswer(ctx context.Context, transactionID string) (decline.Evidence, error) {
	report, err := c.scoped().TransactionReport(ctx, QueryFilter{TransactionID: transactionID})
	if err != nil {
		return decline.Evidence{}, err
	}
	if len(report.Transactions) != 1 || strings.TrimSpace(report.Transactions[0].TransactionID) != transactionID {
		return decline.Evidence{}, fmt.Errorf("transaction %s lookup is not exact", transactionID)
	}
	txn := report.Transactions[0]
	action, ok := txn.Authorization()
	if !ok {
		return decline.Evidence{}, fmt.Errorf("transaction %s has no authorization", transactionID)
	}
	e := txn.Evidence(action)
	return decline.Evidence{Text: e.Text, IssuerCode: e.IssuerCode, IssuerText: e.IssuerText, CardBIN: e.CardBIN}, nil
}

// BINOf is the leading six digits of a masked card number; empty when the
// mask hides them.
func BINOf(masked string) string {
	digits := ""
	for _, r := range strings.TrimSpace(masked) {
		if r < '0' || r > '9' {
			break
		}
		digits += string(r)
	}
	if len(digits) >= 6 {
		return digits[:6]
	}
	return ""
}

func last4Of(masked string) string {
	masked = strings.TrimSpace(masked)
	if len(masked) < 4 {
		return ""
	}
	tail := masked[len(masked)-4:]
	for _, r := range tail {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return tail
}

func cardBrand(ccType, masked string) string {
	switch brand := strings.ToLower(strings.TrimSpace(ccType)); brand {
	case "":
		return CardBrandFromMaskedPAN(masked)
	case "mc":
		return "mastercard"
	case "disc":
		return "discover"
	default:
		return brand
	}
}

func flagSet(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// RefundScope narrows ReadRefundTransactions to a single vault or order so
// checking one sale never scans every refund on the account.
type RefundScope struct {
	CustomerVaultID string
	OrderID         string
}

// ReadRefundTransactions lists successful refunds of the original sale since since.
// When scopes names a customer vault or order id, it runs that narrowed query
// first as a positive-hit fast path: if matching refunds are found, it returns
// immediately without scanning account-wide refunds. If the narrowed query
// finds none, it falls back to the unfiltered refund query so manual or portal
// refunds with a different order_id or deleted vault are never missed.
func (c *NMIClient) ReadRefundTransactions(ctx context.Context, originalTransactionID string, since time.Time, scopes ...RefundScope) ([]string, error) {
	c = c.scoped()
	base := QueryFilter{ActionType: "refund", StartDate: since.UTC().Truncate(time.Second).Format(QueryTimeFormat)}
	scoped := base
	narrowed := false
	for _, s := range scopes {
		if v := strings.TrimSpace(s.CustomerVaultID); v != "" {
			scoped.CustomerVaultID = v
			narrowed = true
			break
		}
		if o := strings.TrimSpace(s.OrderID); o != "" {
			scoped.OrderID = o
			narrowed = true
			break
		}
	}
	if narrowed {
		ids, err := c.readRefundTransactionsWithFilter(ctx, originalTransactionID, scoped)
		if err != nil || len(ids) > 0 {
			return ids, err
		}
	}
	return c.readRefundTransactionsWithFilter(ctx, originalTransactionID, base)
}

func (c *NMIClient) readRefundTransactionsWithFilter(ctx context.Context, originalTransactionID string, filter QueryFilter) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	err := c.PageTransactions(ctx, filter, time.Now(), func(page []QueryTransaction) error {
		for _, txn := range page {
			if txn.OriginalTransactionID != originalTransactionID || seen[txn.TransactionID] {
				continue
			}
			for _, action := range txn.Actions {
				if action.Is("refund") && action.Succeeded() {
					ids = append(ids, txn.TransactionID)
					seen[txn.TransactionID] = true
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}
