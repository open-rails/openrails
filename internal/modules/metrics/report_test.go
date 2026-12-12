package metrics

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func TestReportCreditsSoldExcludesTestGrants(t *testing.T) {
	want := "AND NOT " + moneyutil.ExcludedTestGrant("cl.merchant_id", "cl.payment_id")
	require.Contains(t, reportCreditsSoldSQL, want)
	require.Contains(t, families[FamCreditsSold].BaseWhere, want)
}
