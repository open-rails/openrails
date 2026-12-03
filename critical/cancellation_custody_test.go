//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/stretchr/testify/require"
)

func TestCancellationCustody(t *testing.T) {
	t.Run("OR-J06-S126/a-charge-after-cancellation-is-one-finding-keyed-by-its-payment", func(t *testing.T) {
		// afterCancel is every charge-after-cancellation finding of alpha.
		afterCancel := func(t *testing.T, a *authorityWorld) []billing.Finding {
			t.Helper()
			var found []billing.Finding
			for _, typ := range []string{"life.charge_after_cancel", "pull.charge.after_cancel"} {
				page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: typ})
				require.NoError(t, err)
				found = append(found, page.Items...)
			}
			return found
		}
		t.Run("provider", func(t *testing.T) {
			a := ccbillWebhookWorld(t)
			price := ccbillMemberPrice(t, a.alpha)
			now := a.clock.Now().UTC().Truncate(time.Second)
			due := now.Add(-time.Hour)
			member, sale := legacyCCBillMember(customerOf(a.alice), price, ccbillStored, "0812233445566778801", due)
			member.End = &billing.DeclaredEnd{At: due, CanceledAt: &due, CancelType: billing.CancelTypeUser}
			importLegacyCCBill(t, a, now)(member, sale)
			// An ended member's first terms are its renewal's: a cycle from the charge.
			for range 2 {
				status, body := ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ccbillProvider, "transactionId": "0912233445566778801",
					"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": now.Add(720 * time.Hour).Format(time.DateOnly)})
				require.Equal(t, http.StatusOK, status, body)
			}
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: member.Customer})
			require.NoError(t, err)
			require.Len(t, payments.Items, 1)
			found := afterCancel(t, a)
			require.Len(t, found, 1, "a provider's charge is one refund proposal, whichever path finds it")
			f := found[0]
			require.Equal(t, "pull.charge.after_cancel", f.Type)
			require.Equal(t, billing.FindingClassProposal, f.Class)
			require.Equal(t, "payment:"+payments.Items[0].ID.UUID().String(), f.CauseKey)
			require.Equal(t, "critical", f.Severity)
			require.Equal(t, payments.Items[0].PSPID, f.PSPID)
			require.NotNil(t, f.Change, "a proposal carries its change")
			require.Equal(t, billing.ChangeRefundChargeAfterCancel, f.Change.Kind)
		})
		t.Run("engine", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			p.core.HideSales(1)
			row := executeEngineRenewal(t, a, sub)
			require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
			status, raw := a.request(t, http.MethodPost, "/v1/admin/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret,
				map[string]any{"reason": "Cut access immediately", "revoke_access": true})
			require.Equal(t, http.StatusOK, status, string(raw))
			p.core.Reveal()
			rt := embedded.Graph(a.engine).Runtime
			ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
			require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				var err error
				row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
				return err
			}))
			require.Equal(t, intents.StatusSucceeded, row.Status)
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
			require.NoError(t, err)
			var payment *billing.Payment
			for i := range payments.Items {
				if payments.Items[i].TransactionID == intents.EvidenceString(row, "transaction_id") {
					payment = &payments.Items[i]
				}
			}
			require.NotNil(t, payment, "the accepted renewal has a recorded payment")

			// The engine's own charge is an issue, not a proposal: one finding
			// per PSP, the payment its record, its refund already queued.
			found := afterCancel(t, a)
			require.Len(t, found, 1)
			f := found[0]
			require.Equal(t, "life.charge_after_cancel", f.Type)
			require.Equal(t, billing.FindingClassIssue, f.Class)
			require.Empty(t, f.CauseKey, "one finding per type and PSP")
			require.Equal(t, payment.PSPID, f.PSPID)
			require.Equal(t, "high", f.Severity, "its refund is queued")
			require.Nil(t, f.Change)
			require.Equal(t, []string{"payment:" + payment.ID.UUID().String()}, findingRecords(t, a.alpha, f.ID))
			// A provider read of the same charge proposes nothing: the queued
			// refund covers it.
			require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				current, err := subscriptions.NewSubscriptionRepo(rt.DB).GetByID(ctx, sub.ID.UUID())
				if err != nil {
					return err
				}
				return reconcile.ProposeRefundAfterCancel(ctx, rt.DB, current, payment.TransactionID, a.clock.Now())
			}))
			require.Len(t, afterCancel(t, a), 1)

			// The bell counts it.
			before, err := invoke[*billing.FindingSummary](t.Context(), a.alpha, "GetFindingSummary")
			require.NoError(t, err)
			_, err = invoke[*billing.FindingResults](t.Context(), a.alpha, "AcknowledgeFindings", billing.AcknowledgeFindingsParams{IDs: []billing.FindingID{f.ID}})
			require.NoError(t, err)
			after, err := invoke[*billing.FindingSummary](t.Context(), a.alpha, "GetFindingSummary")
			require.NoError(t, err)
			require.Equal(t, before.NeedsAttention-1, after.NeedsAttention, "the bell counted the charge")

			// The refund completes: its record clears and the finding closes.
			fleet := startFleet(t, a.world)
			require.Eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				closed, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", f.ID)
				require.NoError(t, err)
				return !findings.IsOpen(string(closed.Status))
			}, 15*time.Second, 20*time.Millisecond, "the completed refund closes the charge's finding")
			require.Empty(t, findingRecords(t, a.alpha, f.ID))
			var refunded int64
			require.NoError(t, p.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(refunded),0) FROM "+pgx.Identifier{p.schema, "transactions"}.Sanitize()).Scan(&refunded))
			require.Positive(t, refunded, "NMI refunded the charge")
		})
	})
	t.Run("OR-J06-S127/an-unrecorded-charge-after-cancellation-alerts-through-its-record-charge-proposal", func(t *testing.T) {
		// Enforced, the pull records the charge and raises its refund proposal.
		a, feed, member, due := canceledCCBillMember(t)
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeEnforce, nil)
		chargeAfterCancelProposal(t, a, member)

		// Advisory, the charge waits unrecorded: its record-charge proposal is
		// a person's and alerts; approving it records the charge.
		a, feed, member, due = canceledCCBillMember(t)
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeAdvisory, nil)
		missing, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "pull.charge.missing"})
		require.NoError(t, err)
		require.Len(t, missing.Items, 1)
		record := missing.Items[0]
		require.Equal(t, "critical", record.Severity)
		require.NotNil(t, record.Change)
		after, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "pull.charge.after_cancel"})
		require.NoError(t, err)
		require.Empty(t, after.Items, "refund review needs a recorded payment")
		fleet := hostFleet(t, a.world)
		sweepAlerts(t, a.world, incidentDB(t, a.world))
		require.GreaterOrEqual(t, fleetFindingAlerts(t, fleet, record.ID), 1)
		approved, err := invoke[*billing.ProposalResults](t.Context(), a.alpha, "ApproveProposals", "record-after-cancel", billing.ApproveProposalsParams{IDs: []billing.FindingID{record.ID}, Notes: "Record the confirmed provider charge"})
		require.NoError(t, err)
		require.Len(t, approved.Data, 1)
		require.Equal(t, billing.ProposalApproved, approved.Data[0].Outcome, "%+v", approved.Data[0])
		require.NotNil(t, approved.RunID)
		chargeAfterCancelProposal(t, a, member)
	})

	t.Run("OR-J06-S151/a-proposal-closes-as-its-own-finding-approved-with-its-run-or-dismissed-as-ignored", func(t *testing.T) {
		a, feed, member, due := canceledCCBillMember(t)
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeAdvisory, nil)
		record := onlyFinding(t, a.world, "pull.charge.missing")
		require.Nil(t, record.ResolvedAt)
		require.EqualValues(t, 1, record.SubjectCount, "a proposal is its own finding of one record")
		require.Equal(t, record.CauseKey, record.SubjectKey)
		require.Equal(t, []string{record.CauseKey}, findingRecords(t, a.alpha, record.ID))

		approved, err := invoke[*billing.ProposalResults](t.Context(), a.alpha, "ApproveProposals", "approve-once", billing.ApproveProposalsParams{IDs: []billing.FindingID{record.ID}, Notes: "Record the confirmed provider charge"})
		require.NoError(t, err)
		require.Len(t, approved.Data, 1)
		require.Equal(t, billing.ProposalApproved, approved.Data[0].Outcome, "%+v", approved.Data[0])
		require.NotNil(t, approved.RunID)
		closed, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", record.ID)
		require.NoError(t, err)
		require.Equal(t, billing.FindingStatus("fixed"), closed.Status)
		require.Equal(t, "approved", *closed.Resolution)
		require.Equal(t, *approved.RunID, *closed.ApprovalRunID, "the approval run that applied it")
		require.NotNil(t, closed.ResolvedBy)
		require.Zero(t, closed.SubjectCount, "its record closed with it")
		require.Equal(t, record.CauseKey, closed.SubjectKey)
		again, err := invoke[*billing.ProposalResults](t.Context(), a.alpha, "ApproveProposals", "approve-again", billing.ApproveProposalsParams{IDs: []billing.FindingID{record.ID}, Notes: "Record it again"})
		require.NoError(t, err)
		require.Equal(t, billing.ProposalAlreadyResolved, again.Data[0].Outcome)

		chargeAfterCancelProposal(t, a, member)
		refund := onlyFinding(t, a.world, "pull.charge.after_cancel")
		dismissed, err := invoke[*billing.ProposalResults](t.Context(), a.alpha, "DismissProposals", billing.DismissProposalsParams{IDs: []billing.FindingID{refund.ID}, Notes: "refunded at CCBill"})
		require.NoError(t, err)
		require.Equal(t, billing.ProposalDismissed, dismissed.Data[0].Outcome)
		ignored, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", refund.ID)
		require.NoError(t, err)
		require.Equal(t, billing.FindingStatus("ignored"), ignored.Status)
		require.Equal(t, "dismissed", *ignored.Resolution)
		require.Nil(t, ignored.ApprovalRunID)
		require.Zero(t, ignored.SubjectCount)
		listed := func(status billing.FindingStatus) []billing.FindingID {
			page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListProposals", billing.ProposalListParams{Status: status})
			require.NoError(t, err)
			var ids []billing.FindingID
			for _, f := range page.Items {
				ids = append(ids, f.ID)
			}
			return ids
		}
		require.NotContains(t, listed(""), record.ID, "the open list holds neither")
		require.NotContains(t, listed(""), refund.ID)
		require.Contains(t, listed("ignored"), refund.ID)
		require.NotContains(t, listed("ignored"), record.ID)
		require.Contains(t, listed("fixed"), record.ID)
		require.NotContains(t, listed("fixed"), refund.ID)
		redismissed, err := invoke[*billing.ProposalResults](t.Context(), a.alpha, "DismissProposals", billing.DismissProposalsParams{IDs: []billing.FindingID{refund.ID}, Notes: "again"})
		require.NoError(t, err)
		require.Equal(t, billing.ProposalAlreadyResolved, redismissed.Data[0].Outcome)
	})

	t.Run("OR-J17-S02/cancel-cannot-discard-an-accepted-renewal", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-gate.arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("renewal did not reach the provider acceptance boundary")
		}
		require.Len(t, p.effects(t), 2, "the original purchase and admitted renewal have actually debited")
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		pending, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, due, *pending.CurrentPeriodEndsAt)
		require.Equal(t, billing.SubscriptionCanceled, pending.Status)
		gate.unblock()
		require.Eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodEndsAt.Equal(due.Add(24*time.Hour))
		}, 20*time.Second, 20*time.Millisecond)
		canceled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, canceled.Status)
		require.Equal(t, due.Add(24*time.Hour), *canceled.CurrentPeriodEndsAt)
		a.clock.Advance(25 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Len(t, p.effects(t), 2, "cancellation stops future work without losing the accepted payment")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 2)
	})
	t.Run("OR-J17-S20/engine-cancel-locks-customer-before-subscription", func(t *testing.T) {
		for _, admin := range []bool{false, true} {
			t.Run(fmt.Sprint(admin), func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				p.core.HideSales(1)
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				p.core.Reveal()
				arrived, release := make(chan struct{}), make(chan struct{})
				var open sync.Once
				defer open.Do(func() { close(release) })
				remove := failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
					if site.Point == failpoint.BeforeComplete && site.Operation == row.ID {
						close(arrived)
						select {
						case <-release:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				})
				defer remove()
				rt := embedded.Graph(a.engine).Runtime
				verified := make(chan error, 1)
				go func() {
					verified <- rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
						completed, err := rt.IntentRunner().VerifyByID(ctx, row.ID)
						if err == nil && completed.Status != intents.StatusSucceeded {
							return fmt.Errorf("completion status: %s", completed.Status)
						}
						return err
					})
				}()
				select {
				case <-arrived:
				case <-time.After(15 * time.Second):
					t.Fatal("renewal did not reach completion")
				}
				holder, err := a.pool.Begin(t.Context())
				require.NoError(t, err)
				defer holder.Rollback(context.Background())
				_, err = holder.Exec(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" WHERE id=$1 FOR NO KEY UPDATE", sub.CustomerID.UUID())
				require.NoError(t, err)
				var pid int
				require.NoError(t, holder.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid))
				canceled := make(chan error, 1)
				go func() {
					path, token, body := "/v1/me/subscriptions/", a.aliceToken, map[string]any{}
					if admin {
						path, token, body = "/v1/admin/subscriptions/", a.alphaKey.Secret, map[string]any{"reason": "Stop future renewals"}
					}
					status, raw, err := a.doWith(t.Context(), a.server.Client(), http.MethodPost, path+sub.ID.String()+"/cancel", token, body)
					if err == nil && status != http.StatusOK {
						err = fmt.Errorf("cancel status %d: %s", status, raw)
					}
					canceled <- err
				}()
				require.Eventually(t, func() bool {
					var blocked bool
					err := a.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))", pid).Scan(&blocked)
					return err == nil && blocked
				}, 3*time.Second, 10*time.Millisecond)
				// A cancel waiting for the customer must not hold its subscription.
				_, err = holder.Exec(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE id=$1 FOR UPDATE NOWAIT", sub.ID.UUID())
				require.NoError(t, err)
				require.NoError(t, holder.Commit(t.Context()))
				select {
				case err := <-canceled:
					require.NoError(t, err)
				case <-time.After(10 * time.Second):
					t.Fatal("cancel did not commit")
				}
				open.Do(func() { close(release) })
				select {
				case err := <-verified:
					require.NoError(t, err)
				case <-time.After(15 * time.Second):
					t.Fatal("renewal did not commit")
				}
				subscriptionState(t, a, sub.ID, "canceled")
			})
		}
	})
}

func TestCanceledUnknownRenewal(t *testing.T) {
	t.Run("OR-J17-S17/period-end-cancel-keeps-a-late-paid-renewal", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			admin       bool
			delay       time.Duration
			accessHours int
		}{
			{"customer", false, 0, 7 * 24},
			{"admin", true, 0, 7 * 24},
			{"customer-expired-period", false, 8 * 24 * time.Hour, 7 * 24},
			{"admin-expired-period", true, 8 * 24 * time.Hour, 7 * 24},
			{"customer-expired-long-access", false, 8 * 24 * time.Hour, 10 * 24},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiEngineMembershipFor(t, tc.accessHours)
				p.core.HideSales(1)
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				accepted, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
				require.NoError(t, err)
				a.clock.Advance(tc.delay)
				path, token, body := "/v1/me/subscriptions/", a.aliceToken, map[string]any{}
				if tc.admin {
					path, token, body = "/v1/admin/subscriptions/", a.alphaKey.Secret, map[string]any{"reason": "Stop future renewals"}
				}
				status, raw := a.request(t, http.MethodPost, path+sub.ID.String()+"/cancel", token, body)
				require.Equal(t, http.StatusOK, status, string(raw))
				canceled := subscriptionState(t, a, sub.ID, "canceled")
				rt := embedded.Graph(a.engine).Runtime
				ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
				// A later billing pass cannot admit another collection while this
				// canceled subscription's accepted charge awaits verification.
				a.clock.Advance(time.Hour)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				require.NoError(t, fleet.Stop(context.Background()))
				p.core.Reveal()
				require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
					var err error
					row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
					return err
				}))
				require.Equal(t, intents.StatusSucceeded, row.Status)
				require.Empty(t, intents.EvidenceString(row, "cancel_revoked_access_at"))
				current := subscriptionState(t, a, sub.ID, "canceled")
				require.Equal(t, accepted.Renewal.PeriodStart, *current.CurrentPeriodStartsAt)
				require.Equal(t, accepted.Renewal.PeriodEnd, *current.CurrentPeriodEndsAt)
				end := accepted.Renewal.PeriodEnd
				if canceled.CanceledAt.After(end) {
					end = *canceled.CanceledAt
				}
				require.Equal(t, end, *current.EndedAt)
				require.Equal(t, canceled.CanceledAt, current.CanceledAt)
				require.Equal(t, canceled.CancelType, current.CancelType)
				require.Nil(t, current.Dunning)
				access, err := a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}})
				require.NoError(t, err)
				accessEnd := accepted.Renewal.PeriodStart.Add(time.Duration(tc.accessHours) * time.Hour)
				require.Equal(t, a.clock.Now().Before(accessEnd), access.Entitlements["nmi:engine"])
				invoice, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
				require.NoError(t, err)
				require.Equal(t, billing.InvoicePaid, invoice.Status)
				require.Equal(t, billing.PaymentIntentSucceeded, invoice.Payment.Status)
				for _, at := range []time.Time{accepted.Renewal.PeriodEnd.Add(-time.Microsecond), accepted.Renewal.PeriodEnd, accepted.Renewal.PeriodEnd.Add(time.Hour), accessEnd.Add(-time.Microsecond), accessEnd, accessEnd.Add(time.Hour)} {
					access, err := a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}, At: at})
					require.NoError(t, err)
					require.Equal(t, at.Before(accessEnd), access.Entitlements["nmi:engine"])
				}
				if a.clock.Now().Before(accessEnd) {
					a.clock.Advance(accessEnd.Sub(a.clock.Now()) + time.Hour)
				}
				require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
					_, err := rt.IntentRunner().VerifyByID(ctx, row.ID)
					return err
				}))
				access, err = a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}})
				require.NoError(t, err)
				require.False(t, access.Entitlements["nmi:engine"])
				var collections, refunds int
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE intent_type='subscription_collection'),count(*) FILTER (WHERE intent_type='nmi_refund') FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" WHERE subscription_id=$1", sub.ID.UUID()).Scan(&collections, &refunds))
				require.Equal(t, 1, collections)
				require.Zero(t, refunds)
				findings, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: intents.ChargeAfterCancelFindingType})
				require.NoError(t, err)
				require.Empty(t, findings.Items)
				p.money(t, 2, 2000)
				if tc.name == "customer-expired-long-access" {
					archiveBytes(t, a.alpha)
				}
			})
		}
	})
	t.Run("OR-J17-S21/replacement-membership-refunds-a-late-paid-renewal", func(t *testing.T) {
		for _, slot := range []string{"same-product", "same-tier-group", "canceled-replacement"} {
			t.Run(slot, func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				priceID := *sub.PriceID
				entitlement := "nmi:engine"
				if slot == "same-tier-group" {
					_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("nmi-level"), TierRank: catalog.Value(1)})
					require.NoError(t, err)
					product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "replacement", DisplayName: "Replacement membership", TierGroup: ptr("nmi-level"), TierRank: 2, Entitlements: []string{"nmi:replacement"}})
					require.NoError(t, err)
					price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
					require.NoError(t, err)
					priceID, entitlement = price.ID, "nmi:replacement"
				}
				p.core.HideSales(1)
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				accepted, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
				require.NoError(t, err)
				status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
				require.Equal(t, http.StatusOK, status, string(raw))
				canceled := subscriptionState(t, a, sub.ID, "canceled")
				a.clock.Advance(time.Hour)
				input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: priceID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
				status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "replacement-membership"})
				require.Equal(t, http.StatusCreated, status, string(raw))
				invoice := paidCheckoutInvoice(t, a, raw)
				require.Equal(t, billing.InvoicePaid, invoice.Status)
				require.NotEqual(t, billing.InvoiceID(accepted.InvoiceID), invoice.ID)
				require.NotNil(t, invoice.Lines[0].SubscriptionID)
				replacement := subscriptionState(t, a, *invoice.Lines[0].SubscriptionID, "active")
				require.NotEqual(t, sub.ID, replacement.ID)
				replacementState := "active"
				if slot == "canceled-replacement" {
					// A canceled replacement paid through now still holds the slot.
					status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+replacement.ID.String()+"/cancel", a.aliceToken, map[string]any{})
					require.Equal(t, http.StatusOK, status, string(raw))
					replacementState = "canceled"
					replacement = subscriptionState(t, a, replacement.ID, replacementState)
				}
				p.core.Reveal()
				rt := embedded.Graph(a.engine).Runtime
				ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
				for range 2 {
					require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
						var err error
						row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
						return err
					}))
					require.Equal(t, intents.StatusSucceeded, row.Status)
				}
				current := subscriptionState(t, a, sub.ID, "canceled")
				require.Equal(t, canceled.CurrentPeriodStartsAt, current.CurrentPeriodStartsAt)
				require.Equal(t, canceled.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
				require.Equal(t, canceled.EndedAt, current.EndedAt)
				var windows int
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE source_id=$1 AND source_type='subscription' AND starts_at=$2", sub.ID.String(), accepted.Renewal.PeriodStart).Scan(&windows))
				require.Zero(t, windows)
				oldInvoice, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
				require.NoError(t, err)
				require.Equal(t, billing.InvoiceVoid, oldInvoice.Status)
				fleet := startFleet(t, a.world)
				require.Eventually(t, func() bool {
					wakeJobs(t, fleet, "openrails.provider_operation")
					var refunded int64
					err := p.pool.QueryRow(t.Context(), "SELECT refunded FROM "+pgx.Identifier{p.schema, "transactions"}.Sanitize()+" WHERE id=$1", intents.EvidenceString(row, "transaction_id")).Scan(&refunded)
					return err == nil && refunded == 1000
				}, 15*time.Second, 20*time.Millisecond)
				require.NoError(t, fleet.Stop(context.Background()))
				unchanged := subscriptionState(t, a, replacement.ID, replacementState)
				require.Equal(t, replacement, unchanged)
				paidInvoice, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
				require.NoError(t, err)
				require.Equal(t, billing.InvoicePaid, paidInvoice.Status)
				require.Equal(t, billing.PaymentIntentSucceeded, paidInvoice.Payment.Status)
				access, err := a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{entitlement}, At: accepted.Renewal.PeriodEnd})
				require.NoError(t, err)
				require.True(t, access.Entitlements[entitlement])
				p.money(t, 3, 2000)
			})
		}
		t.Run("open-replacement-checkout", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			p.core.HideSales(1)
			row := executeEngineRenewal(t, a, sub)
			require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
			accepted, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
			require.NoError(t, err)
			status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, status, string(raw))
			subscriptionState(t, a, sub.ID, "canceled")
			// An open checkout of the same product holds nothing until its
			// payment starts.
			input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: *sub.PriceID}}, ExpectedTotal: ptr(int64(10_000_000))}
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "open-replacement"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			session := readCheckout(t, raw)
			require.Equal(t, billing.CheckoutSessionOpen, session.Status)
			p.core.Reveal()
			rt := embedded.Graph(a.engine).Runtime
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				var err error
				row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
				return err
			}))
			require.Equal(t, intents.StatusSucceeded, row.Status)
			current := subscriptionState(t, a, sub.ID, "canceled")
			require.Equal(t, accepted.Renewal.PeriodEnd, *current.CurrentPeriodEndsAt, "the late charge buys its period: an open checkout claims no slot")
			paid, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
			require.NoError(t, err)
			require.Equal(t, billing.InvoicePaid, paid.Status)

			// Paying the open checkout is refused: the canceled membership
			// is paid through.
			pay := billing.PayParams{ExpectedTotal: 10_000_000, Payment: billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "open-replacement-pay"})
			owner, hint := refusalHolder(t, status, raw)
			require.Equal(t, sub.ID.String(), owner)
			require.Equal(t, "resume", hint)
			var refunds int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" WHERE intent_type = 'nmi_refund'").Scan(&refunds))
			require.Zero(t, refunds, "the late charge is kept")
		})
	})
	t.Run("OR-J17-S18/revoke-access-cancel-refunds-a-late-paid-renewal", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			delay          time.Duration
			periodEndFirst bool
		}{
			{"0s", 0, false},
			{"192h0m0s", 8 * 24 * time.Hour, false},
			{"period-end-then-revoke", time.Hour, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				p.core.HideSales(1)
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				accepted, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
				require.NoError(t, err)
				a.clock.Advance(tc.delay)
				if tc.periodEndFirst {
					status, raw := a.request(t, http.MethodPost, "/v1/admin/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Stop future renewals"})
					require.Equal(t, http.StatusOK, status, string(raw))
					a.clock.Advance(time.Hour)
				}
				var canceled *billing.Subscription
				// Cancel after verification read the operation, before completion
				// locks the subscription and reloads its cancellation evidence.
				remove := failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
					if site.Point == failpoint.BeforeComplete && site.Operation == row.ID {
						status, raw := a.request(t, http.MethodPost, "/v1/admin/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Cut access immediately", "revoke_access": true})
						require.Equal(t, http.StatusOK, status, string(raw))
						canceled = subscriptionState(t, a, sub.ID, "canceled")
						if !tc.periodEndFirst {
							require.Equal(t, a.clock.Now().Truncate(time.Microsecond), *canceled.EndedAt)
						}
						access, err := a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}})
						require.NoError(t, err)
						require.False(t, access.Entitlements["nmi:engine"])
					}
					return nil
				})
				t.Cleanup(remove)
				p.core.Reveal()
				rt := embedded.Graph(a.engine).Runtime
				require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					var err error
					row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
					return err
				}))
				remove()
				require.Equal(t, intents.StatusSucceeded, row.Status)
				require.Equal(t, a.clock.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano), intents.EvidenceString(row, "cancel_revoked_access_at"))
				require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
				current := subscriptionState(t, a, sub.ID, "canceled")
				require.Equal(t, canceled.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
				require.Equal(t, canceled.EndedAt, current.EndedAt)
				require.Equal(t, canceled.CanceledAt, current.CanceledAt)
				invoice, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
				require.NoError(t, err)
				require.Equal(t, billing.InvoiceVoid, invoice.Status)
				findings, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: intents.ChargeAfterCancelFindingType})
				require.NoError(t, err)
				require.Len(t, findings.Items, 1)
				fleet := startFleet(t, a.world)
				require.Eventually(t, func() bool {
					wakeJobs(t, fleet, "openrails.provider_operation")
					var refunded int64
					err := p.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(refunded),0) FROM "+pgx.Identifier{p.schema, "transactions"}.Sanitize()).Scan(&refunded)
					return err == nil && refunded == 1000
				}, 15*time.Second, 20*time.Millisecond)
				access, err := a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}, At: accepted.Renewal.PeriodEnd.Add(-time.Hour)})
				require.NoError(t, err)
				require.False(t, access.Entitlements["nmi:engine"])
				p.money(t, 2, 1000)
			})
		}
	})
	t.Run("OR-J17-S19/canceled-unpaid-renewal-voids-its-invoice", func(t *testing.T) {
		for _, declined := range []bool{false, true} {
			t.Run(fmt.Sprint(declined), func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				if declined {
					p.core.SetDecline("4242", "202")
					p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
						response := serve()
						response.StatusCode = http.StatusBadGateway
						p.core.QueryUnavailable(true)
						return response, nil
					})
				} else {
					p.core.LoseSales(1)
				}
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				accepted, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
				require.NoError(t, err)
				status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
				require.Equal(t, http.StatusOK, status, string(raw))
				p.core.QueryUnavailable(false)
				rt := embedded.Graph(a.engine).Runtime
				require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					var err error
					if declined {
						row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
					} else {
						row, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Checked empty renewal order"})
					}
					return err
				}))
				require.Equal(t, intents.StatusFailedTerminal, row.Status)
				current := subscriptionState(t, a, sub.ID, "canceled")
				require.Equal(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
				require.Nil(t, current.Dunning)
				invoice, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
				require.NoError(t, err)
				require.Equal(t, billing.InvoiceVoid, invoice.Status)
				requireTypedHostFacts(t, eventLog(t, a.alpha))
				a.clock.Advance(8 * 24 * time.Hour)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				var count int
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" WHERE subscription_id=$1 AND intent_type='subscription_collection'", sub.ID.UUID()).Scan(&count))
				require.Equal(t, 1, count)
				p.money(t, 1, 1000)
			})
		}
	})
}

// canceledCCBillMember is a CCBill member whose book ended before the
// provider charged again: a charge after cancellation in its DataLink feed.
func canceledCCBillMember(t *testing.T) (*authorityWorld, *httptest.Server, billing.DeclaredSubscription, time.Time) {
	t.Helper()
	var feed *httptest.Server
	var rebill time.Time
	a := ccbillWebhookWorld(t, func(w *world) {
		rebill = w.clock.Now().Truncate(time.Second).Add(-time.Hour)
		feed = dataLinkFeedFor(t, ccbillProvider, "0912233445566778801", rebill)
		declareCCBill(w, feed.URL)
		alertEmail(w)
	})
	price := ccbillMemberPrice(t, a.alpha)
	due := rebill.Add(-time.Hour)
	member, sale := legacyCCBillMember(customerOf(a.alice), price, ccbillStored, "0812233445566778801", due)
	member.End = &billing.DeclaredEnd{At: due, CanceledAt: &due, CancelType: billing.CancelTypeUser}
	importLegacyCCBill(t, a, a.clock.Now())(member, sale)
	return a, feed, member, due
}

// chargeAfterCancelProposal checks member's one charge has its refund
// proposal and no engine issue.
func chargeAfterCancelProposal(t *testing.T, a *authorityWorld, member billing.DeclaredSubscription) {
	t.Helper()
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: member.Customer})
	require.NoError(t, err)
	require.Len(t, payments.Items, 1)
	after, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "pull.charge.after_cancel"})
	require.NoError(t, err)
	require.Len(t, after.Items, 1)
	require.Equal(t, "payment:"+payments.Items[0].ID.UUID().String(), after.Items[0].CauseKey)
	require.Equal(t, "critical", after.Items[0].Severity)
	require.NotNil(t, after.Items[0].Change)
	require.Equal(t, billing.ChangeRefundChargeAfterCancel, after.Items[0].Change.Kind)
	engine, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.charge_after_cancel"})
	require.NoError(t, err)
	require.Empty(t, engine.Items, "a provider's charge is never the engine's issue")
}
