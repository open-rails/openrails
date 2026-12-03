//go:build integration

package critical_test

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// cardRecord is a stored card's change record as its row holds it.
type cardRecord struct {
	Version           int64
	ChangedAt         *time.Time
	Source            *string
	UpdatedAt         time.Time
	Last4             *string
	ExpMonth, ExpYear *int16
	ContactCardholder *time.Time
}

func readCardRecord(t *testing.T, a *authorityWorld, id billing.PaymentMethodID) cardRecord {
	t.Helper()
	var r cardRecord
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT version, card_changed_at, card_change_source, updated_at, card_last4, card_exp_month, card_exp_year, contact_cardholder_at FROM "+
		pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), id.UUID()).
		Scan(&r.Version, &r.ChangedAt, &r.Source, &r.UpdatedAt, &r.Last4, &r.ExpMonth, &r.ExpYear, &r.ContactCardholder))
	return r
}

// subscriptionChanges are the changes a subscription's history records.
func subscriptionChanges(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) []billing.SubscriptionHistoryChange {
	t.Helper()
	history, err := invoke[*billing.SubscriptionHistory](t.Context(), a.alpha, "GetSubscriptionHistory", sub, billing.PageRequest{Limit: 100})
	require.NoError(t, err)
	var out []billing.SubscriptionHistoryChange
	for _, e := range history.Events.Items {
		if e.Change != nil {
			out = append(out, *e.Change)
		}
	}
	return out
}

// awaitCardUpdates waits until every queued NMI card update has run and at
// least n have completed.
func awaitCardUpdates(t *testing.T, fleet *river.Client[pgx.Tx], n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		open, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.nmi_card_update").
			States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled))
		require.NoError(t, err)
		done, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.nmi_card_update").States(rivertype.JobStateCompleted))
		require.NoError(t, err)
		return len(open.Jobs) == 0 && len(done.Jobs) >= n
	}, 20*time.Second, 20*time.Millisecond, "the vault reads the updater queued run")
}

// startCardFleet starts the workers with periodic work paused.
func startCardFleet(t *testing.T, a *authorityWorld) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := hostFleet(t, a.world)
	fleet.PeriodicJobs().Clear()
	require.NoError(t, a.engine.Start(t.Context()))
	require.NoError(t, fleet.Start(t.Context()))
	return fleet
}

// nmiAdvisoryPull runs alpha's NMI provider pull from since in advisory mode:
// it records findings and their proposals and writes nothing else.
func nmiAdvisoryPull(t *testing.T, a *authorityWorld, since time.Time) {
	t.Helper()
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	psp := psps.Items[0]
	client, err := nmi.NewAccountClient(slog.Default(), a.alpha.MerchantID().UUID(), psp.ID.UUID(), psp.GatewayID, &config.NMIProviderSettings{SecurityKey: "critical-nmi-key", Environment: config.EnvironmentTest})
	require.NoError(t, err)
	client.ReadOnly = true
	client.UseTransport(a.deps.NMITransport)
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	engine := reconcile.NewEngine(database, embedded.Graph(a.engine).Config, nil, map[reconcile.Provider]reconcile.RailFetcher{reconcile.ProviderNMI: reconcile.NewNMIFetcher(client)}, nil)
	engine.Now = a.clock.Now
	binding := reconcile.PSPBinding{ID: psp.ID.UUID(), Rail: "nmi", AccountID: psp.GatewayID}
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		_, err := engine.Run(ctx, reconcile.RunParams{Mode: reconcile.ModeAdvisory, Providers: []reconcile.Provider{reconcile.ProviderNMI},
			PSPs: map[reconcile.Provider]reconcile.PSPBinding{reconcile.ProviderNMI: binding}, Since: since, Until: a.clock.Now()})
		return err
	}))
}

// A saved card is one row changed in place: each change sets the card, when
// it changed and who reported it, and counts a version that decisions
// computed on the card compare.
func TestCardChanges(t *testing.T) {
	t.Run("OR-J12-S86/an-updater-change-sets-the-card-its-time-source-and-version-and-a-replay-changes-nothing", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		require.NotNil(t, sub.PaymentMethodID)
		fleet := startCardFleet(t, a)
		before := readCardRecord(t, a, *sub.PaymentMethodID)
		changes := len(subscriptionChanges(t, a, sub.ID))

		vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
		reissue := nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID, Last4: "1881", Exp: "0931"}
		summary := runAccountUpdater(t, a, p, nmimock.ACUUpdated, reissue)
		awaitCardUpdates(t, fleet, 1)
		after := readCardRecord(t, a, *sub.PaymentMethodID)
		require.Equal(t, "1881", *after.Last4, "the card takes the vault's reissue")
		require.EqualValues(t, 9, *after.ExpMonth)
		require.EqualValues(t, 2031, *after.ExpYear)
		require.Equal(t, before.Version+1, after.Version, "the change is one version")
		require.NotNil(t, after.ChangedAt)
		require.Equal(t, after.UpdatedAt, *after.ChangedAt, "the row records when the card changed")
		require.Equal(t, "nmi_acu", *after.Source, "and who reported it")
		require.Len(t, subscriptionChanges(t, a, sub.ID), changes, "the subscription still renews on the same card: its history records nothing")

		// The same notice again, then NMI reporting the same card under a new
		// one: neither changes anything.
		deliverACU(t, a, summary)
		runAccountUpdater(t, a, p, nmimock.ACUUpdated, reissue)
		awaitCardUpdates(t, fleet, 2)
		require.Equal(t, after, readCardRecord(t, a, *sub.PaymentMethodID), "a replayed notice changes nothing")
		require.Len(t, subscriptionChanges(t, a, sub.ID), changes, "and records nothing")
	})

	t.Run("OR-J12-S87/a-proposal-computed-before-a-card-change-is-superseded-after-it", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		require.NotNil(t, sub.PaymentMethodID)
		saved := readCardRecord(t, a, *sub.PaymentMethodID)
		require.Equal(t, "4242", *saved.Last4)

		// NMI now holds another card than OpenRails: an advisory pull
		// proposes taking it, computed against the card's version.
		vault := p.core.Schedule(*sub.RailSubscriptionID).Vault
		p.core.EditVault(vault, func(v *nmimock.Vault) { v.Card.Last4, v.Card.Exp = "1881", "0931" })
		nmiAdvisoryPull(t, a, sub.CurrentPeriodStartsAt.Add(-time.Hour))
		proposals, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "pull.payment_method.mismatch"})
		require.NoError(t, err)
		i := slices.IndexFunc(proposals.Items, func(f billing.Finding) bool {
			return f.Change != nil && f.Change.Kind == billing.ChangeUpdateCard
		})
		require.GreaterOrEqual(t, i, 0, "the pull proposes the vault's card")
		proposal := proposals.Items[i]
		require.NotNil(t, proposal.Change.Basis.CardVersion)
		require.Equal(t, saved.Version, *proposal.Change.Basis.CardVersion, "computed against the card as it stands")

		// The issuer asks for the cardholder: the card's facts stay, its
		// version moves.
		startCardFleet(t, a)
		runAccountUpdater(t, a, p, nmimock.ACUContactCustomer, nmimock.ACUCard{Schedule: *sub.RailSubscriptionID})
		advised := readCardRecord(t, a, *sub.PaymentMethodID)
		require.NotNil(t, advised.ContactCardholder)
		require.Equal(t, "4242", *advised.Last4)
		require.Equal(t, saved.Version+1, advised.Version)
		require.Equal(t, saved.ChangedAt, advised.ChangedAt, "an advice is no change to the card")

		approved, err := invoke[*billing.ProposalResults](t.Context(), a.alpha, "ApproveProposals", "stale-update-card", billing.ApproveProposalsParams{IDs: []billing.FindingID{proposal.ID}, Notes: "Take the provider's card"})
		require.NoError(t, err)
		require.Len(t, approved.Data, 1)
		require.Equal(t, billing.ProposalSuperseded, approved.Data[0].Outcome, "%+v", approved.Data[0])
		require.Equal(t, advised, readCardRecord(t, a, *sub.PaymentMethodID), "the stale proposal writes nothing")
	})

	t.Run("OR-J12-S88/a-renewal-an-updated-card-recovers-is-attributed-to-the-updated-card", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
		p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Declined, s.DeclineText = "223", "Expired card" })
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		a.clock.Advance(due.Sub(a.clock.Now()) + time.Hour)
		fleet := startCardFleet(t, a)
		convergeNMISubscription(t, a, fleet, sub)
		require.Equal(t, billing.DeclineExpiredCard, awaitAttempt(t, a, sub.ID, "rebill").Reason)
		subscriptionState(t, a, sub.ID, "awaiting_method")

		vault := p.core.Vault(p.core.Schedule(*sub.RailSubscriptionID).Vault)
		runAccountUpdater(t, a, p, nmimock.ACUUpdated, nmimock.ACUCard{Vault: vault.ID, BillingID: vault.BillingID, Last4: "1881", Exp: "0931"})
		awaitCardUpdates(t, fleet, 1)
		subscriptionState(t, a, sub.ID, "past_due")
		a.clock.Advance(time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionActive && current.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 20*time.Millisecond, "the retry on the reissued card collects the renewal")

		renewals, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.NotEmpty(t, renewals.Items)
		require.Equal(t, "declined", renewals.Items[0].FirstOutcome)
		require.Equal(t, "updated_card", renewals.Items[0].RecoveredBy, "the card changed between the decline and the retry")
		window := &billing.MetricsRange{From: due.Add(-48 * time.Hour).Format(time.DateOnly), To: due.Add(24 * time.Hour).Format(time.DateOnly)}
		require.Equal(t, map[string]int64{"updated_card": 1}, split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"rebills"},
			By: []string{"recovered_by"}, Range: window}), "recovered_by", "rebills"), "the rebill metrics attribute it alike")
	})
}
