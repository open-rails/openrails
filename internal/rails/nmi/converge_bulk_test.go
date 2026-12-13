package nmi

import (
	"testing"

	"github.com/stretchr/testify/require"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
)

func TestConvergeContextBulkClassification(t *testing.T) {
	require.True(t, nmiint.IsBulk(convergeContext(t.Context(), "")), "background roster-gap converge must use bulk NMI pacing")
	require.True(t, nmiint.IsBulk(convergeContext(t.Context(), "   ")), "blank event type must use bulk NMI pacing")
	require.False(t, nmiint.IsBulk(convergeContext(t.Context(), "recurring.subscription.update")), "live webhook converge must keep live NMI pacing")
}
