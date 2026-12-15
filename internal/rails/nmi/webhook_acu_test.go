package nmi

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestUpdaterSnapshot(t *testing.T) {
	psp := uuid.New()
	vault, entry := "vault", "entry"
	before := gen.BillingPaymentMethod{ID: uuid.New(), PspID: &psp, RailCustomerRef: &vault, RailMethodRef: &entry, Version: 1}
	matches, err := checkUpdaterSnapshot(before, before)
	require.NoError(t, err)
	require.True(t, matches)

	current := before
	current.Version++
	matches, err = checkUpdaterSnapshot(before, current)
	require.ErrorContains(t, err, "changed during the vault read")
	require.False(t, matches)

	for _, tc := range []struct {
		name   string
		change func(*gen.BillingPaymentMethod)
	}{
		{"vault", func(m *gen.BillingPaymentMethod) { other := "other vault"; m.RailCustomerRef = &other }},
		{"entry", func(m *gen.BillingPaymentMethod) { other := "other entry"; m.RailMethodRef = &other }},
		{"PSP", func(m *gen.BillingPaymentMethod) { other := uuid.New(); m.PspID = &other }},
		{"erasure", func(m *gen.BillingPaymentMethod) { operation := uuid.New(); m.ErasureOperationID = &operation }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			moved := current
			tc.change(&moved)
			matches, err := checkUpdaterSnapshot(before, moved)
			require.NoError(t, err, "an obsolete handle needs no retry")
			require.False(t, matches)
		})
	}
}
