package catalogrules

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

func TestDeriveOwnershipEnforcesUniqueOnRecurring(t *testing.T) {
	recurring := []OwnershipPrice{{Recurring: true, AccessDuration: true}}
	for _, declared := range []catalog.Ownership{"", catalog.OwnershipUnique, catalog.OwnershipConsumable, catalog.OwnershipExtend} {
		require.Equal(t, catalog.OwnershipUnique, DeriveOwnership(declared, false, recurring))
		require.Equal(t, catalog.OwnershipUnique, DeriveOwnership(declared, true, recurring))
	}

	// Non-recurring products preserve declared and derived ownership rules.
	oneTimePass := []OwnershipPrice{{Recurring: false, AccessDuration: true}}
	require.Equal(t, catalog.OwnershipConsumable, DeriveOwnership(catalog.OwnershipConsumable, false, oneTimePass))
	require.Equal(t, catalog.OwnershipExtend, DeriveOwnership("", false, oneTimePass))
	require.Equal(t, catalog.OwnershipConsumable, DeriveOwnership("", true, []OwnershipPrice{{Recurring: false}}))
	require.Equal(t, catalog.OwnershipUnique, DeriveOwnership("", false, []OwnershipPrice{{Recurring: false}}))
}
