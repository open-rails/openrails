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
