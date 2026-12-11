package handlers

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSubscriptionHistoryCoveragePermanent(t *testing.T) {
	cov := subscriptionHistoryCoverage()
	require.Zero(t, cov.RetentionDays, "subscription_changes and payment_attempts are permanent (never pruned)")
	require.Equal(t, []string{
		"subscription_transition",
		"payment_attempt",
		"provider_operation",
		"subscription_billing_change",
	}, cov.Sources)
}
