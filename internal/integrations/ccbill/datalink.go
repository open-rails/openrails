package ccbill

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/shared/transient"
)

type DataLinkClient struct {
	BaseURL      string
	ClientAccNum string
	ClientSubAcc string
	Username     string
	Password     string
	DevMode      bool
	// ReadOnly makes every SMS mutation (CancelSubscription) fail with
	// ErrProviderReadOnly before any HTTP; reads stay available.
	ReadOnly bool
	// LoopbackFixture marks an explicitly declared loopback fake DataLink.
	LoopbackFixture bool
	// Pacing spaces a live account's requests an hour apart (Paced).
	Pacing     Pacing
	HTTPClient *http.Client
	Log        *slog.Logger
}

const defaultDataLinkBaseURL = "https://datalink.ccbill.com"

const maxDataLinkResponseBytes = 25 << 20

type CCBillRecord struct {
	SubscriptionID string     `json:"subscription_id"`
	Subaccount     string     `json:"subaccount"`
	StartedAt      time.Time  `json:"started_at,omitzero"`
	NextBillingAt  *time.Time `json:"next_billing_at,omitempty"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	Status         string     `json:"status"`
	// Identity fields are used for matching and stay out of roster evidence.
	Username string `json:"-"`
	Email    string `json:"-"`
}

func NewDataLinkClient(logger *slog.Logger, cfg *config.CCBillConfig) *DataLinkClient {
	cfg = requireConfig(cfg)
	return &DataLinkClient{
		BaseURL:      defaultDataLinkBaseURL,
		ClientAccNum: cfg.ClientAccNum,
		ClientSubAcc: cfg.ClientSubAcc,
		Username:     cfg.DataLinkUsername,
		Password:     cfg.DataLinkPassword,
		DevMode:      cfg.Sandbox,
		HTTPClient: &http.Client{
			Timeout: 15 * time.Minute,
		},
		Log: logger,
	}
}

func (c *DataLinkClient) FetchActiveMembers(ctx context.Context) ([]CCBillRecord, error) {
	formData := url.Values{}
	formData.Set("transactionTypes", "ACTIVEMEMBERS")

	content, err := c.fetchDataLink(ctx, formData)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(content) == "" {
		return nil, nil // no active members
	}

	if !strings.HasPrefix(content, `"ACTIVEMEMBERS"`) {
		c.Log.ErrorContext(ctx, "Invalid response format from CCBill", "response_length", len(content))
		return nil, fmt.Errorf("invalid response format from CCBill: expected ACTIVEMEMBERS data")
	}

	return c.ProcessCSVData(ctx, content)
}

// fetchDataLink POSTs a DataLink request to /data/main.cgi with the shared
// auth/test-mode form fields merged in, retries transient failures, and
// returns the raw response body after rejecting error payloads. extra carries
// the report-specific fields (transactionTypes, startTime, endTime, ...).
//
// A live account's request first takes the account's hourly slot, or fails
// with a PacedError naming when it opens, and is sent once: a retry would be
// another request. CCBill refusing one for coming within the hour is a
// PacedError too.
func (c *DataLinkClient) fetchDataLink(ctx context.Context, extra url.Values) (string, error) {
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

	if c.ClientSubAcc != "" {
		formData.Set("clientSubacc", c.ClientSubAcc)
	}
	if c.DevMode {
		formData.Set("testMode", "1")
	}

	var resp *http.Response
	var err error
	maxRetries := 5
	slot := c.now().Add(DataLinkInterval)
	if c.Paced() {
		if slot, err = c.claimSlot(ctx); err != nil {
			return "", err
		}
		maxRetries = 1
	}

	for tries := 1; tries <= maxRetries; tries++ {
		c.Log.DebugContext(ctx, "Requesting data from CCBill DataLink API (POST)", "try", tries, "endpoint", apiURL)
		// A request's first failure warns; its retries are debug.
		retryLevel := slog.LevelDebug
		if tries == 1 {
			retryLevel = slog.LevelWarn
		}

		var req *http.Request
		req, err = http.NewRequestWithContext(ctx, "POST", apiURL, strings.NewReader(formData.Encode()))
		if err != nil {
			return "", fmt.Errorf("creating request: %w", err)
		}

		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", "OpenRails/1.0")

		resp, err = c.HTTPClient.Do(req)
		if err != nil {
			c.Log.Log(ctx, retryLevel, "Request failed", "try", tries, logx.Err(err))

			if tries == maxRetries {
				return "", fmt.Errorf("failed after %d retries: %w: %w", maxRetries, transient.ErrUnavailable, err)
			}
			if err := sleepWithContext(ctx, time.Duration(tries)*time.Second); err != nil {
				return "", err
			}
			continue
		}

		if resp.StatusCode == http.StatusOK {
			break
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			resp.Body.Close()
			return "", fmt.Errorf("%w: status %d", ErrDataLinkAuth, resp.StatusCode)
		}

		c.Log.Log(ctx, retryLevel, "Non-200 response from CCBill", "status_code", resp.StatusCode, "try", tries)

		if tries == maxRetries {
			resp.Body.Close()
			if transient.Status(resp.StatusCode) {
				return "", fmt.Errorf("failed after %d retries, last status: %d: %w", maxRetries, resp.StatusCode, transient.ErrUnavailable)
			}
			return "", fmt.Errorf("failed after %d retries, last status: %d", maxRetries, resp.StatusCode)
		}
		resp.Body.Close()
		if err := sleepWithContext(ctx, time.Duration(tries)*time.Second); err != nil {
			return "", err
		}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDataLinkResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("reading response body: %w", err)
	}
	if len(body) > maxDataLinkResponseBytes {
		return "", fmt.Errorf("ccbill datalink response exceeded %d bytes", maxDataLinkResponseBytes)
	}

	content := string(body)

	// CCBill errors arrive as plain text; CSV data starts with a quote.
	if lower := strings.ToLower(content); !strings.HasPrefix(content, `"`) {
		if strings.Contains(lower, "within the last 60 minutes") {
			return "", &PacedError{Until: slot, Wait: slot.Sub(c.now())}
		}
		if strings.Contains(lower, "authentication failed") || strings.Contains(lower, "access denied") {
			return "", fmt.Errorf("%w: it answered an authentication error", ErrDataLinkAuth)
		}
		if strings.HasPrefix(lower, "error") || strings.HasPrefix(lower, "invalid") {
			c.Log.ErrorContext(ctx, "Error response from CCBill", "response_length", len(content))
			return "", fmt.Errorf("ccbill api returned an error payload")
		}
	}

	return content, nil
}

func (c *DataLinkClient) ProcessCSVData(ctx context.Context, csvData string) ([]CCBillRecord, error) {
	reader := csv.NewReader(strings.NewReader(csvData))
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

		records = append(records, ccbillRecord)
	}

	c.Log.DebugContext(ctx, "Completed CSV processing", "total_records", recordNumber, "parsed_records", len(records), "skipped_records", skippedRecords)
	if skippedRecords > 0 {
		c.Log.WarnContext(ctx, "CSV records skipped", "skipped_records", skippedRecords, "total_records", recordNumber, "first_record_number", firstSkipped, "first_reason", skipReason)
		return nil, fmt.Errorf("ccbill datalink response contained %d skipped records", skippedRecords)
	}

	return records, nil
}

// parseActiveMember accepts the Data Link guide's default ACTIVEMEMBERS
// projection and the compact projection used by existing OpenRails accounts.
// The default prefix is the same as NEW (type, account, subaccount, ID, date).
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
	if record.Email != "" {
		if address, err := mail.ParseAddress(record.Email); err != nil || address.Address != record.Email {
			return CCBillRecord{}, fmt.Errorf("invalid ACTIVEMEMBERS email")
		}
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
	return record, nil
}

func activeMemberDate(raw string) (*time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	at, err := ParseTime(raw)
	return &at, err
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
