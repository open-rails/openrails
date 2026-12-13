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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/stretchr/testify/require"
)

func TestCancellationCustody(t *testing.T) {
	t.Run("OR-J06-S126/a-charge-after-cancellation-is-one-item-keyed-by-its-payment", func(t *testing.T) {
		// afterCancel is every charge-after-cancellation incident of alpha.
		afterCancel := func(t *testing.T, a *authorityWorld) []billing.Incident {
			t.Helper()
			found := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, intents.ChargeAfterCancel, "")
			return append(found, incidentsOf(t, a.alpha, incidents.PullChargeAfterCancel, "", "")...)
		}
		t.Run("provider", func(t *testing.T) {
			a := ccbillWebhookWorld(t)
			price := ccbillMemberPrice(t, a.alpha)
			now := a.clock.Now().UTC().Truncate(time.Second)
			due := now.Add(-time.Hour)
			member, sale := legacyCCBillMember(customerOf(a.alice), price, ccbillStored, "0812233445566778801", due)
			member.End = &billing.DeclaredEnd{At: due, CanceledAt: &due, EndReason: billing.EndReasonUser}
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
			require.Len(t, found, 1, "a provider's charge is one refund incident, whichever path finds it")
			f := found[0]
			require.Equal(t, incidents.PullChargeAfterCancel, f.Type)
			require.Equal(t, "payment:"+payments.Items[0].ID.UUID().String(), f.Subject)
			require.Equal(t, "critical", f.Severity)
			require.Equal(t, payments.Items[0].PSPID, f.PSPID)
			require.Equal(t, []string{string(incidents.ActionRefundCharge)}, f.Actions, "a person refunds it")
		})
		t.Run("engine", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			armDestructive(t, a, true)
			p.core.HideSales(1)
			row := executeEngineRenewal(t, a, sub)
			require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
			status, raw := a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret,
				map[string]any{"reason": "Cut access immediately", "revoke_access": true})
			require.Equal(t, http.StatusOK, status, string(raw))
			p.core.Reveal()
			rt := internalengine.Graph(a.engine).Runtime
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

			// The engine's own charge is no pull finding: one incident per PSP,
			// the payment its item, its refund already queued.
			found := afterCancel(t, a)
			require.Len(t, found, 1)
			f := found[0]
			require.Equal(t, incidents.ChargeUnexpected, f.Type)
			require.Equal(t, intents.ChargeAfterCancel, f.Subject, "one incident per PSP")
			require.Equal(t, payment.PSPID, f.PSPID)
			require.Equal(t, "high", f.Severity, "its refund is queued")
			require.Equal(t, []string{"payment:" + payment.ID.UUID().String()}, incidentItems(t, a.alpha, f.ID))
			// A provider read of the same charge raises nothing: the queued
			// refund covers it.
			require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				current, err := subscriptions.NewSubscriptionRepo(rt.DB).GetByID(ctx, sub.ID.UUID())
				if err != nil {
					return err
				}
				return reconcile.RaiseRefundAfterCancel(ctx, rt.DB, current, payment.TransactionID, a.clock.Now())
			}))
			require.Len(t, afterCancel(t, a), 1)

			// It needs a person, who may acknowledge it.
			require.True(t, f.NeedsPerson)
			acknowledged, err := invoke[*billing.Incident](t.Context(), a.alpha, "AcknowledgeIncident", f.ID)
			require.NoError(t, err)
			require.NotNil(t, acknowledged.AcknowledgedAt)

			// The refund completes: its item clears and the incident resolves.
			fleet := startFleet(t, a.world)
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				closed, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", f.ID)
				require.NoError(t, err)
				return closed.Status != billing.IncidentOpen
			}, 15*time.Second, 20*time.Millisecond, "the completed refund resolves the charge's incident")
			require.Empty(t, incidentItems(t, a.alpha, f.ID))
			var refunded int64
			require.NoError(t, p.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(refunded),0) FROM "+pgx.Identifier{p.schema, "transactions"}.Sanitize()).Scan(&refunded))
			require.Positive(t, refunded, "NMI refunded the charge")
		})
	})
	t.Run("OR-J06-S127/an-unrecorded-charge-after-cancellation-is-told-until-a-pull-records-it", func(t *testing.T) {
		// Enforced, the pull records the charge and raises its refund.
		a, feed, member, due := canceledCCBillMember(t)
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeEnforce, nil)
		chargeAfterCancelRefund(t, a, member)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.PullChargeMissing, "", ""), "a charge the pull recorded raises no record incident")

		// Advisory, the charge waits unrecorded and is told; the next
		// enforcing pull records it, and its incident resolves.
		a, feed, member, due = canceledCCBillMember(t)
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeAdvisory, nil)
		record := onlyIncident(t, a.world, incidents.PullChargeMissing)
		require.Equal(t, "critical", record.Severity)
		require.True(t, record.NeedsPerson)
		require.Empty(t, record.Actions, "recording what the provider billed is no person's action")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.PullChargeAfterCancel, "", ""), "refund review needs a recorded payment")
		fleet := hostFleet(t, a.world)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, record.ID), "it is told")
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeEnforce, nil)
		closed, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", record.ID)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, closed.Status)
		require.Nil(t, closed.ResolvedBy, "OpenRails recorded it")
		chargeAfterCancelRefund(t, a, member)
	})

	t.Run("OR-J06-S164/a-pull-incident-is-dismissed-with-its-reason-by-its-person", func(t *testing.T) {
		a, feed, member, due := canceledCCBillMember(t)
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeEnforce, nil)
		chargeAfterCancelRefund(t, a, member)
		refund := onlyIncident(t, a.world, incidents.PullChargeAfterCancel)
		person := consoleStaff(t, a, "dismissing-person", billing.MerchantConfigManage)

		// Dismissing says why.
		status, raw := a.request(t, http.MethodPost, "/v1/incidents/"+refund.ID.String()+"/dismiss", person, billing.DismissIncidentParams{})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"param":"reason"`)
		status, raw = a.request(t, http.MethodPost, "/v1/incidents/"+refund.ID.String()+"/dismiss", person, billing.DismissIncidentParams{Reason: "refunded at CCBill"})
		require.Equal(t, http.StatusOK, status, string(raw))
		ignored, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", refund.ID)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentDismissed, ignored.Status)
		require.Equal(t, "refunded at CCBill", *ignored.Reason)
		require.NotNil(t, ignored.ResolvedBy, "dismissed as its person's")
		require.False(t, ignored.NeedsPerson, "a dismissed incident is told no more")

		// Dismissed, no action runs on it, and a read that still lists the
		// charge leaves it dismissed.
		status, raw = actOn(t, a, consoleStaff(t, a, "refunding-person", billing.MerchantConfigManage, billing.MerchantCustomerManage), refund.ID, incidents.ActionRefundCharge,
			billing.IncidentActionParams{Reason: "refund it after all"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		ccbillPull(t, a.world, feed, due.Add(-time.Hour), reconcile.ModeEnforce, nil)
		again, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", refund.ID)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentDismissed, again.Status)
		listed := func(state billing.IncidentStatus) []billing.IncidentID {
			page, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents", billing.IncidentListParams{Type: "pull.*", Status: state})
			require.NoError(t, err)
			var ids []billing.IncidentID
			for _, f := range page.Items {
				ids = append(ids, f.ID)
			}
			return ids
		}
		require.NotContains(t, listed(""), refund.ID, "the open list does not hold it")
		require.Contains(t, listed(billing.IncidentDismissed), refund.ID)
		status, raw = a.request(t, http.MethodPost, "/v1/incidents/"+refund.ID.String()+"/dismiss", person, billing.DismissIncidentParams{Reason: "again"})
		require.Equal(t, http.StatusConflict, status, string(raw))
	})

	t.Run("OR-J17-S02/cancel-cannot-discard-an-accepted-renewal", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		a.clock.advanceTo(due)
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
		sameInstant(t, due, *pending.CurrentPeriodEndsAt)
		require.Equal(t, billing.SubscriptionEnded, pending.Status)
		gate.unblock()
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodEndsAt.Equal(due.Add(24*time.Hour))
		}, 20*time.Second, 20*time.Millisecond)
		canceled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, canceled.Status)
		sameInstant(t, due.Add(24*time.Hour), *canceled.CurrentPeriodEndsAt)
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
				rt := internalengine.Graph(a.engine).Runtime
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
						path, token, body = "/v1/subscriptions/", a.alphaKey.Secret, map[string]any{"reason": "Stop future renewals"}
					}
					status, raw, err := a.doWith(t.Context(), a.server.Client(), http.MethodPost, path+sub.ID.String()+"/cancel", token, body)
					if err == nil && status != http.StatusOK {
						err = fmt.Errorf("cancel status %d: %s", status, raw)
					}
					canceled <- err
				}()
				eventually(t, func() bool {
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
				subscriptionState(t, a, sub.ID, "ended")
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
					path, token, body = "/v1/subscriptions/", a.alphaKey.Secret, map[string]any{"reason": "Stop future renewals"}
				}
				status, raw := a.request(t, http.MethodPost, path+sub.ID.String()+"/cancel", token, body)
				require.Equal(t, http.StatusOK, status, string(raw))
				canceled := subscriptionState(t, a, sub.ID, "ended")
				rt := internalengine.Graph(a.engine).Runtime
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
				current := subscriptionState(t, a, sub.ID, "ended")
				sameInstant(t, accepted.Renewal.PeriodStart, *current.CurrentPeriodStartsAt)
				sameInstant(t, accepted.Renewal.PeriodEnd, *current.CurrentPeriodEndsAt)
				end := accepted.Renewal.PeriodEnd
				if canceled.CanceledAt.After(end) {
					end = *canceled.CanceledAt
				}
				sameInstant(t, end, *current.EndedAt)
				same(t, canceled.CanceledAt, current.CanceledAt)
				require.Equal(t, canceled.EndReason, current.EndReason)
				require.Nil(t, current.Dunning)
				access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}})
				require.NoError(t, err)
				accessEnd := accepted.Renewal.PeriodStart.Add(time.Duration(tc.accessHours) * time.Hour)
				require.Equal(t, a.clock.Now().Before(accessEnd), access.Entitlements["nmi:engine"])
				invoice, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
				require.NoError(t, err)
				require.Equal(t, billing.InvoicePaid, invoice.Status)
				require.Equal(t, billing.PaymentIntentSucceeded, invoice.Payment.Status)
				for _, at := range []time.Time{accepted.Renewal.PeriodEnd.Add(-time.Microsecond), accepted.Renewal.PeriodEnd, accepted.Renewal.PeriodEnd.Add(time.Hour), accessEnd.Add(-time.Microsecond), accessEnd, accessEnd.Add(time.Hour)} {
					access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}, At: at})
					require.NoError(t, err)
					require.Equal(t, at.Before(accessEnd), access.Entitlements["nmi:engine"])
				}
				if a.clock.Now().Before(accessEnd) {
					a.clock.advanceTo(accessEnd.Add(time.Hour))
				}
				require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
					_, err := rt.IntentRunner().VerifyByID(ctx, row.ID)
					return err
				}))
				access, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}})
				require.NoError(t, err)
				require.False(t, access.Entitlements["nmi:engine"])
				var collections, refunds int
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE intent_type='subscription_collection'),count(*) FILTER (WHERE intent_type='refund') FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE subscription_id=$1", sub.ID.UUID()).Scan(&collections, &refunds))
				require.Equal(t, 1, collections)
				require.Zero(t, refunds)
				require.Empty(t, incidentsOf(t, a.alpha, incidents.ChargeUnexpected, intents.ChargeAfterCancel, ""))
				p.money(t, 2, 2000)
				if tc.name == "customer-expired-long-access" {
					// Drain any initial NMI card_sale booked-answer read-back that
					// the short billing_pass fleet run above had not finished yet;
					// the archive intentionally refuses unverified in-flight sales.
					rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
						" WHERE merchant_id = $1 AND intent_type = 'card_sale' AND status = 'unknown_needs_verify' AND result_evidence->>'answer_booked' = 'true'", a.alpha.MerchantID().UUID())
					require.NoError(t, err)
					bookedIDs, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
					require.NoError(t, err)
					for _, id := range bookedIDs {
						var verified gen.BillingAction
						require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
							var verr error
							verified, verr = rt.IntentRunner().VerifyByID(ctx, id)
							return verr
						}))
						require.Equal(t, intents.StatusSucceeded, verified.Status)
					}
					archiveBytes(t, a.alpha)
				}
			})
		}
	})
	t.Run("OR-J17-S21/replacement-membership-refunds-a-late-paid-renewal", func(t *testing.T) {
		for _, slot := range []string{"same-product", "same-tier-group", "canceled-replacement"} {
			t.Run(slot, func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				armDestructive(t, a, true)
				priceID := *sub.PriceID
				entitlement := "nmi:engine"
				if slot == "same-tier-group" {
					_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("nmi-level"), TierRank: catalog.Value(1)})
					require.NoError(t, err)
					product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "replacement", DisplayName: "Replacement membership", TierGroup: ptr("nmi-level"), TierRank: 2, Entitlements: []string{"nmi:replacement"}})
					require.NoError(t, err)
					price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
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
				canceled := subscriptionState(t, a, sub.ID, "ended")
				a.clock.Advance(time.Hour)
				input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: priceID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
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
					replacement = subscriptionState(t, a, replacement.ID, "active")
					require.True(t, replacement.CancelAtPeriodEnd)
				}
				p.core.Reveal()
				rt := internalengine.Graph(a.engine).Runtime
				ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
				for range 2 {
					require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
						var err error
						row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
						return err
					}))
					require.Equal(t, intents.StatusSucceeded, row.Status)
				}
				current := subscriptionState(t, a, sub.ID, "ended")
				same(t, canceled.CurrentPeriodStartsAt, current.CurrentPeriodStartsAt)
				same(t, canceled.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
				same(t, canceled.EndedAt, current.EndedAt)
				subGrants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}})
				require.NoError(t, err)
				windows := 0
				for _, g := range subGrants.Items {
					if g.SourceType == billing.EntitlementGrantSourceSubscription && g.SourceID == sub.ID.String() && g.StartsAt.Equal(accepted.Renewal.PeriodStart) {
						windows++
					}
				}
				require.Zero(t, windows)
				oldInvoice, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
				require.NoError(t, err)
				require.Equal(t, billing.InvoiceVoid, oldInvoice.Status)
				fleet := startFleet(t, a.world)
				eventually(t, func() bool {
					wakeJobs(t, fleet, "openrails.provider_operation")
					var refunded int64
					err := p.pool.QueryRow(t.Context(), "SELECT refunded FROM "+pgx.Identifier{p.schema, "transactions"}.Sanitize()+" WHERE id=$1", intents.EvidenceString(row, "transaction_id")).Scan(&refunded)
					return err == nil && refunded == 1000
				}, 15*time.Second, 20*time.Millisecond)
				require.NoError(t, fleet.Stop(context.Background()))
				unchanged := subscriptionState(t, a, replacement.ID, replacementState)
				same(t, replacement, unchanged)
				paidInvoice, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
				require.NoError(t, err)
				require.Equal(t, billing.InvoicePaid, paidInvoice.Status)
				require.Equal(t, billing.PaymentIntentSucceeded, paidInvoice.Payment.Status)
				access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{entitlement}, At: accepted.Renewal.PeriodEnd})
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
			subscriptionState(t, a, sub.ID, "ended")
			// An open checkout of the same product holds nothing until its
			// payment starts.
			input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: *sub.PriceID}}, ExpectedTotal: ptr(decUSD(10_000_000))}
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "open-replacement"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			session := readCheckout(t, raw)
			require.Equal(t, billing.CheckoutSessionOpen, session.Status)
			p.core.Reveal()
			rt := internalengine.Graph(a.engine).Runtime
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				var err error
				row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
				return err
			}))
			require.Equal(t, intents.StatusSucceeded, row.Status)
			current := subscriptionState(t, a, sub.ID, "ended")
			sameInstant(t, accepted.Renewal.PeriodEnd, *current.CurrentPeriodEndsAt, "the late charge buys its period: an open checkout claims no slot")
			paid, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
			require.NoError(t, err)
			require.Equal(t, billing.InvoicePaid, paid.Status)

			// Paying the open checkout is refused: the canceled membership
			// is paid through.
			pay := billing.PayParams{ExpectedTotal: decUSD(10_000_000), Payment: billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "open-replacement-pay"})
			owner, hint := refusalHolder(t, status, raw)
			require.Equal(t, sub.ID.String(), owner)
			require.Equal(t, "resume", hint)
			var refunds int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE intent_type = 'refund'").Scan(&refunds))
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
				armDestructive(t, a, true)
				p.core.HideSales(1)
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				accepted, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
				require.NoError(t, err)
				a.clock.Advance(tc.delay)
				if tc.periodEndFirst {
					status, raw := a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Stop future renewals"})
					require.Equal(t, http.StatusOK, status, string(raw))
					a.clock.Advance(time.Hour)
				}
				var canceled *billing.Subscription
				// Cancel after verification read the operation, before completion
				// locks the subscription and reloads its cancellation evidence.
				remove := failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
					if site.Point == failpoint.BeforeComplete && site.Operation == row.ID {
						status, raw := a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Cut access immediately", "revoke_access": true})
						require.Equal(t, http.StatusOK, status, string(raw))
						canceled = subscriptionState(t, a, sub.ID, "ended")
						if !tc.periodEndFirst {
							sameInstant(t, a.clock.Now().Truncate(time.Microsecond), *canceled.EndedAt)
						}
						access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}})
						require.NoError(t, err)
						require.False(t, access.Entitlements["nmi:engine"])
					}
					return nil
				})
				t.Cleanup(remove)
				p.core.Reveal()
				rt := internalengine.Graph(a.engine).Runtime
				require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					var err error
					row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
					return err
				}))
				remove()
				require.Equal(t, intents.StatusSucceeded, row.Status)
				require.Equal(t, a.clock.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano), intents.EvidenceString(row, "cancel_revoked_access_at"))
				require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
				current := subscriptionState(t, a, sub.ID, "ended")
				same(t, canceled.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
				same(t, canceled.EndedAt, current.EndedAt)
				same(t, canceled.CanceledAt, current.CanceledAt)
				invoice, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
				require.NoError(t, err)
				require.Equal(t, billing.InvoiceVoid, invoice.Status)
				require.Len(t, incidentsOf(t, a.alpha, incidents.ChargeUnexpected, intents.ChargeAfterCancel, ""), 1)
				fleet := startFleet(t, a.world)
				eventually(t, func() bool {
					wakeJobs(t, fleet, "openrails.provider_operation")
					var refunded int64
					err := p.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(refunded),0) FROM "+pgx.Identifier{p.schema, "transactions"}.Sanitize()).Scan(&refunded)
					return err == nil && refunded == 1000
				}, 15*time.Second, 20*time.Millisecond)
				access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}, At: accepted.Renewal.PeriodEnd.Add(-time.Hour)})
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
				rt := internalengine.Graph(a.engine).Runtime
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
				current := subscriptionState(t, a, sub.ID, "ended")
				same(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
				require.Nil(t, current.Dunning)
				invoice, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
				require.NoError(t, err)
				require.Equal(t, billing.InvoiceVoid, invoice.Status)
				requireTypedHostFacts(t, eventLog(t, a.alpha))
				a.clock.Advance(8 * 24 * time.Hour)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				var count int
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE subscription_id=$1 AND intent_type='subscription_collection'", sub.ID.UUID()).Scan(&count))
				require.Equal(t, 1, count)
				p.money(t, 1, 1000)
			})
		}
	})

	t.Run("OR-J06-S187/charge-after-cancel-enriches-evidence-and-guards-legacy-timestamps-and-180d-window", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		now := a.clock.Now().UTC().Truncate(time.Second)
		priceRef := ccbillMemberPrice(t, a.alpha)
		priceObj, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", priceRef)
		require.NoError(t, err)
		psp := railPSP(t, a.world, "ccbill")
		productID := priceObj.ProductID.UUID()
		priceID := priceUUID(t, a.world, productID)
		customer := uuid.MustParse(a.alice.ID)

		// 1. Dirty legacy canceled_at < started_at: normal charge before ended_at
		// raises nothing; recent charge after ended_at raises enriched incident
		// without leaking the bogus pre-start canceled_at.
		started := now.Add(-60 * 24 * time.Hour)
		dirtyCanceled := now.Add(-400 * 24 * time.Hour)
		ended := now.Add(-10 * 24 * time.Hour)
		subID := fixtureSubscription(t, a.world, customer, productID, priceID, psp, "ccbill", "provider", started, ended, &ended)
		_, err = a.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" SET canceled_at = $3, ended_at = $4, rail_subscription_id = 'ccbill-dirty-1' WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), subID, dirtyCanceled, ended)
		require.NoError(t, err)

		normalAt := now.Add(-20 * 24 * time.Hour)
		recordBill(t, a.world, observed.Bill{
			PSPID: psp, CustomerID: customer, SubscriptionID: &subID, Owner: observed.OwnerProvider, Kind: "renewal",
			SourceKind: "ccbill_rebill", SourceKey: "dirty-before-end", Currency: "USD", Total: 23_000_000,
			PeriodStart: normalAt, PeriodEnd: normalAt.Add(30 * 24 * time.Hour), DueAt: normalAt,
			Lines: []observed.Line{{PriceID: &priceID, ProductID: &productID, Description: "Plan", Quantity: ptr(1), UnitAmount: 23_000_000, Amount: 23_000_000, BillingIntervalHours: ptr(720)}},
			Payment: &gen.BillingPayment{CustomerID: customer, SubscriptionID: &subID, Rail: new(string(models.RailCCBill)), TransactionID: "ccbill-normal-before-end",
				Amount: 23_000_000, Currency: "USD", OccurredAt: normalAt},
			Settled: true, SettlementSource: "cash",
		}, now)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.PullChargeAfterCancel, "", ""),
			"dirty canceled_at < started_at must not flag normal charges before ended_at")

		lateAt := now.Add(-2 * time.Hour)
		late := recordBill(t, a.world, observed.Bill{
			PSPID: psp, CustomerID: customer, SubscriptionID: &subID, Owner: observed.OwnerProvider, Kind: "renewal",
			SourceKind: "ccbill_rebill", SourceKey: "dirty-after-end", Currency: "USD", Total: 23_000_000,
			PeriodStart: lateAt, PeriodEnd: lateAt.Add(30 * 24 * time.Hour), DueAt: lateAt,
			Lines: []observed.Line{{PriceID: &priceID, ProductID: &productID, Description: "Plan", Quantity: ptr(1), UnitAmount: 23_000_000, Amount: 23_000_000, BillingIntervalHours: ptr(720)}},
			Payment: &gen.BillingPayment{CustomerID: customer, SubscriptionID: &subID, Rail: new(string(models.RailCCBill)), TransactionID: "ccbill-late-after-end",
				Amount: 23_000_000, Currency: "USD", OccurredAt: lateAt},
			Settled: true, SettlementSource: "cash",
		}, now)
		found := incidentsOf(t, a.alpha, incidents.PullChargeAfterCancel, "", "")
		require.Len(t, found, 1)
		ev := found[0].Evidence
		require.Equal(t, billing.CustomerID(customer).String(), ev["customer_id"])
		require.Equal(t, billing.SubscriptionID(subID).String(), ev["subscription_id"])
		require.Equal(t, billing.PaymentID(late.Payment.ID).String(), ev["payment_id"])
		require.Equal(t, billing.InvoiceID(late.Invoice.ID).String(), ev["invoice_id"])
		require.Equal(t, "23000000", ev["amount"])
		require.Equal(t, "USD", ev["currency"])
		require.Equal(t, lateAt.Format(time.RFC3339), ev["charged_at"])
		require.Equal(t, ended.Format(time.RFC3339), ev["ended_at"])
		require.NotContains(t, ev, "canceled_at", "dirty pre-start canceled_at must not be surfaced")
		require.Equal(t, "user", ev["end_reason"])
		require.NotNil(t, found[0].Action)
		require.Contains(t, *found[0].Action, "23.00 USD")
		require.Contains(t, *found[0].Action, "Refund this charge")

		// 2. Historical charge older than 180 days raises nothing on either path.
		oldStart := now.Add(-260 * 24 * time.Hour)
		oldCancel := now.Add(-220 * 24 * time.Hour)
		oldChargeAt := now.Add(-200 * 24 * time.Hour)
		oldSubID := fixtureSubscription(t, a.world, customer, productID, priceID, psp, "ccbill", "provider", oldStart, oldCancel, &oldCancel)
		recordBill(t, a.world, observed.Bill{
			PSPID: psp, CustomerID: customer, SubscriptionID: &oldSubID, Owner: observed.OwnerProvider, Kind: "renewal",
			SourceKind: "ccbill_rebill", SourceKey: "ancient-after-cancel", Currency: "USD", Total: 23_000_000,
			PeriodStart: oldChargeAt, PeriodEnd: oldChargeAt.Add(30 * 24 * time.Hour), DueAt: oldChargeAt,
			Lines: []observed.Line{{PriceID: &priceID, ProductID: &productID, Description: "Plan", Quantity: ptr(1), UnitAmount: 23_000_000, Amount: 23_000_000, BillingIntervalHours: ptr(720)}},
			Payment: &gen.BillingPayment{CustomerID: customer, SubscriptionID: &oldSubID, Rail: new(string(models.RailCCBill)), TransactionID: "ccbill-ancient-after-cancel",
				Amount: 23_000_000, Currency: "USD", OccurredAt: oldChargeAt},
			Settled: true, SettlementSource: "cash",
		}, now)
		rt := internalengine.Graph(a.engine).Runtime
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			oldSub, err := subscriptions.NewSubscriptionRepo(rt.DB).GetByID(ctx, oldSubID)
			if err != nil {
				return err
			}
			return reconcile.RaiseRefundAfterCancel(ctx, rt.DB, oldSub, "ccbill-ancient-after-cancel", now)
		}))
		require.Len(t, incidentsOf(t, a.alpha, incidents.PullChargeAfterCancel, "", ""), 1,
			"charges older than 180 days must not raise pull.charge.after_cancel")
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
	})
	price := ccbillMemberPrice(t, a.alpha)
	due := rebill.Add(-time.Hour)
	member, sale := legacyCCBillMember(customerOf(a.alice), price, ccbillStored, "0812233445566778801", due)
	member.End = &billing.DeclaredEnd{At: due, CanceledAt: &due, EndReason: billing.EndReasonUser}
	importLegacyCCBill(t, a, a.clock.Now())(member, sale)
	return a, feed, member, due
}

// chargeAfterCancelRefund checks member's one charge has its refund
// incident and no engine issue.
func chargeAfterCancelRefund(t *testing.T, a *authorityWorld, member billing.DeclaredSubscription) {
	t.Helper()
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: member.Customer})
	require.NoError(t, err)
	require.Len(t, payments.Items, 1)
	after := incidentsOf(t, a.alpha, incidents.PullChargeAfterCancel, "", "")
	require.Len(t, after, 1)
	require.Equal(t, "payment:"+payments.Items[0].ID.UUID().String(), after[0].Subject)
	require.Equal(t, "critical", after[0].Severity)
	require.Equal(t, []string{string(incidents.ActionRefundCharge)}, after[0].Actions)
	require.Empty(t, incidentsOf(t, a.alpha, incidents.ChargeUnexpected, intents.ChargeAfterCancel, ""), "a provider's charge is never the engine's own")
}
