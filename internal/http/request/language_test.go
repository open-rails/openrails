package request

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPreferredLanguage(t *testing.T) {
	for header, want := range map[string]string{
		"pt-BR,pt;q=0.9":       "pt-BR",
		"de;q=0.5, fr;q=0.8":   "fr",
		"zh-Hant-TW":           "zh-TW",
		"es-419":               "es-419",
		"en":                   "en",
		"*, de;q=0.8":          "de",
		"mul, ja;q=0.5":        "ja",
		"not a tag!, it;q=0.7": "it",
		"en;q=oops, nl;q=0.4":  "nl",
		"fr;q=0, en-GB;q=0.1":  "en-GB",
		"*":                    "",
		"":                     "",
		"not a tag!":           "",
	} {
		require.Equal(t, want, PreferredLanguage(header), header)
	}
}

func TestClientBrand(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "valid slug", input: "host-two", want: "host-two"},
		{name: "normalized uppercase and spaces", input: "  Host-Three  ", want: "host-three"},
		{name: "empty", input: "", want: ""},
		{name: "invalid slug dropped", input: "bad brand!", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := WithClientBrand(context.Background(), tc.input)
			httpReq := httptest.NewRequest(http.MethodPost, "/v1/me/checkout-sessions", nil).WithContext(ctx)
			req := New(nil, httptest.NewRecorder(), httpReq, nil)
			require.Equal(t, tc.want, req.ClientBrand())
		})
	}
}
