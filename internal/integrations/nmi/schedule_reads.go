package nmi

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Batched Query API schedule reads. query.php takes comma-separated
// subscription_id lists with no documented size or rate limit.

// MaxQueryIDs is the most schedule ids one query.php request carries.
const MaxQueryIDs = 50

// QueryPageLimit is the result_limit of one paged transaction read.
const QueryPageLimit = 1000

// maxScheduleTransactionPages caps ScheduleTransactions pagination so a
// misbehaving gateway cannot loop forever.
const maxScheduleTransactionPages = 100

// ScheduleRecord is one schedule from the recurring report.
type ScheduleRecord struct {
	SubscriptionID string
	OrderID        string
	PONumber       string
	Email          string
	FirstName      string
	LastName       string
	PlanID         string
	NextChargeDate time.Time // zero when absent or unparseable
}

// ScheduleSale is one sale action with the fields a batched read attributes
// it by. The transaction report names no schedule on live accounts, so
// SubscriptionID is usually empty and callers attribute by vault or order.
type ScheduleSale struct {
	SaleAction
	SubscriptionID string
	OrderID        string
	VaultID        string
}

// ReadSchedules reads the recurring report for up to MaxQueryIDs schedules in
// one request. A schedule NMI deleted is absent.
func (c *NMIClient) ReadSchedules(ctx context.Context, ids []string) (map[string]ScheduleRecord, error) {
	if err := c.checkConfiguration(); err != nil {
		return nil, err
	}
	list, err := idList(ids)
	if err != nil {
		return nil, err
	}
	raw, err := c.sendQueryRequest(ctx, url.Values{"security_key": {c.SecurityKey}, "report_type": {"recurring"}, "subscription_id": {list}})
	if err != nil {
		return nil, err
	}
	var report struct {
		XMLName       xml.Name `xml:"nm_response"`
		ErrorResponse string   `xml:"error_response"`
		Subscriptions []struct {
			SubscriptionID string `xml:"subscription_id"`
			OrderID        string `xml:"orderid"`
			PONumber       string `xml:"ponumber"`
			Email          string `xml:"email"`
			FirstName      string `xml:"first_name"`
			LastName       string `xml:"last_name"`
			PlanID         string `xml:"plan>plan_id"`
			NextChargeDate string `xml:"next_charge_date"`
		} `xml:"subscription"`
	}
	if err := xml.Unmarshal([]byte(raw), &report); err != nil {
		return nil, fmt.Errorf("parse recurring report: %w", err)
	}
	if msg := strings.TrimSpace(report.ErrorResponse); msg != "" {
		return nil, queryError("recurring report", msg)
	}
	out := make(map[string]ScheduleRecord, len(report.Subscriptions))
	for _, s := range report.Subscriptions {
		rec := ScheduleRecord{
			SubscriptionID: strings.TrimSpace(s.SubscriptionID),
			OrderID:        strings.TrimSpace(s.OrderID),
			PONumber:       strings.TrimSpace(s.PONumber),
			Email:          strings.TrimSpace(s.Email),
			FirstName:      strings.TrimSpace(s.FirstName),
			LastName:       strings.TrimSpace(s.LastName),
			PlanID:         strings.TrimSpace(s.PlanID),
		}
		if next, err := parseV5Date(s.NextChargeDate); err == nil {
			rec.NextChargeDate = next
		}
		if rec.SubscriptionID != "" {
			out[rec.SubscriptionID] = rec
		}
	}
	return out, nil
}

// SalesForSchedules reads every sale action on or after since for up to
// MaxQueryIDs schedules, paging until the report is exhausted. A voided or
// fully refunded sale is no payment and no decline: it is left out.
func (c *NMIClient) SalesForSchedules(ctx context.Context, ids []string, since time.Time) ([]ScheduleSale, error) {
	txns, err := c.ScheduleTransactions(ctx, ids, since)
	if err != nil {
		return nil, err
	}
	return ScheduleSales(txns, since), nil
}

// ScheduleTransactions reads every transaction changed on or after since
// that NMI holds for up to MaxQueryIDs schedules, deleted ones included: one
// transaction search by subscription_id list, paged until exhausted. NMI
// usually names no schedule on them; callers attribute by vault or order.
func (c *NMIClient) ScheduleTransactions(ctx context.Context, ids []string, since time.Time) ([]QueryTransaction, error) {
	list, err := idList(ids)
	if err != nil {
		return nil, err
	}
	filter := QueryFilter{SubscriptionID: list, ResultLimit: QueryPageLimit, ResultOrder: "standard"}
	if !since.IsZero() {
		filter.StartDate = since.UTC().Truncate(time.Second).Format(QueryTimeFormat)
	}
	firsts := map[string]int{}
	var out []QueryTransaction
	for page := 0; ; page++ {
		if page >= maxScheduleTransactionPages {
			return nil, fmt.Errorf("nmi schedule transactions exceeded %d pages; refusing unbounded pagination", maxScheduleTransactionPages)
		}
		filter.PageNumber = page
		report, err := c.TransactionReport(ctx, filter)
		if err != nil {
			return nil, err
		}
		if len(report.Transactions) > 0 {
			first := strings.TrimSpace(report.Transactions[0].TransactionID)
			if first != "" {
				if at, seen := firsts[first]; seen && at != page {
					return nil, fmt.Errorf("nmi schedule transaction pagination repeated page starting at transaction_id=%s; refusing incomplete snapshot", first)
				}
				firsts[first] = page
			}
		}
		out = append(out, report.Transactions...)
		if len(report.Transactions) < QueryPageLimit {
			return out, nil
		}
	}
}

// ScheduleSales is the sale actions on or after since of transactions a
// schedule read returned, reversed ones left out.
func ScheduleSales(txns []QueryTransaction, since time.Time) []ScheduleSale {
	var out []ScheduleSale
	for _, t := range txns {
		if t.Reversed() {
			continue
		}
		for _, sale := range saleActions(t, since) {
			out = append(out, ScheduleSale{SaleAction: sale, SubscriptionID: strings.TrimSpace(t.SubscriptionID),
				OrderID: strings.TrimSpace(t.OrderID), VaultID: t.Vault()})
		}
	}
	return out
}

// SalesPage reads one page of every sale action on or after since. It has
// no end: NMI selects by last change, which a later action moves past any.
// It reports how many transactions the page held, so a caller checkpointing a
// bulk read knows when the report is exhausted (fewer than QueryPageLimit).
func (c *NMIClient) SalesPage(ctx context.Context, since time.Time, page int) ([]ScheduleSale, int, error) {
	filter := QueryFilter{ResultLimit: QueryPageLimit, PageNumber: page}
	if !since.IsZero() {
		filter.StartDate = since.UTC().Format(QueryTimeFormat)
	}
	report, err := c.TransactionReport(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	return ScheduleSales(report.Transactions, since), len(report.Transactions), nil
}

func idList(ids []string) (string, error) {
	if len(ids) == 0 || len(ids) > MaxQueryIDs {
		return "", fmt.Errorf("nmi query: %d schedule ids (1..%d)", len(ids), MaxQueryIDs)
	}
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || strings.Contains(id, ",") {
			return "", fmt.Errorf("nmi query: invalid schedule id %q", id)
		}
		clean = append(clean, id)
	}
	return strings.Join(clean, ","), nil
}
