package billing

import "time"

// DeploymentPaymentHealthParams selects the trailing window for
// GET /v1/deployment/payment-health.
type DeploymentPaymentHealthParams struct {
	// Last is the trailing window: "1h", "24h" (default), or "7d".
	Last string `form:"last"`
}

// DeploymentPaymentHealthWindow describes the evaluated trailing window.
type DeploymentPaymentHealthWindow struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	Last string    `json:"last"`
}

// DeploymentRailHealth is one rail's cross-merchant attempt rollup.
type DeploymentRailHealth struct {
	Rail              Rail    `json:"rail"`
	Attempts          int64   `json:"attempts"`
	Approved          int64   `json:"approved"`
	Declined          int64   `json:"declined"`
	Refused           int64   `json:"refused"`
	Errors            int64   `json:"errors"`
	ErrorRate         float64 `json:"error_rate"`
	AffectedMerchants int64   `json:"affected_merchants"`
}

// DeploymentPortalFailureSummary aggregates browser-side payment portal
// failures across merchants by normalized (driver, reason).
type DeploymentPortalFailureSummary struct {
	Driver            PortalFailureDriver `json:"driver"`
	Reason            PortalFailureReason `json:"reason"`
	Failures          int64               `json:"failures"`
	AffectedMerchants int64               `json:"affected_merchants"`
}

// DeploymentSurfaceFunnel aggregates checkout progression across merchants by
// checkout surface.
type DeploymentSurfaceFunnel struct {
	Surface        PortalFailureSurface `json:"surface"`
	Created        int64                `json:"created"`
	Opened         int64                `json:"opened"`
	Submitted      int64                `json:"submitted"`
	Paid           int64                `json:"paid"`
	SubmissionRate float64              `json:"submission_rate"`
}

// DeploymentDegradedMerchant summarizes one merchant experiencing payment
// processing errors or client portal failures in the window. Contains no PII.
type DeploymentDegradedMerchant struct {
	MerchantID     MerchantID `json:"merchant_id"`
	MerchantSlug   string     `json:"merchant_slug"`
	Attempts       int64      `json:"attempts"`
	Errors         int64      `json:"errors"`
	ErrorRate      float64    `json:"error_rate"`
	PortalFailures int64      `json:"portal_failures"`
}

// DeploymentPaymentHealth is the cross-merchant deployment payment and portal
// health rollup returned by GET /v1/deployment/payment-health. Contains no PII.
type DeploymentPaymentHealth struct {
	Window            DeploymentPaymentHealthWindow    `json:"window"`
	Rails             []DeploymentRailHealth           `json:"rails"`
	PortalFailures    []DeploymentPortalFailureSummary `json:"portal_failures"`
	CheckoutFunnel    []DeploymentSurfaceFunnel        `json:"checkout_funnel"`
	DegradedMerchants []DeploymentDegradedMerchant     `json:"degraded_merchants"`
}
