package routes

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	auth "github.com/open-rails/authkit/auth"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

type recordHandler struct {
	records []slog.Record
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

func TestGateDPoPNonceRefusal(t *testing.T) {
	route := Route{Method: GET, Path: "/v1/access", Group: Admin, Auth: AuthSignedIn}

	run := func(authErr error) (*httptest.ResponseRecorder, []slog.Record) {
		logs := &recordHandler{}
		logger := slog.New(logs)
		a := authFunc(func(*http.Request) (billingauth.Verified, error) {
			return nil, authErr
		})
		mw := verify(route, a)
		handler := mw(func(r *httprequest.Request) {
			t.Fatal("handler must not run on auth failure")
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(GET, "/v1/access", nil)
		req.Header.Set("Authorization", "DPoP eyJ.token.sig")
		r := httprequest.New(logger, rec, req, nil)
		handler(r)
		return rec, logs.records
	}

	t.Run("DPoP nonce challenge returns use_dpop_nonce and logs at debug", func(t *testing.T) {
		hdr := make(http.Header)
		hdr.Set("DPoP-Nonce", "fresh-nonce-abc")
		hdr.Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
		rec, records := run(&auth.Challenge{
			Err:    auth.ErrSenderProofRequired,
			Header: hdr,
		})

		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Equal(t, "fresh-nonce-abc", rec.Header().Get("DPoP-Nonce"))
		require.Contains(t, rec.Header().Get("WWW-Authenticate"), "use_dpop_nonce")

		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, string(billing.CodeUseDPoPNonce), body.Error.Code)
		require.Equal(t, "A fresh DPoP nonce is required; retry with the DPoP-Nonce header.", body.Error.Message)

		require.NotEmpty(t, records)
		require.Equal(t, slog.LevelDebug, records[0].Level)
		require.Contains(t, records[0].Message, "dpop nonce challenge")
	})

	t.Run("sender proof required without nonce keeps authentication_required with clear message", func(t *testing.T) {
		rec, records := run(auth.ErrSenderProofRequired)

		require.Equal(t, http.StatusUnauthorized, rec.Code)
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, string(billing.CodeAuthenticationRequired), body.Error.Code)
		require.Equal(t, "A valid DPoP sender proof is required.", body.Error.Message)

		require.NotEmpty(t, records)
		require.Equal(t, slog.LevelInfo, records[0].Level)
		require.Contains(t, records[0].Message, "route gate refused")
	})

	t.Run("unauthenticated keeps default message", func(t *testing.T) {
		rec, records := run(auth.ErrUnauthenticated)

		require.Equal(t, http.StatusUnauthorized, rec.Code)
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, string(billing.CodeAuthenticationRequired), body.Error.Code)
		require.Equal(t, "No valid credential was presented.", body.Error.Message)

		require.NotEmpty(t, records)
		require.Equal(t, slog.LevelInfo, records[0].Level)
		require.Contains(t, records[0].Message, "route gate refused")
	})
}
