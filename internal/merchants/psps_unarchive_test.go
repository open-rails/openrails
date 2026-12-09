package merchants

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

func TestResolvePSPUpdateDoc(t *testing.T) {
	unarchive := false
	archive := true
	rev0 := int64(0)
	rev2 := int64(2)

	missingScope := PSPScope{
		ID:          uuid.New(),
		Key:         "nmi-main",
		Rail:        "nmi",
		Environment: "test",
		AccountID:   "gw_missing_1",
		Archived:    true,
		Revision:    0,
	}

	t.Run("synthesizes missing Vault doc at CAS 0 for unarchive of non-superseded PSP", func(t *testing.T) {
		next, held, cas, hasHeldDoc, err := resolvePSPUpdateDoc(missingScope, nil, billing.UpdatePSPParams{
			Archived:         &unarchive,
			ExpectedRevision: &rev0,
		}, nil)
		require.NoError(t, err)
		require.False(t, hasHeldDoc)
		require.Equal(t, int64(0), cas)
		require.Equal(t, int64(0), held.Revision)
		require.Equal(t, "nmi", next.Rail)
		require.Equal(t, "test", next.Environment)
		require.Equal(t, "gw_missing_1", next.AccountID)
		require.True(t, next.Archived)
		require.False(t, next.TakesNewPayments)
	})

	t.Run("synthesizes missing Vault doc when expected_revision is omitted", func(t *testing.T) {
		next, _, cas, hasHeldDoc, err := resolvePSPUpdateDoc(missingScope, nil, billing.UpdatePSPParams{
			Archived: &unarchive,
		}, nil)
		require.NoError(t, err)
		require.False(t, hasHeldDoc)
		require.Equal(t, int64(0), cas)
		require.Equal(t, "gw_missing_1", next.AccountID)
	})

	t.Run("synthesizes CCBill subaccounts from observed subscriptions or defaults to 0000", func(t *testing.T) {
		ccbillScope := PSPScope{
			ID:          uuid.New(),
			Key:         "ccbill-main",
			Rail:        "ccbill",
			Environment: "live",
			AccountID:   "945280",
			Archived:    true,
			Revision:    0,
		}
		// With recorded subscription subaccounts: deduplicated and sorted, passes validatePSPDocument.
		next, _, cas, hasHeldDoc, err := resolvePSPUpdateDoc(ccbillScope, nil, billing.UpdatePSPParams{
			Archived:         &unarchive,
			ExpectedRevision: &rev0,
		}, func() ([]string, error) {
			return []string{"0002", "0001", "0002", "invalid"}, nil
		})
		require.NoError(t, err)
		require.False(t, hasHeldDoc)
		require.Equal(t, int64(0), cas)
		require.Equal(t, []string{"0001", "0002"}, next.Settings[config.CCBillSubaccountsKey])
		require.Equal(t, "0001", next.Settings[config.CCBillDefaultSubaccountKey])
		next.Archived = false
		require.NoError(t, validatePSPDocument("ccbill-main", next, merchantdocs.Set{}))

		// Without recorded subscriptions: defaults to ["0000"] and passes validatePSPDocument.
		nextDefault, _, _, _, err := resolvePSPUpdateDoc(ccbillScope, nil, billing.UpdatePSPParams{
			Archived:         &unarchive,
			ExpectedRevision: &rev0,
		}, func() ([]string, error) {
			return nil, nil
		})
		require.NoError(t, err)
		require.Equal(t, []string{"0000"}, nextDefault.Settings[config.CCBillSubaccountsKey])
		require.Equal(t, "0000", nextDefault.Settings[config.CCBillDefaultSubaccountKey])
		nextDefault.Archived = false
		require.NoError(t, validatePSPDocument("ccbill-main", nextDefault, merchantdocs.Set{}))
	})

	t.Run("refuses unarchive of missing Vault doc with nonzero expected_revision", func(t *testing.T) {
		_, _, _, _, err := resolvePSPUpdateDoc(missingScope, nil, billing.UpdatePSPParams{
			Archived:         &unarchive,
			ExpectedRevision: &rev2,
		}, nil)
		require.ErrorIs(t, err, ErrRevisionMismatch)
	})

	t.Run("refuses unarchive of superseded PSP with ErrPSPNotFound", func(t *testing.T) {
		superseded := missingScope
		superseded.Superseded = true
		_, _, _, _, err := resolvePSPUpdateDoc(superseded, nil, billing.UpdatePSPParams{
			Archived:         &unarchive,
			ExpectedRevision: &rev0,
		}, nil)
		require.ErrorIs(t, err, ErrPSPNotFound)
	})

	t.Run("refuses non-unarchive edits when Vault doc is missing", func(t *testing.T) {
		_, _, _, _, err := resolvePSPUpdateDoc(missingScope, nil, billing.UpdatePSPParams{
			Archived: &archive,
		}, nil)
		require.ErrorIs(t, err, ErrPSPNotFound)

		on := true
		_, _, _, _, err = resolvePSPUpdateDoc(missingScope, nil, billing.UpdatePSPParams{
			TakesNewPayments: &on,
		}, nil)
		require.ErrorIs(t, err, ErrPSPNotFound)
	})

	t.Run("refuses unarchive when another Vault doc already holds the key", func(t *testing.T) {
		other := map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi-main": {
				Revision: 3,
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_other",
				},
			},
		}
		_, _, _, _, err := resolvePSPUpdateDoc(missingScope, other, billing.UpdatePSPParams{
			Archived:         &unarchive,
			ExpectedRevision: &rev0,
		}, nil)
		require.ErrorIs(t, err, ErrPSPKeyTaken)
	})

	t.Run("returns cloned held doc and CAS when Vault doc matches scope revision", func(t *testing.T) {
		heldScope := missingScope
		heldScope.Revision = 4
		docs := map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi-main": {
				Revision: 4,
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_missing_1",
					Archived:    true,
					Secrets:     map[string]string{"security_key": "sec_1"},
				},
			},
		}
		next, held, cas, hasHeldDoc, err := resolvePSPUpdateDoc(heldScope, docs, billing.UpdatePSPParams{
			Archived: &unarchive,
		}, nil)
		require.NoError(t, err)
		require.True(t, hasHeldDoc)
		require.Equal(t, int64(4), cas)
		require.Equal(t, int64(4), held.Revision)
		next.Secrets["security_key"] = "mutated"
		require.Equal(t, "sec_1", held.Value.Secrets["security_key"])
	})
}
