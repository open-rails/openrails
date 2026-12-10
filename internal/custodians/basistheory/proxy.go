package basistheory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Ephemeral detokenizing proxy (POST /proxy + BT-PROXY-URL); the caller
// composes the full destination request. BT-IDEMPOTENCY-KEY is unsupported.
// Outcomes:
//   - BT-PROXY-DESTINATION-STATUS present: the destination answered
//     (*ProxyResult, even for a decline).
//   - absent, with {"proxy_error": …}: BT failed before forwarding (bad
//     expression, detokenization, auth, >20 tokens). *ProxyError: never a
//     decline; safe to retry after a fix.
//   - 408/5xx without the header, or transport failure after send: BT may have
//     forwarded. TransportAmbiguousError: verify by orderid, never blind-retry.

const (
	proxyURLHeader               = "BT-PROXY-URL"
	ProxyDestinationStatusHeader = "BT-PROXY-DESTINATION-STATUS"
)

// ProxyResult is a destination-answered proxy outcome.
type ProxyResult struct {
	// DestinationStatus is the destination's HTTP status from
	// BT-PROXY-DESTINATION-STATUS. Always > 0 on a returned ProxyResult.
	DestinationStatus int
	// Body is the destination's response body, verbatim.
	Body []byte
}

// ProxyError is BT's pre-forward proxy failure ({"proxy_error": …}). The
// destination was never reached: not a decline, not ambiguous.
type ProxyError struct {
	Status int
	Title  string
	Detail string
	Errors map[string][]string
	Raw    []byte
}

func (e *ProxyError) Error() string {
	msg := strings.TrimSpace(e.Title)
	if d := strings.TrimSpace(e.Detail); d != "" {
		if msg != "" {
			msg += ": "
		}
		msg += d
	}
	if msg == "" {
		msg = strings.TrimSpace(string(e.Raw))
	}
	return fmt.Sprintf("basistheory: proxy failed pre-forward (status %d) %s", e.Status, msg)
}

// IsBTProxyError reports whether err is a clean BT pre-forward proxy failure.
func IsBTProxyError(err error) (*ProxyError, bool) {
	var pe *ProxyError
	if errors.As(err, &pe) {
		return pe, true
	}
	return nil, false
}

// TransportAmbiguousError marks a proxy call whose destination MUTATION MAY
// HAVE EXECUTED with no usable answer (mirror of nmi.TransportAmbiguousError).
type TransportAmbiguousError struct{ Err error }

func (e *TransportAmbiguousError) Error() string {
	return "basistheory: proxy outcome unknown (may have forwarded): " + e.Err.Error()
}
func (e *TransportAmbiguousError) Unwrap() error { return e.Err }

func ambiguous(err error) error {
	if err == nil {
		return nil
	}
	return &TransportAmbiguousError{Err: err}
}

// IsTransportAmbiguous reports whether err carries a TransportAmbiguousError.
func IsTransportAmbiguous(err error) bool {
	var t *TransportAmbiguousError
	return errors.As(err, &t)
}

// ProxyForm invokes the ephemeral proxy with a form-urlencoded body (BT's own
// documented NMI DirectPost shape). destinationURL must be HTTPS in production
// (BT enforces it); form values may contain detokenization expressions.
func (c *Client) ProxyForm(ctx context.Context, destinationURL string, form url.Values) (*ProxyResult, error) {
	return c.ProxyFormWithHeaders(ctx, destinationURL, nil, form)
}

// ProxyFormWithHeaders invokes the ephemeral proxy with a form-urlencoded body
// and forwards any caller-supplied non-BT headers (such as Authorization,
// Stripe-Version, and Idempotency-Key) to destinationURL.
func (c *Client) ProxyFormWithHeaders(ctx context.Context, destinationURL string, headers http.Header, form url.Values) (*ProxyResult, error) {
	if c == nil {
		return nil, errors.New("basistheory: client not initialized")
	}
	destinationURL = strings.TrimSpace(destinationURL)
	if destinationURL == "" {
		return nil, errors.New("basistheory: proxy destination url is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/proxy", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	for k, vals := range headers {
		if strings.HasPrefix(strings.ToUpper(k), "BT-") {
			continue
		}
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set(apiKeyHeader, c.apiKey)
	req.Header.Set(proxyURLHeader, destinationURL)
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, ErrProviderReadOnly) {
			return nil, ErrProviderReadOnly
		}
		// Sent (or possibly sent) with no answer: ambiguous.
		return nil, ambiguous(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, ambiguous(fmt.Errorf("read proxy response: %w", err))
	}
	return classifyProxyResponse(resp.StatusCode, resp.Header.Get(ProxyDestinationStatusHeader), body)
}

// classifyProxyResponse implements the three-way outcome split (pure, for tests).
func classifyProxyResponse(httpStatus int, destStatusHeader string, body []byte) (*ProxyResult, error) {
	if ds := strings.TrimSpace(destStatusHeader); ds != "" {
		n, err := strconv.Atoi(ds)
		if err != nil || n <= 0 {
			return nil, ambiguous(fmt.Errorf("unparseable %s header %q", ProxyDestinationStatusHeader, ds))
		}
		return &ProxyResult{DestinationStatus: n, Body: body}, nil
	}
	switch {
	case httpStatus == http.StatusRequestTimeout || httpStatus >= 500:
		// Destination timeout (fixed 25s) or BT-side failure that may have
		// happened after forwarding.
		return nil, ambiguous(fmt.Errorf("proxy returned %d with no destination status", httpStatus))
	default:
		// 4xx (or unexpected 2xx) without a destination status: BT answered
		// cleanly without forwarding.
		var envelope struct {
			ProxyError struct {
				Status int                 `json:"status"`
				Title  string              `json:"title"`
				Detail string              `json:"detail"`
				Errors map[string][]string `json:"errors"`
			} `json:"proxy_error"`
		}
		if json.Unmarshal(body, &envelope) == nil && (envelope.ProxyError.Status != 0 || envelope.ProxyError.Title != "" || len(envelope.ProxyError.Errors) > 0) {
			status := envelope.ProxyError.Status
			if status == 0 {
				status = httpStatus
			}
			return nil, &ProxyError{
				Status: status,
				Title:  envelope.ProxyError.Title,
				Detail: envelope.ProxyError.Detail,
				Errors: envelope.ProxyError.Errors,
				Raw:    body,
			}
		}
		return nil, &ProxyError{Status: httpStatus, Raw: body}
	}
}
