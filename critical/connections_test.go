//go:build integration

package critical_test

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// A PSP says what its configuration lets it do, and its connection what
// reaches it from its provider.
func TestConnections(t *testing.T) {
	t.Run("OR-J06-S120/a-psp-says-what-its-configuration-lets-it-do-and-its-connection-what-reaches-it", func(t *testing.T) {
		h := newHeldWorld(t)
		remote := h.a.alphaRemote
		psp := func() billing.PSP {
			psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), remote, "ListPSPs", billing.PSPListParams{})
			require.NoError(t, err)
			for _, p := range psps.Items {
				if p.Key == "nmi" {
					return p
				}
			}
			t.Fatal("no nmi PSP")
			return billing.PSP{}
		}
		connection := func() billing.Connection {
			page, err := invoke[*billing.ListPage[billing.Connection]](t.Context(), remote, "ListConnections")
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			return page.Items[0]
		}

		// Its credentials set and accepted: active. Which credentials it needs
		// is said; removed previous-secret slots are absent.
		p := psp()
		require.Equal(t, billing.PSPStatusActive, p.Status)
		require.Nil(t, p.StatusReason)
		require.True(t, p.Credentials["security_key"].Required)
		require.False(t, p.Credentials["webhook_signing_secret"].Required)
		require.NotContains(t, p.Credentials, "webhook_signing_secret_previous")

		// No webhook yet, none refused, nothing waiting for a read.
		c := connection()
		require.Equal(t, "nmi", c.PSP.Key)
		require.Equal(t, billing.PSPStatusActive, c.PSP.Status)
		require.Nil(t, c.Webhooks.LastReceivedAt)
		require.Zero(t, c.Webhooks.Errors)
		require.Zero(t, c.Reads.Queued)

		// A webhook whose signature fails is counted, and is not liveness.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.a.server.URL+"/v1/webhooks/nmi/critical-gateway",
			bytes.NewReader([]byte(`{"event_id":"evt_forged","event_type":"transaction.sale.success","event_body":{"merchant":{"id":"critical-gateway"}}}`)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Webhook-Signature", "t=1,s=00")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		require.GreaterOrEqual(t, res.StatusCode, 400, "a forged webhook is refused")
		eventually(t, func() bool { c = connection(); return c.Webhooks.Errors == 1 }, 20*time.Second, 50*time.Millisecond,
			"a refused webhook is counted within a flush")
		require.Nil(t, c.Webhooks.LastReceivedAt)
		require.False(t, c.Webhooks.ErrorsSince.After(h.a.clock.Now()))

		// Its security key gone: not configured, naming what is missing.
		h.putPSP(t, false)
		h.announce(t)
		eventually(t, func() bool { return h.keyConfigured(t) == 0 }, 20*time.Second, 50*time.Millisecond)
		p = psp()
		require.Equal(t, billing.PSPStatusNotConfigured, p.Status)
		require.NotNil(t, p.StatusReason)
		require.Equal(t, "security_key", *p.StatusReason)
		require.Equal(t, billing.PSPStatusNotConfigured, connection().PSP.Status)

		// The console's Connections page says it in the merchant's words.
		staff := consoleStaff(t, h.a, "console-connections", billing.MerchantConfigRead)
		counts := consoleBrowser(t, h.a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil,
			"console-connections-say-what-holds-each-account")
		require.NotZero(t, counts["GET /v1/connections"])
		require.Empty(t, writes(counts), "reading connections writes nothing")
	})
}
