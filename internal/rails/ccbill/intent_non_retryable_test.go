package ccbill

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/intents"
)

func TestCCBillDenialExhaustedBoundsRetries(t *testing.T) {
	require.False(t, ccbillDenialExhausted(0))
	require.False(t, ccbillDenialExhausted(1))
	require.False(t, ccbillDenialExhausted(2))
	require.True(t, ccbillDenialExhausted(3))
	require.True(t, ccbillDenialExhausted(4))
}

func TestCCBillCancelClassifyErrorPermanentRefusalAndAuthBounds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// subscriptionStatus=2 means active/rebilling at CCBill.
		_, _ = io.WriteString(w, "<results><subscriptionStatus>2</subscriptionStatus></results>")
	}))
	t.Cleanup(srv.Close)

	dl := ccbillint.NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "dl-user",
		DatalinkPassword: "dl-password",
		Environment:      billing.EnvironmentSandbox,
	})
	dl.BaseURL = srv.URL
	dl.LoopbackFixture = true

	adapter := NewCCBillCancelAdapter(nil, nil, nil, srv.URL, ccbillint.Pacing{})
	intent := gen.BillingAction{ID: uuid.New(), Attempts: 1}

	t.Run("ErrCancelRejected while still rebilling fails terminally instead of Ambiguous ping-pong", func(t *testing.T) {
		out := adapter.classifyCancelError(t.Context(), dl, intent, "0123456789", "0001", fmt.Errorf("%w: results=0", ccbillint.ErrCancelRejected))
		require.Equal(t, intents.OutcomeTerminal, out.Class)
	})

	t.Run("ErrDataLinkIndeterminate (-7) stays Ambiguous for verification", func(t *testing.T) {
		out := adapter.classifyCancelError(t.Context(), dl, intent, "0123456789", "0001", ccbillint.ErrDataLinkIndeterminate)
		require.Equal(t, intents.OutcomeAmbiguous, out.Class)
	})

	t.Run("ErrDataLinkAuth enforces bounded denial", func(t *testing.T) {
		outRetry := adapter.classifyCancelError(t.Context(), dl, gen.BillingAction{ID: uuid.New(), Attempts: 1}, "0123456789", "0001", ccbillint.ErrDataLinkAuth)
		require.Equal(t, intents.OutcomeRetryable, outRetry.Class)

		outTerm := adapter.classifyCancelError(t.Context(), dl, gen.BillingAction{ID: uuid.New(), Attempts: ccbillDenialMaxAttempts}, "0123456789", "0001", ccbillint.ErrDataLinkAuth)
		require.Equal(t, intents.OutcomeTerminal, outTerm.Class)
	})
}
