package nmimock

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func boolPtr(v bool) *bool { return &v }

func doPostForm(t *testing.T, m *Mock, path string, form url.Values) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://nmi.test"+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := m.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(raw)
}

func doGet(t *testing.T, m *Mock, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://nmi.test"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(raw)
}

type testReport struct {
	Transactions []xmlTransaction `xml:"transaction"`
}

func queryTransactions(t *testing.T, m *Mock, extra url.Values) (int, testReport) {
	t.Helper()
	form := url.Values{"report_type": {"transaction"}}
	for k, vals := range extra {
		form[k] = vals
	}
	status, body := doPostForm(t, m, "/api/query.php", form)
	var report testReport
	if status == http.StatusOK {
		if err := xml.Unmarshal([]byte(body), &report); err != nil {
			t.Fatalf("unmarshal query.php XML: %v\nbody: %s", err, body)
		}
	}
	return status, report
}

func TestAdvanceNextBillingOnDecline(t *testing.T) {
	now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	m := NewUnstarted(Options{Clock: func() time.Time { return now }})

	nsfVault := m.AddVault(Card{Brand: "visa", Last4: "4242", Exp: "1235", Decline: "202"})
	nsfSub := m.AddSchedule(Schedule{
		Vault:       nsfVault,
		Plan:        "monthly-23",
		Amount:      "23.00",
		Months:      1,
		NextBilling: now,
		Order:       "nmi-rec-nsf-1",
	})

	holdVault := m.AddVault(Card{Brand: "visa", Last4: "1111", Exp: "1235", Decline: "202"})
	holdSub := m.AddSchedule(Schedule{
		Vault:                       holdVault,
		Plan:                        "monthly-23",
		Amount:                      "23.00",
		Months:                      1,
		NextBilling:                 now,
		Order:                       "nmi-rec-hold-1",
		AdvanceNextBillingOnDecline: boolPtr(false),
	})

	deletedVault := m.AddVault(Card{Brand: "visa", Last4: "9999", Exp: "1235"})
	deletedSub := m.AddSchedule(Schedule{
		Vault:       deletedVault,
		Plan:        "monthly-23",
		Amount:      "23.00",
		Months:      1,
		NextBilling: now,
		Deleted:     true,
		Order:       "nmi-rec-del-1",
	})

	sales := m.RunDueSchedules(now)
	if len(sales) != 2 {
		t.Fatalf("expected 2 renewal attempts (deleted skipped), got %d", len(sales))
	}

	// Default AdvanceNextBillingOnDecline advances by 1 month even on decline.
	wantNext := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	if got := m.Schedule(nsfSub).NextBilling; !got.Equal(wantNext) {
		t.Errorf("nsf schedule NextBilling = %v, want %v", got, wantNext)
	}
	// Per-schedule AdvanceNextBillingOnDecline=false keeps NextBilling unchanged without looping.
	if got := m.Schedule(holdSub).NextBilling; !got.Equal(now) {
		t.Errorf("hold schedule NextBilling = %v, want unchanged %v", got, now)
	}
	// Deleted schedule is untouched.
	if got := m.Schedule(deletedSub).NextBilling; !got.Equal(now) {
		t.Errorf("deleted schedule NextBilling = %v, want unchanged %v", got, now)
	}

	// Query API surfaces the declined transaction with order_id and processor code 51.
	status, report := queryTransactions(t, m, url.Values{"order_id": {"nmi-rec-nsf-1"}})
	if status != http.StatusOK || len(report.Transactions) != 1 {
		t.Fatalf("query.php status=%d txns=%d, want 200 and 1", status, len(report.Transactions))
	}
	tx := report.Transactions[0]
	if tx.OrderID != "nmi-rec-nsf-1" || tx.Condition != "failed" {
		t.Errorf("unexpected txn: %+v", tx)
	}
	if len(tx.Actions) != 1 || tx.Actions[0].ResponseCode != "202" || tx.Actions[0].ProcessorResponseCode != "51" || tx.Actions[0].Source != "recurring" {
		t.Errorf("unexpected action: %+v", tx.Actions)
	}

	// Mock-level opt-out disables advancing on decline globally.
	m.SetAdvanceNextBillingOnDecline(false)
	now = wantNext
	sales = m.RunDueSchedules(now)
	if len(sales) != 2 {
		t.Fatalf("expected 2 attempts on next tick, got %d", len(sales))
	}
	if got := m.Schedule(nsfSub).NextBilling; !got.Equal(wantNext) {
		t.Errorf("with AdvanceNextBillingOnDecline=false, NextBilling = %v, want unchanged %v", got, wantNext)
	}
}

func TestPausedScheduleRollNextBilling(t *testing.T) {
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

	t.Run("default_does_not_roll", func(t *testing.T) {
		m := NewUnstarted(Options{Clock: func() time.Time { return now }})
		v := m.AddVault(Card{Brand: "visa", Last4: "4242", Exp: "1235"})
		sub := m.AddSchedule(Schedule{Vault: v, Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now, Paused: true})

		if got := m.RunDueSchedules(now.AddDate(0, 2, 0)); len(got) != 0 {
			t.Fatalf("paused schedule charged %d times, want 0", len(got))
		}
		if got := m.Schedule(sub).NextBilling; !got.Equal(now) {
			t.Errorf("default paused NextBilling = %v, want unchanged %v", got, now)
		}
	})

	t.Run("opt_in_rolls_without_charging", func(t *testing.T) {
		m := NewUnstarted(Options{
			Clock:                     func() time.Time { return now },
			RollNextBillingWhenPaused: true,
		})
		v := m.AddVault(Card{Brand: "visa", Last4: "4242", Exp: "1235"})
		sub := m.AddSchedule(Schedule{Vault: v, Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now, Paused: true})

		// Advance 2 months + 5 days: paused schedule should roll across Oct 1, Nov 1, Dec 1 -> Jan 1 with 0 charges.
		target := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
		if got := m.RunDueSchedules(target); len(got) != 0 {
			t.Fatalf("paused schedule charged %d times, want 0", len(got))
		}
		if len(m.Sales()) != 0 {
			t.Fatalf("expected 0 sales in gateway ledger, got %d", len(m.Sales()))
		}
		wantNext := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		if got := m.Schedule(sub).NextBilling; !got.Equal(wantNext) {
			t.Errorf("rolled paused NextBilling = %v, want %v", got, wantNext)
		}

		// Verify /v5/subscriptions reports paused_subscription=1 and rolled next_billing_date.
		status, body := doGet(t, m, "/api/v5/subscriptions/"+sub)
		if status != http.StatusOK {
			t.Fatalf("v5 GET subscription status = %d", status)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		if doc["paused_subscription"] != "1" || doc["next_billing_date"] != "2027-01-01" {
			t.Errorf("unexpected v5 subscription payload: %v", doc)
		}

		// BillSchedule rolls a due paused schedule by exactly one cycle with 0 charges.
		now = wantNext
		if sale, billed := m.BillSchedule(sub, now); billed || sale.TransactionID != "" {
			t.Fatalf("BillSchedule on paused schedule billed=%v sale=%+v, want false", billed, sale)
		}
		if got := m.Schedule(sub).NextBilling; !got.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("BillSchedule paused NextBilling = %v, want 2027-02-01", got)
		}
	})
}

func TestAccountUpdaterAndCardExpiry(t *testing.T) {
	now := time.Date(2026, 9, 30, 23, 59, 59, 0, time.UTC)
	m := NewUnstarted(Options{Clock: func() time.Time { return now }})

	m.PutVault(Vault{
		ID:             "vault-acu",
		BillingID:      "bill-acu",
		Card:           Card{Brand: "visa", Last4: "4242", Exp: "0926"},
		AccountUpdater: true,
	})
	m.PutVault(Vault{
		ID:             "vault-no-acu",
		BillingID:      "bill-no-acu",
		Card:           Card{Brand: "mastercard", Last4: "5555", Exp: "0926"},
		AccountUpdater: false,
	})
	m.PutVault(Vault{
		ID:             "vault-acu-stolen",
		BillingID:      "bill-acu-stolen",
		Card:           Card{Brand: "visa", Last4: "6666", Exp: "0926", Decline: "253"},
		AccountUpdater: true,
	})
	m.PutVault(Vault{
		ID:        "vault-legacy-exp",
		BillingID: "bill-legacy-exp",
		Card:      Card{Brand: "visa", Last4: "7777", Exp: "--"},
	})

	acuSub := m.AddSchedule(Schedule{Vault: "vault-acu", Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now, Order: "ord-acu"})
	noAcuSub := m.AddSchedule(Schedule{Vault: "vault-no-acu", Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now, Order: "ord-no-acu"})
	stolenSub := m.AddSchedule(Schedule{Vault: "vault-acu-stolen", Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now, Order: "ord-stolen"})
	legacySub := m.AddSchedule(Schedule{Vault: "vault-legacy-exp", Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now, Order: "ord-legacy"})

	// On 2026-09-30 23:59:59Z, Exp "0926" is STILL valid: both ACU and non-ACU approve.
	sale, billed := m.BillSchedule(noAcuSub, now)
	if !billed || !sale.Approved() {
		t.Fatalf("expected non-ACU card to approve on last second of expiry month: billed=%v sale=%+v", billed, sale)
	}
	if got := m.Schedule(noAcuSub).NextBilling; !got.Equal(time.Date(2026, 10, 30, 23, 59, 59, 0, time.UTC)) {
		t.Fatalf("unexpected NextBilling after Sept approval: %v", got)
	}

	// Move past expiry month into October 2026.
	oct := time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)
	now = oct
	m.EditSchedule(acuSub, func(s *Schedule) { s.NextBilling = oct })
	m.EditSchedule(noAcuSub, func(s *Schedule) { s.NextBilling = oct })
	m.EditSchedule(stolenSub, func(s *Schedule) { s.NextBilling = oct })
	m.EditSchedule(legacySub, func(s *Schedule) { s.NextBilling = oct })

	sales := m.RunDueSchedules(oct)
	if len(sales) != 4 {
		t.Fatalf("expected 4 scheduled renewals, got %d", len(sales))
	}
	byOrder := map[string]Sale{}
	for _, s := range sales {
		byOrder[s.OrderID] = s
	}

	// AccountUpdater=true silently approves expired card while stored Exp remains "0926".
	if !byOrder["ord-acu"].Approved() {
		t.Errorf("AccountUpdater=true should approve expired card, got declined %q", byOrder["ord-acu"].Declined)
	}
	if got := m.Vault("vault-acu").Card.Exp; got != "0926" {
		t.Errorf("stored Exp should remain 0926, got %q", got)
	}

	// AccountUpdater=false declines expired card with 223 ("Expired Card") and processor code 54.
	if byOrder["ord-no-acu"].Approved() || byOrder["ord-no-acu"].Declined != "223" || byOrder["ord-no-acu"].DeclineText != "Expired Card" {
		t.Errorf("AccountUpdater=false should decline 223 Expired Card, got %+v", byOrder["ord-no-acu"])
	}
	_, report := queryTransactions(t, m, url.Values{"transaction_id": {byOrder["ord-no-acu"].TransactionID}})
	if len(report.Transactions) != 1 || report.Transactions[0].Actions[0].ResponseCode != "223" || report.Transactions[0].Actions[0].ProcessorResponseCode != "54" {
		t.Errorf("query.php expired decline mismatch: %+v", report.Transactions)
	}
	if got := m.Schedule(noAcuSub).NextBilling; !got.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) && !got.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("declined expired schedule should advance NextBilling, got %v", got)
	}

	// Explicit Card.Decline still takes precedence over AccountUpdater=true.
	if byOrder["ord-stolen"].Declined != "253" {
		t.Errorf("explicit decline should win over AccountUpdater, got %q", byOrder["ord-stolen"].Declined)
	}

	// Legacy "--" expiry does not spuriously expire.
	if !byOrder["ord-legacy"].Approved() {
		t.Errorf("legacy '--' expiry should approve, got declined %q", byOrder["ord-legacy"].Declined)
	}

	// Direct Post manual rebill respects EnforceCardExpiry when opted in, and keeps legacy behavior when off.
	rebillForm := func(vault, billing, sub, orderID string) url.Values {
		return url.Values{
			"type":              {"sale"},
			"recurring":         {"rebill_subscription"},
			"customer_vault_id": {vault},
			"billing_id":        {billing},
			"subscription_id":   {sub},
			"orderid":           {orderID},
		}
	}
	_, rawLegacy := doPostForm(t, m, "/api/transact.php", rebillForm("vault-no-acu", "bill-no-acu", noAcuSub, "dp-legacy-off"))
	parsedLegacy, _ := url.ParseQuery(rawLegacy)
	if parsedLegacy.Get("response") != "1" {
		t.Errorf("default EnforceCardExpiry=false should keep legacy approval on Direct Post, got %s", rawLegacy)
	}

	m.SetEnforceCardExpiry(true)
	_, rawExpired := doPostForm(t, m, "/api/transact.php", rebillForm("vault-no-acu", "bill-no-acu", noAcuSub, "dp-expired"))
	parsedExpired, _ := url.ParseQuery(rawExpired)
	if parsedExpired.Get("response") != "2" || parsedExpired.Get("response_code") != "223" || parsedExpired.Get("responsetext") != "Expired Card" {
		t.Errorf("EnforceCardExpiry=true should decline 223 Expired Card, got %s", rawExpired)
	}

	_, rawACU := doPostForm(t, m, "/api/transact.php", rebillForm("vault-acu", "bill-acu", acuSub, "dp-acu"))
	parsedACU, _ := url.ParseQuery(rawACU)
	if parsedACU.Get("response") != "1" || parsedACU.Get("response_code") != "100" {
		t.Errorf("EnforceCardExpiry=true with AccountUpdater=true should approve, got %s", rawACU)
	}
}

func TestVisibilityLag(t *testing.T) {
	now := time.Date(2026, 10, 15, 10, 0, 0, 0, time.UTC)
	lag := 2 * time.Hour
	m := NewUnstarted(Options{
		Clock:         func() time.Time { return now },
		VisibilityLag: lag,
	})

	vApproved := m.AddVault(Card{Brand: "visa", Last4: "4242", Exp: "1235"})
	subApproved := m.AddSchedule(Schedule{Vault: vApproved, Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now, Order: "lag-approved"})

	vDeclined := m.AddVault(Card{Brand: "visa", Last4: "0002", Exp: "1235", Decline: "202"})
	subDeclined := m.AddSchedule(Schedule{Vault: vDeclined, Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now, Order: "lag-declined"})

	sales := m.RunDueSchedules(now)
	if len(sales) != 2 {
		t.Fatalf("expected 2 scheduled sales, got %d", len(sales))
	}

	// /v5/subscriptions IMMEDIATELY reflects the advanced NextBilling.
	for _, id := range []string{subApproved, subDeclined} {
		status, body := doGet(t, m, "/api/v5/subscriptions/"+id)
		if status != http.StatusOK {
			t.Fatalf("v5 GET %s status = %d", id, status)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		if doc["next_billing_date"] != "2026-11-15" {
			t.Errorf("v5 subscription %s next_billing_date = %v, want 2026-11-15", id, doc["next_billing_date"])
		}
	}

	// Direct API sale is visible immediately (VisibilityLag only delays scheduled renewals).
	status, raw := doPostForm(t, m, "/api/transact.php", url.Values{
		"type":              {"sale"},
		"customer_vault_id": {vApproved},
		"amount":            {"9.99"},
		"currency":          {"USD"},
		"orderid":           {"direct-api-sale"},
	})
	if status != http.StatusOK || !strings.Contains(raw, "response=1") {
		t.Fatalf("direct sale failed: status=%d body=%s", status, raw)
	}

	// At t0 and t0 + lag - 1s: scheduled sales are hidden from query.php, direct sale is visible.
	_, report := queryTransactions(t, m, nil)
	if len(report.Transactions) != 1 || report.Transactions[0].OrderID != "direct-api-sale" {
		t.Fatalf("at t0 expected only direct-api-sale visible, got %+v", report.Transactions)
	}

	now = now.Add(lag - time.Second)
	_, report = queryTransactions(t, m, nil)
	if len(report.Transactions) != 1 || report.Transactions[0].OrderID != "direct-api-sale" {
		t.Fatalf("at t0+lag-1s expected scheduled sales still hidden, got %+v", report.Transactions)
	}

	// At t0 + lag: both approved and declined scheduled sales appear in query.php.
	now = now.Add(time.Second)
	_, report = queryTransactions(t, m, nil)
	if len(report.Transactions) != 3 {
		t.Fatalf("at t0+lag expected 3 transactions visible, got %d", len(report.Transactions))
	}
}

func TestTransientOutageWindow(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	m := NewUnstarted(Options{Clock: func() time.Time { return now }})
	v := m.AddVault(Card{Brand: "visa", Last4: "4242", Exp: "1235"})
	sub := m.AddSchedule(Schedule{Vault: v, Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now.AddDate(0, 1, 0), Order: "outage-sub"})

	outageEnd := now.Add(15 * time.Minute)
	m.SetOutage(outageEnd)
	if !m.InOutage() {
		t.Fatal("expected InOutage() == true during outage window")
	}

	// All three surfaces return HTTP 503 during the outage without mutating gateway state.
	stDirect, _ := doPostForm(t, m, "/api/transact.php", url.Values{
		"type": {"sale"}, "customer_vault_id": {v}, "amount": {"23.00"}, "currency": {"USD"}, "orderid": {"during-outage"},
	})
	stQuery, _ := queryTransactions(t, m, nil)
	stV5, _ := doGet(t, m, "/api/v5/subscriptions/"+sub)
	if stDirect != http.StatusServiceUnavailable || stQuery != http.StatusServiceUnavailable || stV5 != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 across all endpoints during outage, got direct=%d query=%d v5=%d", stDirect, stQuery, stV5)
	}
	if len(m.Sales()) != 0 || len(m.Calls()) != 0 {
		t.Fatalf("outage must not mutate gateway state: sales=%d calls=%d", len(m.Sales()), len(m.Calls()))
	}
	arrivals := m.Arrivals()
	if len(arrivals) != 3 || !arrivals[0].Fault || !arrivals[1].Fault || !arrivals[2].Fault {
		t.Fatalf("expected 3 fault arrivals during outage, got %+v", arrivals)
	}

	// Still in outage 1 second before outageEnd.
	now = outageEnd.Add(-time.Second)
	if !m.InOutage() {
		t.Fatal("expected InOutage() == true at outageEnd-1s")
	}
	if st, _ := doGet(t, m, "/api/v5/subscriptions"); st != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 at outageEnd-1s, got %d", st)
	}

	// Recovers cleanly at outageEnd.
	now = outageEnd
	if m.InOutage() {
		t.Fatal("expected InOutage() == false at outageEnd")
	}
	stDirect, bodyDirect := doPostForm(t, m, "/api/transact.php", url.Values{
		"type": {"sale"}, "customer_vault_id": {v}, "amount": {"23.00"}, "currency": {"USD"}, "orderid": {"after-outage"},
	})
	stQuery, report := queryTransactions(t, m, url.Values{"order_id": {"after-outage"}})
	stV5, _ = doGet(t, m, "/api/v5/subscriptions/"+sub)
	if stDirect != http.StatusOK || !strings.Contains(bodyDirect, "response=1") {
		t.Fatalf("direct post failed after recovery: status=%d body=%s", stDirect, bodyDirect)
	}
	if stQuery != http.StatusOK || len(report.Transactions) != 1 {
		t.Fatalf("query failed after recovery: status=%d txns=%d", stQuery, len(report.Transactions))
	}
	if stV5 != http.StatusOK {
		t.Fatalf("v5 failed after recovery: status=%d", stV5)
	}

	// ClearOutage ends an active window early.
	m.SetOutage(now.Add(time.Hour))
	if !m.InOutage() {
		t.Fatal("expected InOutage() == true")
	}
	m.ClearOutage()
	if m.InOutage() {
		t.Fatal("expected InOutage() == false after ClearOutage")
	}
}

func TestOrderIDEchoAndQuerySearch(t *testing.T) {
	now := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	m := NewUnstarted(Options{Clock: func() time.Time { return now }})

	vOK := m.AddVault(Card{Brand: "visa", Last4: "4242", Exp: "1235"})
	subOK := m.AddSchedule(Schedule{Vault: vOK, Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now.AddDate(0, 1, 0), Order: "orig-order-1"})

	vNSF := m.AddVault(Card{Brand: "visa", Last4: "0002", Exp: "1235", Decline: "202"})
	subNSF := m.AddSchedule(Schedule{Vault: vNSF, Plan: "monthly", Amount: "23.00", Months: 1, NextBilling: now.AddDate(0, 1, 0), Order: "orig-order-2"})

	// Approved manual rebill echoes orderid and is searchable by order_id in query.php.
	st, raw := doPostForm(t, m, "/api/transact.php", url.Values{
		"type":              {"sale"},
		"recurring":         {"rebill_subscription"},
		"customer_vault_id": {vOK},
		"billing_id":        {m.Vault(vOK).BillingID},
		"subscription_id":   {subOK},
		"orderid":           {"or-rebill-approved-1"},
		"dup_seconds":       {"60"},
	})
	if st != http.StatusOK {
		t.Fatalf("manual rebill status = %d", st)
	}
	ans, _ := url.ParseQuery(raw)
	if ans.Get("response") != "1" || ans.Get("orderid") != "or-rebill-approved-1" || ans.Get("transactionid") == "" {
		t.Fatalf("unexpected approved rebill response: %s", raw)
	}

	// Duplicate manual rebill within dup_seconds is refused using the schedule's amount.
	_, rawDup := doPostForm(t, m, "/api/transact.php", url.Values{
		"type":              {"sale"},
		"recurring":         {"rebill_subscription"},
		"customer_vault_id": {vOK},
		"billing_id":        {m.Vault(vOK).BillingID},
		"subscription_id":   {subOK},
		"orderid":           {"or-rebill-dup-check"},
		"dup_seconds":       {"60"},
	})
	ansDup, _ := url.ParseQuery(rawDup)
	if ansDup.Get("response") != "3" || !strings.Contains(ansDup.Get("responsetext"), "Duplicate") {
		t.Fatalf("expected duplicate rejection on repeat rebill within dup_seconds, got %s", rawDup)
	}

	// Declined manual rebill (even without explicit type=sale) echoes orderid and indexes it in query.php.
	_, rawDecline := doPostForm(t, m, "/api/transact.php", url.Values{
		"recurring":         {"rebill_subscription"},
		"customer_vault_id": {vNSF},
		"billing_id":        {m.Vault(vNSF).BillingID},
		"subscription_id":   {subNSF},
		"orderid":           {"or-rebill-declined-1"},
	})
	ansDecline, _ := url.ParseQuery(rawDecline)
	if ansDecline.Get("response") != "2" || ansDecline.Get("response_code") != "202" || ansDecline.Get("orderid") != "or-rebill-declined-1" {
		t.Fatalf("unexpected declined rebill response: %s", rawDecline)
	}

	// Exact order_id search returns only the matching transaction.
	_, repOK := queryTransactions(t, m, url.Values{"order_id": {"or-rebill-approved-1"}})
	if len(repOK.Transactions) != 1 || repOK.Transactions[0].TransactionID != ans.Get("transactionid") || repOK.Transactions[0].OrderID != "or-rebill-approved-1" {
		t.Fatalf("query.php order_id lookup for approved rebill failed: %+v", repOK.Transactions)
	}

	_, repDecline := queryTransactions(t, m, url.Values{"order_id": {"or-rebill-declined-1"}})
	if len(repDecline.Transactions) != 1 || repDecline.Transactions[0].TransactionID != ansDecline.Get("transactionid") || repDecline.Transactions[0].Condition != "failed" {
		t.Fatalf("query.php order_id lookup for declined rebill failed: %+v", repDecline.Transactions)
	}

	_, repMiss := queryTransactions(t, m, url.Values{"order_id": {"does-not-exist"}})
	if len(repMiss.Transactions) != 0 {
		t.Fatalf("expected 0 transactions for unknown order_id, got %d", len(repMiss.Transactions))
	}
}

func TestDefaultBackwardsCompatibility(t *testing.T) {
	now := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	m := NewUnstarted(Options{Clock: func() time.Time { return now }})

	// Legacy expired card without EnforceCardExpiry still approves on RunDue.
	vExp := m.AddVault(Card{Brand: "visa", Last4: "4242", Exp: "0120"})
	subExp := m.AddSchedule(Schedule{Vault: vExp, Plan: "monthly", Amount: "23.00", Days: 30, NextBilling: now})

	// Legacy declined card advances NextBilling on RunDue.
	vDecl := m.AddVault(Card{Brand: "visa", Last4: "0002", Exp: "1235", Decline: "202"})
	subDecl := m.AddSchedule(Schedule{Vault: vDecl, Plan: "monthly", Amount: "23.00", Days: 30, NextBilling: now})

	// Legacy paused schedule neither charges nor rolls NextBilling.
	vPaused := m.AddVault(Card{Brand: "visa", Last4: "1111", Exp: "1235"})
	subPaused := m.AddSchedule(Schedule{Vault: vPaused, Plan: "monthly", Amount: "23.00", Days: 30, NextBilling: now, Paused: true})

	sales := m.RunDue()
	if len(sales) != 2 {
		t.Fatalf("expected 2 sales from legacy RunDue, got %d", len(sales))
	}
	if !m.Schedule(subExp).NextBilling.Equal(now.AddDate(0, 0, 30)) {
		t.Errorf("expired card schedule did not advance as legacy RunDue expects")
	}
	if !m.Schedule(subDecl).NextBilling.Equal(now.AddDate(0, 0, 30)) {
		t.Errorf("declined schedule did not advance on legacy RunDue")
	}
	if !m.Schedule(subPaused).NextBilling.Equal(now) {
		t.Errorf("paused schedule rolled unexpectedly on legacy RunDue")
	}
	// Sales are immediately visible with default VisibilityLag == 0 and no outage.
	if m.InOutage() {
		t.Error("default mock must not be in outage")
	}
	_, report := queryTransactions(t, m, nil)
	if len(report.Transactions) != 2 {
		t.Errorf("expected 2 transactions immediately visible, got %d", len(report.Transactions))
	}
}
