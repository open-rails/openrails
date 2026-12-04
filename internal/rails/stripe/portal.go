package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
)

// CreateBillingPortalSession opens a Stripe Billing Portal session for
// customerID returning to returnURL.
func (r *Rail) CreateBillingPortalSession(ctx context.Context, customerID, returnURL string) (string, error) {
	src := r.railConfigs()
	if src == nil {
		return "", errors.New("stripe configuration is not available")
	}
	proc, err := src.RailConfig(ctx, string(models.RailStripe), "")
	if err != nil {
		return "", fmt.Errorf("stripe configuration is not available: %w", err)
	}
	if proc.Stripe == nil {
		return "", errors.New("stripe configuration is not available")
	}
	secretKey := strings.TrimSpace(proc.Stripe.SecretKey)
	if secretKey == "" {
		return "", errors.New("stripe secret key is not configured")
	}
	customerID = strings.TrimSpace(customerID)
	returnURL = strings.TrimSpace(returnURL)
	if customerID == "" || returnURL == "" {
		return "", errors.New("customer_id and return_url are required")
	}

	values := url.Values{}
	values.Set("customer", customerID)
	values.Set("return_url", returnURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, stripeapi.APIBase+"/v1/billing_portal/sessions", strings.NewReader(values.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+secretKey)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := r.stripeClients().Client(0)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("stripe portal failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read stripe portal response: %w", err)
	}
	if resp.StatusCode >= 400 {
		msg := parseStripeAPIError(body)
		if msg == "" {
			msg = fmt.Sprintf("stripe portal failed (%d)", resp.StatusCode)
		}
		return "", errors.New(msg)
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("stripe portal parse failed: %w", err)
	}
	if strings.TrimSpace(out.URL) == "" {
		return "", errors.New("stripe portal returned empty URL")
	}
	return out.URL, nil
}

func parseStripeAPIError(body []byte) string {
	var out struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return ""
	}
	return strings.TrimSpace(out.Error.Message)
}
