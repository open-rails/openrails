package taxproviders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/exthttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

const (
	// SettingEndpointURL is the base HTTPS URL of a merchant-configured HTTP tax provider.
	SettingEndpointURL = "endpoint_url"
	// SettingTimeoutSeconds optionally bounds requests to an HTTP tax provider (1..30).
	SettingTimeoutSeconds = "timeout_seconds"
	// SecretAPIKey is the write-only Bearer token sent to an HTTP tax provider.
	SecretAPIKey = "api_key"
)

func init() {
	RegisterDescriptor(HTTPDriver{}.Descriptor())
}

// HTTPDriver is the built-in vendor-neutral external HTTPS tax provider driver.
// It posts billing.TaxCalculationRequest, TaxCommitRequest, and TaxReversalRequest
// JSON payloads to <endpoint_url>/calculate, /commit, and /reverse over a
// hardened exthttp.Client.
type HTTPDriver struct{}

func (HTTPDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         string(billing.TaxProviderHTTP),
		DisplayName:  "External HTTP Tax Provider",
		Environments: []string{"live", "test"},
		Settings: []SettingKey{
			{Name: SettingEndpointURL, Kind: ValueString, Required: true},
			{Name: SettingTimeoutSeconds, Kind: ValueInt, Required: false},
		},
		Secrets: []SecretKey{
			{Name: SecretAPIKey, Required: true, MerchantWritable: true},
		},
		ValidateSettings: validateHTTPSettings,
	}
}

func validateHTTPSettings(settings map[string]any) error {
	rawURL, _ := settings[SettingEndpointURL].(string)
	// Require HTTPS and a public host under httpx.Policy (plain http:// loopback
	// is never accepted in persisted settings).
	if _, err := exthttp.ValidateBaseURL(rawURL, httpx.Policy{}, false); err != nil {
		return fmt.Errorf("%s: %w", SettingEndpointURL, err)
	}
	if rawTimeout, ok := settings[SettingTimeoutSeconds]; ok && rawTimeout != nil {
		sec, ok := intFromSetting(rawTimeout)
		if !ok || sec < 1 || sec > 30 {
			return fmt.Errorf("%s must be an integer between 1 and 30", SettingTimeoutSeconds)
		}
	}
	return nil
}

func intFromSetting(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		i, err := safecast.Convert[int](n)
		if err != nil {
			return 0, false
		}
		return i, true
	case uint64:
		i, err := safecast.Convert[int](n)
		if err != nil {
			return 0, false
		}
		return i, true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		i, err := safecast.Convert[int](n)
		if err != nil {
			return 0, false
		}
		return i, true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		v, err := safecast.Convert[int](i)
		if err != nil {
			return 0, false
		}
		return v, true
	default:
		return 0, false
	}
}

func (HTTPDriver) New(creds Credentials) (billing.TaxCalculator, error) {
	if strings.TrimSpace(creds.EndpointOverride) != "" {
		return nil, errors.New("taxproviders/http: endpoint overrides are not supported for http tax providers")
	}
	endpoint, _ := creds.Settings[SettingEndpointURL].(string)
	apiKey := strings.TrimSpace(creds.Secrets[SecretAPIKey])
	if apiKey == "" {
		return nil, errors.New("taxproviders/http: api_key secret is required")
	}
	timeout := exthttp.DefaultTimeout
	if raw, ok := creds.Settings[SettingTimeoutSeconds]; ok && raw != nil {
		if sec, ok := intFromSetting(raw); ok && sec >= 1 && sec <= 30 {
			timeout = time.Duration(sec) * time.Second
		}
	}
	client, err := exthttp.NewClient(exthttp.Config{
		Provider:              string(billing.TaxProviderHTTP),
		BaseURL:               endpoint,
		Timeout:               timeout,
		Policy:                creds.Policy,
		Transport:             creds.Transport,
		AllowInsecureLoopback: creds.AllowInsecureLoopback,
		UserAgent:             "openrails-tax/1",
	})
	if err != nil {
		return nil, err
	}
	return &httpCalculator{
		providerKey: creds.Key,
		client:      client,
		apiKey:      apiKey,
	}, nil
}

type httpCalculator struct {
	providerKey string
	client      *exthttp.Client
	apiKey      string
}

func (c *httpCalculator) authHeaders() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + c.apiKey,
	}
}

func (c *httpCalculator) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	var res billing.TaxCalculationResult
	err := c.client.DoJSON(ctx, exthttp.Request{
		Operation: "calculate",
		Method:    http.MethodPost,
		Path:      "/calculate",
		Body:      req,
		Headers:   c.authHeaders(),
	}, &res)
	if err != nil {
		return billing.TaxCalculationResult{}, err
	}
	// Always stamp the configured provider key unconditionally so a remote
	// provider cannot spoof another key and misroute subsequent Commit/Reverse.
	res.ProviderKey = c.providerKey
	return res, nil
}

func (c *httpCalculator) Commit(ctx context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	var res billing.TaxCommitResult
	err := c.client.DoJSON(ctx, exthttp.Request{
		Operation:      "commit",
		Method:         http.MethodPost,
		Path:           "/commit",
		Body:           req,
		Headers:        c.authHeaders(),
		IdempotencyKey: fmt.Sprintf("tax-commit:%s:%s", req.MerchantID.String(), req.InvoiceID.String()),
	}, &res)
	return res, err
}

func (c *httpCalculator) Reverse(ctx context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	var res billing.TaxReversalResult
	err := c.client.DoJSON(ctx, exthttp.Request{
		Operation:      "reverse",
		Method:         http.MethodPost,
		Path:           "/reverse",
		Body:           req,
		Headers:        c.authHeaders(),
		IdempotencyKey: fmt.Sprintf("tax-reverse:%s:%s:%s", req.MerchantID.String(), req.InvoiceID.String(), req.Reference),
	}, &res)
	return res, err
}
