//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
)

func TestNMIRetryAcrossPeriodBoundary(t *testing.T) {
	t.Run("OR-J16-S240/a-gateway-outage-outlasts-an-engine-renewal-retry", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.MerchantSettings.DunningPolicy = &billing.DunningPolicy{AccessDuringDunning: billing.DunningAccessSuspend}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		invoice, retryAt, declined := declineEngineRenewalForExpiry(t, a, p, sub)
		sales := len(p.charges())
		recoveryAt := invoice.Renewal.PeriodEndsAt.Add(48 * time.Hour)
		p.core.SetOutage(recoveryAt)
		fleet := quietFleet(t, a.world)

		retry := stageEngineRetryForExpiry(t, a, fleet, invoice, retryAt, declined)
		require.True(t, p.core.InOutage())
		require.Contains(t, []string{intents.StatusPending, intents.StatusFailedRetryable}, retry.Status)
		require.Len(t, p.charges(), sales)

		a.clock.advanceTo(recoveryAt)
		require.False(t, p.core.InOutage())
		runRenewalRecoveryPasses(t, fleet)
		finished := readRenewalAction(t, a, retry.ID)
		require.Equal(t, intents.StatusFailedTerminal, finished.Status)
		require.Nil(t, finished.SentAttempt)
		require.Empty(t, intents.EvidenceString(finished, "submitted_at"))
		require.Len(t, p.charges(), sales, "recovery must leave the expired sale unsent")
		assertRenewalHasNextStep(t, a, sub.ID, invoice.ID, false, "nmi:engine")
	})

	t.Run("OR-J12-S260/arming-an-import-after-its-unsent-nmi-rebill-expires", func(t *testing.T) {
		a, p := newNMIWorld(t)
		limited := ops.ProviderWritesLimited
		setMerchantControls(t, a, &limited, nil, "hold provider rebills during cutover")
		sub := nmiMembershipOn(t, a, p, catalog.Field[int]{})
		schedule := *sub.RailSubscriptionID
		p.core.EditVault(p.core.Schedule(schedule).Vault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
		fleet := quietFleet(t, a.world)
		observeDeclines := func(want int) {
			t.Helper()
			sales := p.core.RunDue()
			require.Len(t, sales, want)
			for _, sale := range sales {
				require.Equal(t, "202", sale.Declined)
			}
			require.NoError(t, p.persist(t.Context()))
		}
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(25 * time.Hour))
		observeDeclines(1)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		declined := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, declined.Dunning)
		require.NotNil(t, declined.Dunning.InvoiceID)
		require.NotNil(t, declined.Dunning.NextRetryAt)
		if retryAt := *declined.Dunning.NextRetryAt; retryAt.After(a.clock.Now()) {
			a.clock.advanceTo(retryAt)
		}
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		pending := opsOf(t, a.world, "manual_rebill")
		require.Len(t, pending, 1)
		retry := readRenewalAction(t, a, pending[0].ID)
		require.NotNil(t, retry.InvoiceID)
		same(t, declined.Dunning.InvoiceID.UUID(), *retry.InvoiceID)
		require.Equal(t, intents.StatusPending, retry.Status)
		require.NotNil(t, retry.BlockedBy)
		require.Nil(t, retry.SentAttempt)
		require.NotNil(t, retry.ExpiresAt)
		accepted, err := a.alpha.Invoices().Get(t.Context(), *declined.Dunning.InvoiceID)
		require.NoError(t, err)
		require.NotNil(t, accepted.Renewal)
		charges := len(p.charges())

		// NMI keeps billing while OpenRails misses three weekly passes.
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(3*7*24*time.Hour + 25*time.Hour))
		require.True(t, a.clock.Now().After(*retry.ExpiresAt))
		require.True(t, a.clock.Now().After(accepted.Renewal.PeriodEndsAt))
		observeDeclines(3)
		full := ops.ProviderWritesFull
		setMerchantControls(t, a, &full, nil, "arm provider writes after cutover")
		settleOperations(t, fleet)
		convergeNMISubscription(t, a, fleet, sub)
		runRenewalRecoveryPasses(t, fleet)

		finished := readRenewalAction(t, a, retry.ID)
		t.Logf("expired manual rebill status after arming: %s", finished.Status)
		require.Nil(t, finished.SentAttempt, "the missed period's accepted retry must never send")
		require.Empty(t, intents.EvidenceString(finished, "submitted_at"))
		require.LessOrEqual(t, len(p.charges()), charges+1, "at most one recovery sale for the latest decline")
		assertRenewalHasNextStep(t, a, sub.ID, accepted.ID, true, "nmi:member")
	})

	t.Run("OR-J16-S241/an-unsent-engine-retry-expires-on-a-credential-hold", func(t *testing.T) {
		h := newHeldWorld(t)
		h.takeNewPayments(t)
		a, p := h.a, h.p
		sub := nmiEngineMembershipOn(t, a, p, 7*24)
		invoice, retryAt, declined := declineEngineRenewalForExpiry(t, a, p, sub)
		sales := len(p.charges())
		refuseNMI(p.core, "critical-nmi-key")
		fleet := quietFleet(t, a.world, 1)

		retry := stageEngineRetryForExpiry(t, a, fleet, invoice, retryAt, declined)
		require.Equal(t, intents.StatusPending, retry.Status)
		require.NotNil(t, retry.BlockedBy)
		hold := billing.IncidentID(*retry.BlockedBy)
		f := incidentByID(t, a.alpha, hold)
		require.Equal(t, incidents.HoldPSPCredentials, f.Type)
		require.Len(t, p.charges(), sales)

		a.clock.advanceTo(invoice.Renewal.PeriodEndsAt.Add(48 * time.Hour))
		h.putPSPKey(t, "critical-nmi-key-rotated")
		h.announce(t)
		eventually(t, func() bool { return incidentClosed(t, a.alpha, hold) }, 20*time.Second, 50*time.Millisecond, "credential rotation releases the hold")
		runRenewalRecoveryPasses(t, fleet)
		finished := readRenewalAction(t, a, retry.ID)
		require.Equal(t, intents.StatusFailedTerminal, finished.Status)
		require.Nil(t, finished.SentAttempt)
		require.Empty(t, intents.EvidenceString(finished, "submitted_at"))
		require.Len(t, p.charges(), sales, "a new key must leave the expired sale unsent")
		assertRenewalHasNextStep(t, a, sub.ID, invoice.ID, true, "nmi:engine")
		stalled := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalExpired, "")
		require.Len(t, stalled, 1)
		require.Equal(t, []string{incidents.RenewalPeriodKey(sub.ID.UUID(), *sub.CurrentPeriodEndsAt)}, incidentItems(t, a.alpha, stalled[0].ID))
		require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(finished))
		require.Equal(t, intents.NonexecutionRenewalExpired, intents.EvidenceString(finished, "not_executed_code"))

		rt := internalengine.Graph(a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			_, err := rt.SubscriptionLifecycleService.ReprojectAndSync(ctx, nil, sub.ID.UUID(), a.clock.Now(), subscriptions.ReprojectOptions{})
			return err
		}))
		current := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, current.Dunning)
		require.Nil(t, current.Dunning.NextRetryAt, "replaying the decline keeps the expired retry cleared")
		staff := consoleStaff(t, a, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw := actOn(t, a, staff, stalled[0].ID, incidents.ActionEndSubscription, billing.IncidentActionParams{Reason: "end the unpaid membership", Expect: ptr(1)})
		require.Equal(t, http.StatusOK, status, string(raw))
		subscriptionState(t, a, sub.ID, "ended")
		require.Empty(t, incidentItems(t, a.alpha, stalled[0].ID))
		require.Len(t, p.charges(), sales)
	})

	t.Run("OR-J16-S242/a-possibly-dispatched-retry-verifies-across-the-period-boundary", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		invoice, retryAt, declined := declineEngineRenewalForExpiry(t, a, p, sub)
		sales, approvals := len(p.charges()), approvedSales(p, "4242")
		p.core.DropSaleResponses(1)
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(retryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		retry := engineRetryForExpiry(t, a, invoice, declined)
		require.Equal(t, intents.StatusUnknownNeedsVerify, retry.Status)
		require.NotEmpty(t, intents.EvidenceString(retry, "submitted_at"))
		require.Len(t, p.charges(), sales+1)
		require.Equal(t, approvals+1, approvedSales(p, "4242"))

		p.core.SetOutage(invoice.Renewal.PeriodEndsAt.Add(72 * time.Hour))
		a.clock.advanceTo(invoice.Renewal.PeriodEndsAt.Add(48 * time.Hour))
		runRenewalRecoveryPasses(t, fleet)
		fenced := verifyOperation(t, a.world, retry.ID)
		require.Equal(t, intents.StatusUnknownNeedsVerify, fenced.Status)
		require.NotEmpty(t, intents.EvidenceString(fenced, "submitted_at"))
		require.Len(t, opsOf(t, a.world, "subscription_collection"), 2)
		require.Len(t, p.charges(), sales+1)

		// The now-due following cycle is held independently of verification.
		limited := ops.ProviderWritesLimited
		setMerchantControls(t, a, &limited, nil, "hold new renewals during receipt recovery")
		p.core.ClearOutage()
		verified := verifyOperation(t, a.world, retry.ID)
		require.Equal(t, intents.StatusSucceeded, verified.Status)
		settleOperations(t, fleet)
		paid, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{InvoiceID: invoice.ID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
		require.Equal(t, intents.EvidenceString(verified, "transaction_id"), payments.Items[0].TransactionID)
		require.Len(t, p.charges(), sales+1, "verification books the existing sale exactly once")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, "", ""))
	})
}

func declineEngineRenewalForExpiry(t *testing.T, a *authorityWorld, p *nmiJournal, sub *billing.Subscription) (billing.Invoice, time.Time, uuid.UUID) {
	t.Helper()
	p.core.SetDecline("4242", "202")
	first := executeEngineRenewal(t, a, sub)
	require.Equal(t, intents.StatusFailedTerminal, first.Status)
	current := subscriptionState(t, a, sub.ID, "past_due")
	require.NotNil(t, current.Dunning)
	require.NotNil(t, current.Dunning.NextRetryAt)
	invoice := renewalInvoice(t, a, sub.ID, *sub.CurrentPeriodEndsAt)
	require.Equal(t, billing.InvoiceOpen, invoice.Status)
	require.True(t, current.Dunning.NextRetryAt.Before(invoice.Renewal.PeriodEndsAt))
	p.core.SetDecline("4242", "")
	return invoice, *current.Dunning.NextRetryAt, first.ID
}

func stageEngineRetryForExpiry(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], invoice billing.Invoice, retryAt time.Time, declined uuid.UUID) gen.BillingAction {
	t.Helper()
	a.clock.advanceTo(retryAt)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	settleOperations(t, fleet)
	retry := engineRetryForExpiry(t, a, invoice, declined)
	require.Nil(t, retry.SentAttempt)
	require.Empty(t, intents.EvidenceString(retry, "submitted_at"))
	return retry
}

func engineRetryForExpiry(t *testing.T, a *authorityWorld, invoice billing.Invoice, declined uuid.UUID) gen.BillingAction {
	t.Helper()
	actions := opsOf(t, a.world, "subscription_collection")
	require.Len(t, actions, 2, "one decline and one accepted engine retry")
	var retries []waitingOp
	for _, action := range actions {
		if action.ID != declined {
			retries = append(retries, action)
		}
	}
	require.Len(t, retries, 1, "retry distinct from declined action %s among %+v", declined, actions)
	retry := readRenewalAction(t, a, retries[0].ID)
	require.NotNil(t, retry.InvoiceID)
	same(t, invoice.ID.UUID(), *retry.InvoiceID)
	return retry
}

func readRenewalAction(t *testing.T, a *authorityWorld, id uuid.UUID) gen.BillingAction {
	t.Helper()
	rt := internalengine.Graph(a.engine).Runtime
	var row gen.BillingAction
	require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		var err error
		row, err = intents.NewStore(rt.DB).Get(ctx, id)
		return err
	}))
	return row
}

func runRenewalRecoveryPasses(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	for range 2 {
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
	}
}

func assertRenewalHasNextStep(t *testing.T, a *authorityWorld, id billing.SubscriptionID, accepted billing.InvoiceID, keepAccess bool, entitlement string) {
	t.Helper()
	sub, err := a.alpha.Subscriptions().Get(t.Context(), id)
	require.NoError(t, err)
	invoice, err := a.alpha.Invoices().Get(t.Context(), accepted)
	require.NoError(t, err)
	access := entitled(t, a.alpha, sub.CustomerID, entitlement)
	if sub.Status == billing.SubscriptionEnded {
		require.NotNil(t, sub.EndReason)
		require.Equal(t, billing.EndReasonDunningExhausted, *sub.EndReason)
		require.False(t, access)
		return
	}
	require.Equal(t, keepAccess, access, "the unpaid member's access follows the merchant's dunning policy")
	if sub.Dunning != nil && sub.Dunning.InvoiceID != nil && sub.Dunning.NextRetryAt != nil && !sub.Dunning.Paused {
		// A fresh provider decline can hand collection over to the next cycle.
		current, err := a.alpha.Invoices().Get(t.Context(), *sub.Dunning.InvoiceID)
		require.NoError(t, err)
		at := *sub.Dunning.NextRetryAt
		beforeBoundary := current.Renewal != nil && at.Before(current.Renewal.PeriodEndsAt)
		if beforeBoundary && sub.CollectionPolicy == billing.CollectionPolicyNMISchedule {
			beforeBoundary = !collection.WithinNMIDunningCutoff(at, current.Renewal.PeriodEndsAt)
		}
		if current.Status == billing.InvoiceOpen && at.After(a.clock.Now()) && beforeBoundary {
			return
		}
	}

	var actionable []string
	var reported []string
	for _, incident := range incidentsOf(t, a.alpha, incidents.RenewalStalled, "", "") {
		reported = append(reported, incident.Subject)
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", incident.ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		for _, item := range items.Items {
			if slices.Contains(item.Actions, string(incidents.ActionChargeFromNow)) || slices.Contains(item.Actions, string(incidents.ActionEndSubscription)) {
				actionable = append(actionable, item.Key)
			}
		}
	}
	require.Len(t, actionable, 1, "no viable renewal handoff: original invoice %s, subscription %s, dunning %+v, access %t, reported incidents %v", invoice.Status, sub.Status, sub.Dunning, access, reported)
	if sub.Dunning != nil {
		require.Nil(t, sub.Dunning.NextRetryAt, "a staff handoff clears the expired retry date")
	}
}
