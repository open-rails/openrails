package productaccess

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestSameGrantTermsHandlesNilGrantReason(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)

	recorded := gen.BillingProductAccess{
		StartsAt:      start,
		GrantedEndsAt: &end,
		GrantReason:   nil,
	}

	require.True(t, sameGrantTerms(recorded, Grant{Reason: "", EndsAt: &end}),
		"nil GrantReason must not panic and must match empty Grant.Reason")
	require.False(t, sameGrantTerms(recorded, Grant{Reason: models.GrantReasonComp, EndsAt: &end}),
		"nil GrantReason must not panic and must reject non-empty Grant.Reason")

	reason := string(models.GrantReasonComp)
	recorded.GrantReason = &reason
	hours := 24
	require.True(t, sameGrantTerms(recorded, Grant{Reason: models.GrantReasonComp, Hours: &hours}))
	require.True(t, sameGrantTerms(recorded, Grant{Reason: models.GrantReasonComp, EndsAt: &end}))
	require.False(t, sameGrantTerms(recorded, Grant{Reason: models.GrantReasonStaff, EndsAt: &end}))
}
