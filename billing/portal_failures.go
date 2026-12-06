package billing

// PortalFailureReason is a closed-enum client-side payment portal failure
// classification. Free-text errors, URLs, and personal data are never accepted.
type PortalFailureReason string

const (
	PortalFailureIframeLoadTimeout    PortalFailureReason = "iframe_load_timeout"
	PortalFailurePageBootFailed       PortalFailureReason = "page_boot_failed"
	PortalFailureCSPBlocked           PortalFailureReason = "csp_blocked"
	PortalFailureElementsScriptFailed PortalFailureReason = "elements_script_failed"
	PortalFailureElementsMountTimeout PortalFailureReason = "elements_mount_timeout"
	PortalFailureElementsMountFailed  PortalFailureReason = "elements_mount_failed"
	PortalFailureTokenizationFailed   PortalFailureReason = "tokenization_failed"
	PortalFailureCaptchaFailed        PortalFailureReason = "captcha_failed"
)

// Valid reports whether r is a recognized portal failure reason.
func (r PortalFailureReason) Valid() bool {
	switch r {
	case PortalFailureIframeLoadTimeout,
		PortalFailurePageBootFailed,
		PortalFailureCSPBlocked,
		PortalFailureElementsScriptFailed,
		PortalFailureElementsMountTimeout,
		PortalFailureElementsMountFailed,
		PortalFailureTokenizationFailed,
		PortalFailureCaptchaFailed:
		return true
	}
	return false
}

// PortalFailureSurface identifies where the customer's payment UI rendered.
type PortalFailureSurface string

const (
	PortalFailureSurfaceDirect   PortalFailureSurface = "direct"
	PortalFailureSurfacePayURL   PortalFailureSurface = "pay_url"
	PortalFailureSurfaceEmbedded PortalFailureSurface = "embedded"
)

// Valid reports whether s is a recognized portal failure surface.
func (s PortalFailureSurface) Valid() bool {
	switch s {
	case PortalFailureSurfaceDirect,
		PortalFailureSurfacePayURL,
		PortalFailureSurfaceEmbedded:
		return true
	}
	return false
}

// PortalFailureDriver identifies which client-side payment component failed.
type PortalFailureDriver string

const (
	PortalFailureDriverPlatform       PortalFailureDriver = "platform"
	PortalFailureDriverCollectJS      PortalFailureDriver = "collect_js"
	PortalFailureDriverStripeElements PortalFailureDriver = "stripe_elements"
	PortalFailureDriverStripeWallets  PortalFailureDriver = "stripe_wallets"
	PortalFailureDriverCaptcha        PortalFailureDriver = "captcha"
	PortalFailureDriverIframe         PortalFailureDriver = "iframe"
	PortalFailureDriverPage           PortalFailureDriver = "page"
)

// Valid reports whether d is a recognized portal failure driver.
func (d PortalFailureDriver) Valid() bool {
	switch d {
	case PortalFailureDriverPlatform,
		PortalFailureDriverCollectJS,
		PortalFailureDriverStripeElements,
		PortalFailureDriverStripeWallets,
		PortalFailureDriverCaptcha,
		PortalFailureDriverIframe,
		PortalFailureDriverPage:
		return true
	}
	return false
}

// ReportPortalFailureParams reports one structured client-side payment portal
// failure from billing-ui or the hosted payment page. All classification fields
// are closed enums; free-text error strings, URLs, and PII are never accepted.
type ReportPortalFailureParams struct {
	PayableID *string              `json:"payable_id,omitempty"`
	PSPID     *PSPID               `json:"psp_id,omitempty"`
	Surface   PortalFailureSurface `json:"surface"`
	Driver    PortalFailureDriver  `json:"driver"`
	Reason    PortalFailureReason  `json:"reason"`
}
