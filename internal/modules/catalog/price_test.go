package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"

	catalogwire "github.com/open-rails/openrails/catalog"
)

func TestRecurringPriceRequiresUniqueOwnership(t *testing.T) {
	require.NoError(t, validateRecurringOwnership(""))
	require.NoError(t, validateRecurringOwnership(catalogwire.OwnershipUnique))
	require.ErrorContains(t, validateRecurringOwnership(catalogwire.OwnershipConsumable), "recurring price requires unique product ownership")
}
