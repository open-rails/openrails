package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseMerchantDocumentYAMLGuard(t *testing.T) {
	t.Run("accepts valid single YAML and JSON documents", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
		}{
			{"yaml", "slug: acme\ndisplay_name: Acme\n"},
			{"yaml with document markers", "---\nslug: acme\ndisplay_name: Acme\n...\n"},
			{"json", `{"slug":"acme","display_name":"Acme"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				doc, ignored, err := ParseMerchantDocument([]byte(tc.raw))
				require.NoError(t, err)
				require.Empty(t, ignored)
				require.Equal(t, "acme", doc.Slug)
				require.Equal(t, "Acme", doc.DisplayName)
			})
		}
	})

	t.Run("refuses anchors, aliases, merge keys, tags, multi-doc streams, and duplicates", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
			want string
		}{
			{
				name: "anchor and alias",
				raw:  "slug: &s acme\ndisplay_name: *s\n",
				want: "aliases, anchors, merge keys and tags",
			},
			{
				name: "merge key",
				raw:  "defaults: &d\n  display_name: Acme\nslug: acme\n<<: *d\n",
				want: "aliases, anchors, merge keys and tags",
			},
			{
				name: "explicit YAML tag",
				raw:  "slug: !!str acme\n",
				want: "aliases, anchors, merge keys and tags",
			},
			{
				name: "multiple YAML documents",
				raw:  "slug: acme\n---\nslug: other\n",
				want: "exactly one YAML document",
			},
			{
				name: "duplicate YAML keys",
				raw:  "slug: acme\nslug: other\n",
				want: "already defined",
			},
			{
				name: "duplicate nested YAML keys",
				raw:  "slug: acme\nprofile:\n  support_url: https://a.example\n  support_url: https://b.example\n",
				want: "already defined",
			},
			{
				name: "duplicate JSON keys",
				raw:  `{"slug":"acme","slug":"other"}`,
				want: "already defined",
			},
			{
				name: "empty document",
				raw:  "",
				want: "must contain",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := ParseMerchantDocument([]byte(tc.raw))
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.want)
			})
		}
	})
}

func TestParseMerchantDocumentWebhookSecretRingAndRetiring(t *testing.T) {
	t.Run("refuses Vault-only webhook_secret_ring in YAML declarations", func(t *testing.T) {
		raw := `
slug: acme
display_name: Acme
psps:
  stripe:
    rail: stripe
    account_id: acct_123
    webhook_secret_ring:
      current:
        id: sec_1
        value: whsec_curr
        hint: "…curr"
        created_at: "2026-12-08T12:00:00Z"
    secrets:
      secret_key: sk_test_123
      webhook_signing_secret: whsec_curr
`
		_, _, err := ParseMerchantDocument([]byte(raw))
		require.Error(t, err)
		require.Contains(t, err.Error(), "retiring_webhook_secrets")
	})

	t.Run("refuses removed webhook_overlap_expires_at in YAML declarations", func(t *testing.T) {
		raw := `
slug: acme
display_name: Acme
psps:
  stripe:
    rail: stripe
    account_id: acct_123
    webhook_overlap_expires_at: "2026-12-09T12:00:00Z"
    secrets:
      secret_key: sk_test_123
      webhook_signing_secret: whsec_curr
`
		_, _, err := ParseMerchantDocument([]byte(raw))
		require.Error(t, err)
		require.Contains(t, err.Error(), "retiring_webhook_secrets")
	})

	t.Run("accepts retiring_webhook_secrets with quoted and unquoted RFC3339 timestamps", func(t *testing.T) {
		raw := `
slug: acme
display_name: Acme
psps:
  stripe:
    rail: stripe
    account_id: acct_123
    retiring_webhook_secrets:
      - value: whsec_old_1
        expires_at: "2026-12-09T12:00:00Z"
      - value: whsec_old_2
        expires_at: 2026-12-10T12:00:00Z
    secrets:
      secret_key: sk_test_123
      webhook_signing_secret: whsec_curr
`
		doc, ignored, err := ParseMerchantDocument([]byte(raw))
		require.NoError(t, err)
		require.Empty(t, ignored)
		require.Len(t, doc.PSPs["stripe"].RetiringWebhookSecrets, 2)
		require.Equal(t, "whsec_old_1", doc.PSPs["stripe"].RetiringWebhookSecrets[0].Value)
		require.Equal(t, "whsec_old_2", doc.PSPs["stripe"].RetiringWebhookSecrets[1].Value)
	})
}

func TestParseMerchantDocumentCCBillAccountConsolidation(t *testing.T) {
	t.Run("accepts consolidated CCBill declaration with per-subaccount salts and datalink-only", func(t *testing.T) {
		raw := `
slug: acme
display_name: Acme
psps:
  ccbill:
    rail: ccbill
    client_accnum: "945280"
    subaccounts: ["0000", "0001"]
    default_subaccount: "0001"
    secrets:
      salt.0001: salt-one
      datalink_username: all-user
      datalink_password: secret
`
		doc, ignored, err := ParseMerchantDocument([]byte(raw))
		require.NoError(t, err)
		require.Empty(t, ignored)
		require.Equal(t, "945280", doc.PSPs["ccbill"].AccountID)
		subs, def, err := CCBillSubaccounts(doc.PSPs["ccbill"].Settings)
		require.NoError(t, err)
		require.Equal(t, []string{"0000", "0001"}, subs)
		require.Equal(t, "0001", def)
	})

	t.Run("loudly refuses retired client_subacc and datalink_account_level keys", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
			want string
		}{
			{
				name: "retired client_subacc",
				raw: `
slug: acme
display_name: Acme
psps:
  ccbill:
    rail: ccbill
    client_accnum: "945280"
    client_subacc: "0000"
`,
				want: "client_subacc",
			},
			{
				name: "retired datalink_account_level",
				raw: `
slug: acme
display_name: Acme
psps:
  ccbill:
    rail: ccbill
    client_accnum: "945280"
    subaccounts: ["0000"]
    datalink_account_level: true
`,
				want: "datalink_account_level",
			},
			{
				name: "bare secrets.salt refused",
				raw: `
slug: acme
display_name: Acme
psps:
  ccbill:
    rail: ccbill
    client_accnum: "945280"
    subaccounts: ["0000"]
    secrets:
      salt: legacy-salt
`,
				want: "salt.<subaccount>",
			},
			{
				name: "orphaned secrets.salt.<subacc> refused",
				raw: `
slug: acme
display_name: Acme
psps:
  ccbill:
    rail: ccbill
    client_accnum: "945280"
    subaccounts: ["0000"]
    secrets:
      salt.9999: orphan-salt
`,
				want: "9999",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := ParseMerchantDocument([]byte(tc.raw))
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.want)
			})
		}
	})
}
