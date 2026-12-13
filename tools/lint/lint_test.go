package main

import (
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzers(t *testing.T) {
	const root = "github.com/open-rails/openrails/"
	for _, c := range []struct {
		analyzer *analysis.Analyzer
		packages []string
	}{
		{clock.analyzer(), []string{root + "internal/modules/billing"}},
		{connection.analyzer(), []string{root + "internal/store", root + "cmd/tool"}},
		{pull.analyzer(), []string{root + "internal/river", root + "internal/reconcile"}},
		{logging.analyzer(), []string{root + "internal/notify", root + "internal/logx", root + "cmd/tool"}},
		{logrus.analyzer(), []string{root + "internal/legacy"}},
		{session, []string{root + "internal/sessions", root + "internal/db/gen"}},
		{subwrite, []string{
			root + "internal/subscriptionlog",
			root + "internal/subwrite",
			root + "critical/subwritecheck",
		}},
		{adapterboundary, []string{
			root + "internal/adaptercaller",
			root + "internal/rails/alpha",
			root + "internal/rails/alpha/sub",
			root + "internal/rails/nmi",
			root + "internal/rails/stripe",
			root + "internal/rails/ccbill",
			root + "internal/rails/solana",
			root + "internal/modules/solana",
			root + "internal/custodians/vaulta",
			root + "internal/custodians/vaultb",
			root + "internal/custodians/basistheory",
			root + "internal/custodians/hyperswitch",
			root + "internal/custodians/hyperswitch/hsproxy",
			root + "internal/integrations/solana/subscriptions",
			root + "internal/integrations/vault",
			root + "internal/stripemock",
			root + "internal/vaultconn",
			root + "internal/app",
			root + "internal/merchantbootstrap",
			root + "critical/adaptercheck",
		}},
		{boundary, []string{root + "internal/boundary"}},
		{networkboundary, []string{
			root + "network",
			root + "network/badnet",
			root + "internal/netbridge",
			root + "internal/modules/netcheck",
		}},
		{thinclient, []string{"github.com/open-rails/openrails"}},
		{directive, []string{root + "internal/marks"}},
	} {
		t.Run(c.analyzer.Name, func(t *testing.T) {
			analysistest.Run(t, analysistest.TestData(), c.analyzer, c.packages...)
		})
	}
	t.Run("testequal", func(t *testing.T) {
		analysistest.RunWithSuggestedFixes(t, analysistest.TestData(), testequal, "example.com/scenarios", "example.com/plain")
	})
	t.Run("eventually", func(t *testing.T) {
		analysistest.RunWithSuggestedFixes(t, analysistest.TestData(), eventually, "github.com/open-rails/openrails/critical", "example.com/waits")
	})
}
