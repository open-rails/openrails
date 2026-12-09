package operator

import (
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchants"
)

func TestCountOwnedLogicalMerchantsDeduplicatesPairedLiveAndTestBooks(t *testing.T) {
	live1 := billing.MerchantID(uuid.Must(uuid.NewV7()))
	test1 := billing.MerchantID(uuid.Must(uuid.NewV7()))
	live2 := billing.MerchantID(uuid.Must(uuid.NewV7()))
	testOnly := billing.MerchantID(uuid.Must(uuid.NewV7()))
	foreignLive := billing.MerchantID(uuid.Must(uuid.NewV7()))
	orphanTest := billing.MerchantID(uuid.Must(uuid.NewV7()))

	cases := []struct {
		name  string
		owned []merchants.DirectoryRef
		want  int
	}{
		{
			name:  "empty",
			owned: nil,
			want:  0,
		},
		{
			name: "paired live and test count as one logical merchant",
			owned: []merchants.DirectoryRef{
				{ID: live1, Slug: "acme", Environment: billing.MerchantEnvironmentLive, PairedMerchantID: &test1},
				{ID: test1, Slug: "acme", Environment: billing.MerchantEnvironmentTest, PairedMerchantID: &live1},
			},
			want: 1,
		},
		{
			name: "paired plus unpaired live plus standalone test",
			owned: []merchants.DirectoryRef{
				{ID: live1, Slug: "acme", Environment: billing.MerchantEnvironmentLive, PairedMerchantID: &test1},
				{ID: test1, Slug: "acme", Environment: billing.MerchantEnvironmentTest, PairedMerchantID: &live1},
				{ID: live2, Slug: "solo", Environment: billing.MerchantEnvironmentLive},
				{ID: testOnly, Slug: "sandbox-only", Environment: billing.MerchantEnvironmentTest},
			},
			want: 3,
		},
		{
			name: "test book whose paired live is not owned still counts as one",
			owned: []merchants.DirectoryRef{
				{ID: orphanTest, Slug: "other", Environment: billing.MerchantEnvironmentTest, PairedMerchantID: &foreignLive},
			},
			want: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := countOwnedLogicalMerchants(tc.owned); got != tc.want {
				t.Fatalf("countOwnedLogicalMerchants() = %d, want %d", got, tc.want)
			}
		})
	}
}
