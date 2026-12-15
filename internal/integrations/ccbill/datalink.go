package ccbill

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/retry"
)

type DataLinkClient struct {
	BaseURL      string
	ClientAccNum string
	// Subaccounts are the configured CCBill subaccounts under ClientAccNum.
	// DataLink always authenticates as an account-level (All subaccounts) user:
	// Subscription Management sends usingSubacc (never clientSubacc), and
	// DataLink Extract omits clientSubacc and filters rows to Subaccounts.
	Subaccounts []string
	Username    string
	Password    string
	DevMode     bool
	// ReadOnly makes every SMS mutation (cancel, refund) fail with
	// ErrProviderReadOnly before any HTTP; reads stay available.
	ReadOnly bool
	// LoopbackFixture marks an explicitly declared loopback fake DataLink.
	LoopbackFixture bool
	// Pacing spaces a live account's requests an hour apart (Paced).
	Pacing     Pacing
	HTTPClient *http.Client
	Log        *slog.Logger

	// Optional per-client test seams; zero values use package defaults.
	smsTimeout       time.Duration
	smsMinSpacing    time.Duration
	maxResponseBytes int64
}

const (
	defaultDataLinkBaseURL       = "https://datalink.ccbill.com"
	maxDataLinkResponseBytes     = 256 << 20
	maxDataLinkErrorSnippetBytes = 64 << 10
	maxDataLinkErrorSummaryRunes = 200
	maxDataLinkRetryAfter        = 30 * time.Second
)

var (
	dataLinkKVSecretRe = regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|api[_-]?key|security[_-]?key)\s*=\s*[^\s&;,'"]+`)
	dataLinkAuthHdrRe  = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
)

type CCBillRecord struct {
	SubscriptionID      string     `json:"subscription_id"`
	Subaccount          string     `json:"subaccount"`
	StartedAt           time.Time  `json:"started_at,omitzero"`
	NextBillingAt       *time.Time `json:"next_billing_at,omitempty"`
	ExpiresAt           *time.Time `json:"expires_at,omitempty"`
	Status              string     `json:"status"`
	RecurringAmount     string     `json:"recurring_amount,omitempty"`
	RecurringPeriodDays int        `json:"recurring_period_days,omitempty"`
	CardType            string     `json:"card_type,omitempty"`
	// Identity fields are used for matching and stay out of roster evidence.
	Username string `json:"-"`
	Email    string `json:"-"`
}

func NewDataLinkClient(logger *slog.Logger, cfg *billing.CCBillPSP) *DataLinkClient {
	cfg = requireConfig(cfg)
	return &DataLinkClient{
		BaseURL:      defaultDataLinkBaseURL,
		ClientAccNum: cfg.ClientAccnum,
		Subaccounts:  slices.Clone(cfg.Subaccounts),
		Username:     cfg.DatalinkUsername,
		Password:     cfg.DatalinkPassword,
		DevMode:      cfg.IsSandbox(),
		HTTPClient: &http.Client{
			Timeout:       15 * time.Minute,
			CheckRedirect: noRedirect,
		},
		Log: logger,
	}
}

func (c *DataLinkClient) allowsSubaccount(subacc string) bool {
	if len(c.Subaccounts) == 0 {
		return true
	}
	subacc = strings.TrimSpace(subacc)
	if subacc == "" {
		return true
	}
	return slices.Contains(c.Subaccounts, subacc)
}

func (c *DataLinkClient) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (c *DataLinkClient) dataLinkMaxBytes() int64 {
	if c.maxResponseBytes > 0 {
		return c.maxResponseBytes
	}
	return maxDataLinkResponseBytes
}

func (c *DataLinkClient) FetchActiveMembers(ctx context.Context) ([]CCBillRecord, error) {
	formData := url.Values{}
	formData.Set("transactionTypes", "ACTIVEMEMBERS")

	var records []CCBillRecord
	err := c.streamDataLink(ctx, formData, func(br *bufio.Reader) error {
		const wantPrefix = `"ACTIVEMEMBERS"`
		prefix, peekErr := br.Peek(len(wantPrefix))
		if peekErr != nil && peekErr != io.EOF {
			return fmt.Errorf("reading response body: %w", peekErr)
		}
		if string(prefix) != wantPrefix {
			c.log().ErrorContext(ctx, "Invalid response format from CCBill", "prefix_length", len(prefix))
			return fmt.Errorf("invalid response format from CCBill: expected ACTIVEMEMBERS data")
		}
		var err error
		records, err = c.processCSVReader(ctx, br, c.ClientAccNum)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(c.Subaccounts) > 0 {
		filtered := make([]CCBillRecord, 0, len(records))
		for _, rec := range records {
			if !c.allowsSubaccount(rec.Subaccount) {
				continue
			}
			filtered = append(filtered, rec)
		}
		records = filtered
	}
	return records, nil
}

// boundedReader wraps an io.Reader with a strict byte ceiling, surfacing a
// descriptive error as soon as the stream exceeds limit bytes.
type boundedReader struct {
	r     io.Reader
	limit int64
	read  int64
	over  bool
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.over {
		return 0, b.limitErr()
	}
	rem := b.limit - b.read
	if rem == 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			b.over = true
			return 0, b.limitErr()
		}
		return 0, err
	}
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := b.r.Read(p)
	b.read += int64(n)
	return n, err
}

func (b *boundedReader) limitErr() error {
	return fmt.Errorf("ccbill datalink response exceeded %d bytes", b.limit)
}

// streamDataLink POSTs a DataLink request to /data/main.cgi with the shared
// auth/test-mode form fields merged in, retries transient failures, rejects
// error payloads, and streams the bounded response body directly to parse
// without buffering large CSV exports into memory. extra carries the
// report-specific fields (transactionTypes, startTime, endTime, ...).
//
// A live account's request first takes the account's hourly slot, or fails
// with a PacedError naming when it opens, and is sent once: a retry would be
// another request. CCBill refusing one for coming within the hour is a
// PacedError too.
func (c *DataLinkClient) streamDataLink(ctx context.Context, extra url.Values, parse func(*bufio.Reader) error) error {
	return c.streamDataLinkAttempt(ctx, extra, true, parse)
}

func (c *DataLinkClient) streamDataLinkAttempt(ctx context.Context, extra url.Values, claimSlot bool, parse func(*bufio.Reader) error) error {
	if until, wait, locked := c.authLockout(ctx); locked {
		return &AuthLockoutError{Until: until, Wait: wait}
	}

	apiURL := fmt.Sprintf("%s/data/main.cgi", c.BaseURL)

	formData := url.Values{}
	for k, vs := range extra {
		for _, v := range vs {
			formData.Add(k, v)
		}
	}
	formData.Set("clientAccnum", c.ClientAccNum)
	formData.Set("username", c.Username)
	formData.Set("password", c.Password)

	if c.DevMode {
		formData.Set("testMode", "1")
	}

	var resp *http.Response
	var err error
	maxRetries := 5
	slot := c.now().Add(DataLinkInterval)
	if c.Paced() {
		if claimSlot {
			if slot, err = c.claimSlot(ctx); err != nil {
				return err
			}
		} else if held, ok := c.slots().Opens(ctx, c.slotKey(), c.now()); ok {
			slot = held
		}
		maxRetries = 1
	}

	client := c.noRedirectHTTPClient()
	for tries := 1; tries <= maxRetries; tries++ {
		c.log().DebugContext(ctx, "Requesting data from CCBill DataLink API (POST)", "try", tries, "endpoint", apiURL)
		// A request's first failure warns; its retries are debug.
		retryLevel := slog.LevelDebug
		if tries == 1 {
			retryLevel = slog.LevelWarn
		}

		var req *http.Request
		req, err = http.NewRequestWithContext(ctx, "POST", apiURL, strings.NewReader(formData.Encode()))
		if err != nil {
			return fmt.Errorf("creating request: %w", err)
		}

		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", "OpenRails/1.0")

		resp, err = client.Do(req)
		if err != nil {
			c.log().Log(ctx, retryLevel, "Request failed", "try", tries, logx.Err(err))

			if tries == maxRetries {
				return fmt.Errorf("failed after %d retries: %w: %w", maxRetries, retry.ErrUnavailable, err)
			}
			if err := sleepWithContext(ctx, dataLinkRetryDelay(tries, nil, c.now())); err != nil {
				return err
			}
			continue
		}

		if resp.StatusCode == http.StatusOK {
			break
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			resp.Body.Close()
			authErr := fmt.Errorf("%w: status %d", ErrDataLinkAuth, resp.StatusCode)
			return c.recordAndWrapAuthFailure(ctx, authErr, false)
		}

		if resp.StatusCode != http.StatusRequestTimeout && !retry.IsTransientStatus(resp.StatusCode) {
			resp.Body.Close()
			c.log().WarnContext(ctx, "Non-retryable response from CCBill", "status_code", resp.StatusCode, "try", tries)
			return fmt.Errorf("ccbill datalink: non-retryable status %d", resp.StatusCode)
		}

		c.log().Log(ctx, retryLevel, "Non-200 response from CCBill", "status_code", resp.StatusCode, "try", tries)

		if tries == maxRetries {
			resp.Body.Close()
			return fmt.Errorf("failed after %d retries, last status: %d: %w", maxRetries, resp.StatusCode, retry.ErrUnavailable)
		}
		delay := dataLinkRetryDelay(tries, resp, c.now())
		resp.Body.Close()
		if err := sleepWithContext(ctx, delay); err != nil {
			return err
		}
	}
	defer resp.Body.Close()

	bounded := &boundedReader{r: resp.Body, limit: c.dataLinkMaxBytes()}
	br := bufio.NewReaderSize(bounded, 32*1024)

	first, peekErr := br.Peek(1)
	if len(first) == 0 {
		if peekErr == io.EOF {
			return nil // empty response
		}
		if bounded.over {
			return bounded.limitErr()
		}
		return fmt.Errorf("reading response body: %w", peekErr)
	}

	// CCBill errors arrive as plain text; CSV data starts with a quote.
	if first[0] != '"' {
		snippet, err := io.ReadAll(io.LimitReader(br, maxDataLinkErrorSnippetBytes))
		if err != nil {
			if bounded.over {
				return bounded.limitErr()
			}
			return fmt.Errorf("reading response body: %w", err)
		}
		if bounded.over {
			return bounded.limitErr()
		}
		if err, classified := c.classifyDataLinkError(ctx, snippet, slot); classified {
			return err
		}
		if strings.TrimSpace(string(snippet)) == "" {
			if rest, err := br.Peek(1); len(rest) == 0 && err == io.EOF {
				return nil // whitespace-only empty response
			}
		}
		br = bufio.NewReaderSize(io.MultiReader(bytes.NewReader(snippet), br), 32*1024)
	}

	if err := parse(br); err != nil {
		if bounded.over {
			return bounded.limitErr()
		}
		return err
	}
	if bounded.over {
		return bounded.limitErr()
	}
	return nil
}

// sanitizeDataLinkError extracts a concise single-line plain-text error message
// from a CCBill DataLink response snippet, stripping control characters,
// collapsing whitespace, redacting accidental echoed credentials/tokens, and
// capping length to maxDataLinkErrorSummaryRunes runes.
func sanitizeDataLinkError(snippet []byte) string {
	if len(snippet) == 0 {
		return ""
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return '\n'
		}
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, string(snippet))

	var first, second string
	for _, rawLine := range strings.Split(cleaned, "\n") {
		line := strings.Join(strings.Fields(rawLine), " ")
		if line == "" {
			continue
		}
		if first == "" {
			first = line
			lowerFirst := strings.ToLower(strings.TrimRight(first, ":.- "))
			if lowerFirst != "error" && lowerFirst != "invalid" {
				break
			}
			continue
		}
		second = line
		break
	}
	msg := first
	if second != "" {
		msg = first + " " + second
	}
	if msg == "" {
		return ""
	}
	msg = dataLinkKVSecretRe.ReplaceAllString(msg, "$1=[REDACTED]")
	msg = dataLinkAuthHdrRe.ReplaceAllString(msg, "$1 [REDACTED]")
	if utf8.RuneCountInString(msg) > maxDataLinkErrorSummaryRunes {
		runes := []rune(msg)
		msg = strings.TrimRight(string(runes[:maxDataLinkErrorSummaryRunes-3]), " ") + "..."
	}
	return msg
}

func (c *DataLinkClient) sanitizeErrorMessage(snippet []byte) string {
	msg := sanitizeDataLinkError(snippet)
	if len(c.Password) >= 6 && strings.Contains(msg, c.Password) {
		msg = strings.ReplaceAll(msg, c.Password, "[REDACTED]")
	}
	return msg
}

func (c *DataLinkClient) classifyDataLinkError(ctx context.Context, snippet []byte, slot time.Time) (error, bool) {
	lower := strings.ToLower(string(snippet))
	trimmedLower := strings.TrimSpace(lower)
	if trimmedLower == "" {
		return nil, false
	}
	msg := c.sanitizeErrorMessage(snippet)

	if containsAny(lower, "within the last 60 minutes", "once per hour", "rate limit") {
		c.log().InfoContext(ctx, "CCBill DataLink request paced", "error_summary", msg, "response_length", len(snippet), "next_slot", slot)
		return &PacedError{Until: slot, Wait: slot.Sub(c.now()), Reason: msg}, true
	}

	if containsAny(lower, "authentication failed", "access denied", "invalid username", "not authorized", "ip address", "not allowed", "whitelist") {
		c.log().WarnContext(ctx, "CCBill DataLink authentication or access refused", "error_summary", msg, "response_length", len(snippet))
		authErr := fmt.Errorf("%w: %s", ErrDataLinkAuth, msg)
		return c.recordAndWrapAuthFailure(ctx, authErr, false), true
	}

	if containsAny(lower, "too many", "exceeded") {
		c.log().InfoContext(ctx, "CCBill DataLink request rate-limited", "error_summary", msg, "response_length", len(snippet), "next_slot", slot)
		return &PacedError{Until: slot, Wait: slot.Sub(c.now()), Reason: msg}, true
	}

	if containsAny(lower, "maintenance", "temporarily unavailable", "try again later") {
		c.log().WarnContext(ctx, "CCBill DataLink temporarily unavailable", "error_summary", msg, "response_length", len(snippet))
		return fmt.Errorf("ccbill datalink temporarily unavailable: %s: %w", msg, retry.ErrUnavailable), true
	}

	if strings.Contains(lower, "invalid or no transaction type") {
		c.log().WarnContext(ctx, "CCBill DataLink rejected transactionTypes", "error_summary", msg, "response_length", len(snippet))
		return fmt.Errorf("%w: %s", ErrDataLinkInvalidTxnTypes, msg), true
	}

	if strings.HasPrefix(trimmedLower, "error") || strings.HasPrefix(trimmedLower, "invalid") {
		c.log().ErrorContext(ctx, "Error response from CCBill", "error_summary", msg, "response_length", len(snippet))
		return fmt.Errorf("ccbill api returned an error payload: %s", msg), true
	}

	return nil, false
}

func containsAny(s string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func (c *DataLinkClient) ProcessCSVData(ctx context.Context, csvData string) ([]CCBillRecord, error) {
	return c.processCSVReader(ctx, strings.NewReader(csvData), "")
}

func (c *DataLinkClient) processCSVReader(ctx context.Context, r io.Reader, account string) ([]CCBillRecord, error) {
	reader := csv.NewReader(r)
	reader.Comma = ','
	reader.Comment = 0
	reader.FieldsPerRecord = -1

	var records []CCBillRecord
	recordNumber := 0
	skippedRecords := 0
	// The response's first skipped record, logged once with the count.
	firstSkipped, skipReason := 0, ""
	skip := func(reason string) {
		skippedRecords++
		if firstSkipped == 0 {
			firstSkipped, skipReason = recordNumber, reason
		}
	}

	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading CSV record %d: %w", recordNumber, err)
		}

		recordNumber++

		ccbillRecord, err := parseActiveMember(record)
		if err != nil {
			skip(err.Error())
			continue
		}

		if account != "" && strings.TrimSpace(record[1]) != account {
			return nil, errors.New("CCBill ACTIVEMEMBERS row belongs to another client account")
		}
		records = append(records, ccbillRecord)
	}

	c.log().DebugContext(ctx, "Completed CSV processing", "total_records", recordNumber, "parsed_records", len(records), "skipped_records", skippedRecords)
	if skippedRecords > 0 {
		c.log().WarnContext(ctx, "CSV records skipped", "skipped_records", skippedRecords, "total_records", recordNumber, "first_record_number", firstSkipped, "first_reason", skipReason)
		return nil, fmt.Errorf("ccbill datalink response contained %d skipped records", skippedRecords)
	}

	return records, nil
}

// parseActiveMember reads an ACTIVEMEMBERS row after its type and account:
// DataLink's 26 default fields, or the 8 an account may select instead
// (sub-account, subscription ID, timestamp, username, email, status, next
// rebill and expire date). Any other layout is refused, never guessed.
func parseActiveMember(row []string) (CCBillRecord, error) {
	var username, email, status, rebill, expires int
	switch len(row) {
	case 28:
		username, email, status, rebill, expires = 7, 14, 16, 22, 26
	case 10:
		username, email, status, rebill, expires = 5, 6, 7, 8, 9
	default:
		return CCBillRecord{}, fmt.Errorf("unsupported ACTIVEMEMBERS projection: %d fields", len(row))
	}
	if row[0] != "ACTIVEMEMBERS" || strings.TrimSpace(row[3]) == "" {
		return CCBillRecord{}, fmt.Errorf("expected ACTIVEMEMBERS with a subscription ID")
	}
	record := CCBillRecord{
		SubscriptionID: strings.TrimSpace(row[3]),
		Subaccount:     strings.TrimSpace(row[2]),
		Username:       strings.TrimSpace(row[username]),
		Email:          strings.TrimSpace(row[email]),
		Status:         strings.ToUpper(strings.TrimSpace(row[status])),
	}
	switch record.Status {
	case "1", "Y", "YES", "ACTIVE", "A", "0", "N", "NO", "INACTIVE":
	default:
		return CCBillRecord{}, fmt.Errorf("unrecognized ACTIVEMEMBERS subscription status")
	}
	if record.Email != "" && !strings.Contains(record.Email, "@") {
		return CCBillRecord{}, fmt.Errorf("invalid ACTIVEMEMBERS email")
	}
	start, err := activeMemberDate(row[4])
	if err != nil {
		return CCBillRecord{}, fmt.Errorf("invalid ACTIVEMEMBERS start date")
	}
	if start != nil {
		record.StartedAt = *start
	}
	if record.NextBillingAt, err = activeMemberDate(row[rebill]); err != nil {
		return CCBillRecord{}, fmt.Errorf("invalid ACTIVEMEMBERS rebill date")
	}
	if record.ExpiresAt, err = activeMemberDate(row[expires]); err != nil {
		return CCBillRecord{}, fmt.Errorf("invalid ACTIVEMEMBERS expiry date")
	}
	if len(row) == 28 {
		record.RecurringAmount = strings.TrimSpace(row[19])
		if days, err := strconv.Atoi(strings.TrimSpace(row[20])); err == nil && days > 0 {
			record.RecurringPeriodDays = days
		}
		record.CardType = strings.TrimSpace(row[23])
	}
	return record, nil
}

func activeMemberDate(raw string) (*time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	at, err := ParseTime(raw)
	return &at, err
}

func dataLinkRetryDelay(tries int, resp *http.Response, now time.Time) time.Duration {
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		if wait := parseDataLinkRetryAfter(resp.Header.Get("Retry-After"), now); wait > 0 {
			return min(wait, maxDataLinkRetryAfter)
		}
	}
	base := time.Duration(max(tries, 1)) * time.Second
	half := base / 2
	return half + time.Duration(rand.Int64N(int64(half)+1)) // #nosec G404 -- retry jitter, not a secret
}

func parseDataLinkRetryAfter(raw string, now time.Time) time.Duration {
	v := strings.TrimSpace(raw)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		maxSecs := int64(maxDataLinkRetryAfter / time.Second)
		if secs >= maxSecs {
			return maxDataLinkRetryAfter
		}
		return time.Duration(secs) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(v, "-") {
		return maxDataLinkRetryAfter
	}
	if at, err := http.ParseTime(v); err == nil {
		d := at.Sub(now)
		if d <= 0 {
			return 0
		}
		return min(d, maxDataLinkRetryAfter)
	}
	return 0
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func IsDataLinkActiveStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "1", "Y", "YES", "ACTIVE", "A":
		return true
	default:
		return false
	}
}

func (c *DataLinkClient) ValidateConfig() error {
	if c.ClientAccNum == "" {
		return fmt.Errorf("CCBill datalink client account number is required")
	}
	if c.Username == "" {
		return fmt.Errorf("CCBill datalink username is required")
	}
	if c.Password == "" {
		return fmt.Errorf("CCBill datalink password is required")
	}
	return nil
}
