package billing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPortalFailureEnumsValid(t *testing.T) {
	for _, r := range []PortalFailureReason{
		PortalFailureIframeLoadTimeout,
		PortalFailurePageBootFailed,
		PortalFailureCSPBlocked,
		PortalFailureElementsScriptFailed,
		PortalFailureElementsMountTimeout,
		PortalFailureElementsMountFailed,
		PortalFailureTokenizationFailed,
		PortalFailureCaptchaFailed,
	} {
		require.True(t, r.Valid(), "reason %q", r)
	}
	require.False(t, PortalFailureReason("").Valid())
	require.False(t, PortalFailureReason("arbitrary_error").Valid())

	for _, s := range []PortalFailureSurface{
		PortalFailureSurfaceDirect,
		PortalFailureSurfacePayURL,
		PortalFailureSurfaceEmbedded,
	} {
		require.True(t, s.Valid(), "surface %q", s)
	}
	require.False(t, PortalFailureSurface("").Valid())
	require.False(t, PortalFailureSurface("other").Valid())

	for _, d := range []PortalFailureDriver{
		PortalFailureDriverPlatform,
		PortalFailureDriverCollectJS,
		PortalFailureDriverStripeElements,
		PortalFailureDriverStripeWallets,
		PortalFailureDriverCaptcha,
		PortalFailureDriverIframe,
		PortalFailureDriverPage,
	} {
		require.True(t, d.Valid(), "driver %q", d)
	}
	require.False(t, PortalFailureDriver("").Valid())
	require.False(t, PortalFailureDriver("unknown").Valid())
}
