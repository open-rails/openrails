//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// operator runs one controls command for the merchant (or --all-merchants)
// as a trusted operator would.
func operator(t *testing.T, w *world, control, value, merchant, reason string) string {
	t.Helper()
	target := []string{"--merchant", merchant}
	if merchant == "" {
		target = []string{"--all-merchants"}
	}
	return hostCLI(t, w, append(append([]string{"merchant", control, value}, target...), "--by", "critical operator", "--reason", reason)...)
}

func merchantRef(id billing.MerchantID) string { return "id:" + id.String() }

// controlsHistory is the merchant's controls entries, oldest first.
func controlsHistory(t *testing.T, client *openrails.Client) []billing.LogEntry {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.LogEntry]](t.Context(), client, "ListChanges", billing.LogListParams{ObjectType: billing.LogObjectControls})
	require.NoError(t, err)
	entries := page.Items
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	return entries
}

// changedField is one field of a controls entry, before and after.
func changedField(t *testing.T, entry billing.LogEntry, field string) (before, after any) {
	t.Helper()
	var changes struct {
		Fields map[string]struct {
			Before any `json:"before"`
			After  any `json:"after"`
		} `json:"fields"`
	}
	require.NoError(t, json.Unmarshal(entry.Changes, &changes))
	change, ok := changes.Fields[field]
	require.True(t, ok, "entry %s changes %s: %s", entry.ID, field, entry.Changes)
	return change.Before, change.After
}

// heldDelete is one NMI delete as its ledger row stands.
type heldDelete struct {
	Status        string
	Attempts      int
	NextAttemptAt time.Time
	Reason        *string
	BlockedBy     *uuid.UUID
	UpdatedAt     time.Time
}

// nmiDeletes is the world's NMI deletes, oldest first.
func nmiDeletes(t *testing.T, w *world) []heldDelete {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT status, attempts, next_attempt_at, last_failure_reason, blocked_by, updated_at FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+
		" WHERE intent_type = 'provider_cancel' ORDER BY id")
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[heldDelete])
	require.NoError(t, err)
	return out
}

// heldByWrites reports n deletes waiting on the merchant's readonly writes,
// for reason.
func heldByWrites(t *testing.T, w *world, n int, reason string) bool {
	t.Helper()
	held := nmiDeletes(t, w)
	if len(held) != n {
		return false
	}
	for _, d := range held {
		if d.Status != "pending" || d.BlockedBy == nil || d.Reason == nil || !strings.HasPrefix(*d.Reason, "write posture readonly") || !strings.Contains(*d.Reason, reason) {
			return false
		}
		if typ, subject := holdKind(t, w, *d.BlockedBy); typ != incidents.HoldControls || subject != incidents.ControlReadonly {
			return false
		}
	}
	return true
}

// canceledNMIMemberships imports alice's and bob's weekly NMI memberships
// and cancels both as their customers: two NMI deletes, due at the period
// end's safety margin. It returns that instant and their schedules.
func canceledNMIMemberships(t *testing.T, a *authorityWorld, p *nmiJournal) (time.Time, []string) {
	t.Helper()
	bob := customerOf(a.bob)
	sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, func(book *billing.DeclaredBilling) {
		nmiMember(t, p, book, book.Subscriptions[0].Price, bob, "bob-nmi-membership")
	})
	bobs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: bob})
	require.NoError(t, err)
	require.Len(t, bobs.Items, 1)
	for _, cancel := range []struct {
		sub   billing.SubscriptionID
		token string
	}{{sub.ID, a.aliceToken}, {bobs.Items[0].ID, a.bobToken}} {
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+cancel.sub.String()+"/cancel", cancel.token, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
	}
	return sub.CurrentPeriodEndsAt.Add(-subscriptions.NMIDeleteSafetyMargin), []string{*sub.RailSubscriptionID, *bobs.Items[0].RailSubscriptionID}
}

// logged is the records of msg logs holds.
func logged(t *testing.T, logs *capturedLogs, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, record := range logs.records(t) {
		if record["msg"] == msg {
			out = append(out, record)
		}
	}
	return out
}

// schedulesLive requires every one of schedules still billing at NMI.
func schedulesLive(t *testing.T, p *nmiJournal, schedules []string) {
	t.Helper()
	for _, schedule := range schedules {
		require.True(t, p.core.ScheduleLive(schedule), "readonly reaches no provider")
	}
}

// schedulesDeleted reports every one of schedules deleted at NMI.
func schedulesDeleted(p *nmiJournal, schedules []string) bool {
	for _, schedule := range schedules {
		if p.core.ScheduleLive(schedule) {
			return false
		}
	}
	return true
}

func TestMerchantControls(t *testing.T) {
	t.Run("OR-J06-S74/a-signup-under-limited-writes-charges-and-its-first-renewal-waits-for-full", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		operator(t, a.world, "writes", "limited", merchantRef(a.alpha.MerchantID()), "incident: duplicate charges suspected")
		sub := buyMembership(t, a, a.alpha, p, 24)
		require.Equal(t, billing.SubscriptionStatus("active"), sub.Status, "the signup creates its subscription")
		require.Len(t, p.effects(t), 1, "the signup's first charge is the customer's own: it never waits")
		due := *sub.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		held, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionStatus("active"), held.Status)
		sameInstant(t, due, *held.CurrentPeriodEndsAt, "the held renewal waits")
		require.Len(t, p.effects(t), 1, "nothing reaches the provider while writes are limited")
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["membership:paid"], "access is kept while the renewal waits")
		operator(t, a.world, "writes", "full", merchantRef(a.alpha.MerchantID()), "incident resolved")
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)
	})
	t.Run("OR-J06-S75/a-dunning-retry-waits-under-limited-writes-and-retries-after-full", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		declined := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, declined.Dunning)
		require.NotNil(t, declined.Dunning.NextRetryAt)
		nextRetry := *declined.Dunning.NextRetryAt
		require.False(t, nextRetry.Before(due.Add(24*time.Hour)))
		attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		operator(t, a.world, "writes", "limited", merchantRef(a.alpha.MerchantID()), "incident")
		p.core.SetDecline("4242", "")
		a.clock.advanceTo(nextRetry)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		waiting, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, waiting.Items, len(attempts.Items), "the due retry waits while writes are limited")
		subscriptionState(t, a, sub.ID, "past_due")
		require.Len(t, p.effects(t), 1)
		operator(t, a.world, "writes", "full", merchantRef(a.alpha.MerchantID()), "incident resolved")
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)
	})
	t.Run("OR-J06-S76/scheduled-usage-collection-waits-under-limited-writes-and-collects-after-full", func(t *testing.T) {
		a, p, customer := usageBillingWorld(t, false)
		operator(t, a.world, "writes", "limited", merchantRef(a.alpha.MerchantID()), "incident")
		oneUsage(t, a.alpha, usageInput(customer, "held-usage", 3))
		a.clock.Advance(time.Second)
		fleet := startFleet(t, a.world)
		runUsageDue(t, fleet)
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, invoices.Items, 1, "the usage is billed")
		require.NotEqual(t, billing.InvoicePaid, invoices.Items[0].Status, "and its collection waits")
		p.money(t, 0, 0)
		operator(t, a.world, "writes", "full", merchantRef(a.alpha.MerchantID()), "incident resolved")
		runUsageDue(t, fleet)
		eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond)
		p.money(t, 1, 3000)
	})
	t.Run("OR-J06-S77/limited-writes-never-hold-what-a-person-asks-for", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		operator(t, a.world, "writes", "limited", merchantRef(a.alpha.MerchantID()), "incident")
		price := upgradePrice(t, a, sub)
		a.clock.Advance(12 * time.Hour)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID},
			map[string]string{"Idempotency-Key": "held-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, "a customer's immediate upgrade charges now: %s", raw)
		require.Len(t, p.effects(t), 2)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.NotEmpty(t, payments.Items)
		armDestructive(t, a, true)
		refund, err := a.alpha.Payments().Refund(t.Context(), payments.Items[len(payments.Items)-1].ID, billing.RefundPaymentParams{Full: true, Reason: "Refund under limited writes"}, openrails.WithIdempotencyKey("held-staff-refund"))
		require.NoError(t, err, "a staff refund runs under limited writes")
		require.Negative(t, parseUSD(t, refund.Amount))
		eventually(t, func() bool {
			for _, effect := range p.effects(t) {
				if effect.Kind == "refund" {
					return true
				}
			}
			return false
		}, 15*time.Second, 20*time.Millisecond, "the refund reaches the provider")
	})
	t.Run("OR-J06-S78/all-merchants-sets-every-merchant-and-each-change-is-history", func(t *testing.T) {
		w := newWorld(t, fullWrites)
		out := operator(t, w, "writes", "limited", "", "platform incident")
		for _, slug := range []string{"alpha", "beta"} {
			require.Contains(t, out, "merchant "+slug+": writes limited, destructive disarmed, catalog from dashboard (changed by critical operator)")
		}
		require.Contains(t, operator(t, w, "writes", "limited", "", "platform incident"), "merchant alpha: writes limited, destructive disarmed, catalog from dashboard (unchanged)",
			"a control already set is not changed again")
		operator(t, w, "writes", "readonly", merchantRef(w.beta.MerchantID()), "beta review")
		operator(t, w, "writes", "full", "", "incident resolved")
		listing := hostCLI(t, w, "merchant", "controls")
		require.Regexp(t, `alpha\s+full\s+disarmed`, listing)
		require.Regexp(t, `beta\s+full\s+disarmed`, listing)
		for _, client := range []*openrails.Client{w.alpha, w.beta} {
			entries := controlsHistory(t, client)
			want := 2
			if client == w.beta {
				want = 3
			}
			require.Len(t, entries, want, "one entry per change, none for an unchanged control")
			before, after := changedField(t, entries[0], "writes")
			require.Equal(t, "full", before)
			require.Equal(t, "limited", after)
			require.Equal(t, billing.LogSourceCLI, entries[0].Source)
			require.Equal(t, client.MerchantID().String(), entries[0].ObjectID)
			require.Equal(t, "platform incident", *entries[0].Reason)
			_, by := changedField(t, entries[0], "changed_by")
			require.Equal(t, "critical operator", by)
			before, after = changedField(t, entries[len(entries)-1], "writes")
			wantBefore := "limited"
			if client == w.beta {
				wantBefore = "readonly"
			}
			require.Equal(t, wantBefore, before)
			require.Equal(t, "full", after)
		}
		before, after := changedField(t, controlsHistory(t, w.beta)[1], "writes")
		require.Equal(t, "limited", before)
		require.Equal(t, "readonly", after)
		_, err := hostCLIResult(t, w, "merchant", "writes", "limited", "--all-merchants", "--by", "critical operator")
		require.Error(t, err, "a change needs its reason")
		retiredOut, err := hostCLIResult(t, w, "merchant", "rebills", "hold", "--all-merchants", "--by", "critical operator", "--reason", "retired")
		require.Error(t, err, "retired `merchant rebills` must fail loudly")
		require.Contains(t, retiredOut+err.Error(), "openrails merchant writes limited")
	})
	t.Run("OR-J06-S79/destructive-arming-is-each-merchants-own", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		schedule := *sub.RailSubscriptionID
		n := &nmiEnds{a: a, p: p, sub: sub, schedule: schedule, vault: p.core.Schedule(schedule).Vault, due: *sub.CurrentPeriodEndsAt}
		database := worldDB(t, a.world)
		gate := destructive.New(database)
		for _, id := range []billing.MerchantID{a.alpha.MerchantID(), a.beta.MerchantID()} {
			v := gate.CheckMerchant(t.Context(), id.UUID())
			require.False(t, v.Allowed, "a merchant starts disarmed")
			require.False(t, v.EnforceArmed, "and its pulls advisory")
		}
		operator(t, a.world, "destructive", "arm", merchantRef(a.beta.MerchantID()), "beta reviewed")
		require.True(t, gate.CheckMerchant(t.Context(), a.beta.MerchantID().UUID()).Allowed)
		require.False(t, gate.CheckMerchant(t.Context(), a.alpha.MerchantID().UUID()).Allowed, "arming beta arms nothing of alpha's")
		fleet := quietFleet(t, a.world)
		n.declineRenewal(t, fleet, "202")
		n.dunToEnd(t, fleet)
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""), "ending it queues the NMI schedule's delete")
		a.clock.Advance(8 * 24 * time.Hour)
		wakeOperations(t, fleet)
		eventually(t, func() bool {
			return allHeld(t, a.world, a.alpha, "provider_cancel", 1, incidents.HoldControls, incidents.ControlDisarmed)
		}, 20*time.Second, 50*time.Millisecond, "alpha's provider delete waits while only beta is armed")
		require.True(t, p.core.ScheduleLive(schedule), "arming beta sends nothing of alpha's")
		operator(t, a.world, "destructive", "arm", merchantRef(a.alpha.MerchantID()), "alpha reviewed")
		v := gate.CheckMerchant(t.Context(), a.alpha.MerchantID().UUID())
		require.True(t, v.Allowed)
		require.True(t, v.EnforceArmed, "one control arms destructive actions and enforcing pulls")
		operator(t, a.world, "destructive", "disarm", merchantRef(a.beta.MerchantID()), "beta incident")
		require.False(t, gate.CheckMerchant(t.Context(), a.beta.MerchantID().UUID()).Allowed)
		require.True(t, gate.CheckMerchant(t.Context(), a.alpha.MerchantID().UUID()).Allowed, "disarming beta leaves alpha armed")
		eventually(t, func() bool { return !p.core.ScheduleLive(schedule) }, 20*time.Second, 20*time.Millisecond, "arming alpha sends its held delete")
	})
	t.Run("OR-J06-S80/export-and-restore-set-writes-readonly-and-an-armed-destination-is-refused", func(t *testing.T) {
		source := newWorld(t, fullWrites)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "controls-archive"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		require.Regexp(t, `alpha\s+readonly\s+disarmed`, hostCLI(t, source, "merchant", "controls", "--merchant", merchantRef(source.alpha.MerchantID())), "export leaves its source readonly")
		target, client := archiveTarget(t, source)
		ref := merchantRef(client.MerchantID())
		operator(t, target, "destructive", "arm", ref, "armed too early")
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.Error(t, err, "an armed destination is refused")
		grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, grants.Items)
		operator(t, target, "destructive", "disarm", ref, "disarmed for the restore")
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		require.Regexp(t, `restored-source\s+readonly\s+disarmed`, hostCLI(t, target, "merchant", "controls", "--merchant", ref), "a restore lands readonly and disarmed")
		operator(t, target, "writes", "full", ref, "the source is stopped")
		require.Regexp(t, `restored-source\s+full\s+disarmed`, hostCLI(t, target, "merchant", "controls", "--merchant", ref), "writes full enables billing while destructive stays disarmed")
		entries := controlsHistory(t, client)
		require.NotEmpty(t, entries)
		_, after := changedField(t, entries[len(entries)-1], "writes")
		require.Equal(t, "full", after)
	})
	t.Run("OR-J06-S81/unreadable-controls-deny-writes-and-destructive-actions", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		setControl(t, a.world, "destructive_armed", true, a.alpha.MerchantID())
		database := worldDB(t, a.world)
		view := controls.View{DB: database}
		mid := a.alpha.MerchantID().UUID()
		require.False(t, view.Posture(t.Context(), mid).Limited())
		require.True(t, destructive.New(database).CheckMerchant(t.Context(), mid).Allowed)
		input := saleInput(t, a, p)
		_, err := a.pool.Exec(t.Context(), "ALTER TABLE "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" RENAME COLUMN writes TO writes_away")
		require.NoError(t, err)
		require.True(t, view.Posture(t.Context(), mid).ReadOnly(), "unreadable writes are readonly")
		require.False(t, destructive.New(database).CheckMerchant(t.Context(), mid).Allowed, "unreadable arming is disarmed")
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "unreadable-controls"})
		require.NotEqual(t, http.StatusCreated, status, string(raw))
		require.Empty(t, p.effects(t), "nothing reaches the provider")
	})
	t.Run("OR-J06-S97/an-operation-the-writes-hold-waits-for-them-and-raising-them-runs-it", func(t *testing.T) {
		const waiting = "provider operations wait on a holding incident; it closing runs them"
		for _, c := range []struct{ name, raise, held string }{
			{"full", "full", "(processor review)"},
			{"limited", "limited", "(processor review)"},
			// Its controls as OpenRails creates a merchant: readonly.
			{"as-created", "full", "the merchant's writes are readonly: "},
		} {
			t.Run(c.name, func(t *testing.T) {
				raise := c.raise
				logs := &capturedLogs{}
				a, p := newNMIWorld(t, func(w *world) { w.deps.Logger = slog.New(slog.NewJSONHandler(logs, nil)) })
				deleteAt, schedules := canceledNMIMemberships(t, a, p)
				if c.name == "as-created" {
					_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" SET writes = DEFAULT, destructive_armed = DEFAULT WHERE id = $1", a.alpha.MerchantID().UUID())
					require.NoError(t, err)
					require.Regexp(t, `alpha\s+readonly\s+disarmed`, hostCLI(t, a.world, "merchant", "controls", "--merchant", merchantRef(a.alpha.MerchantID())))
				} else {
					operator(t, a.world, "writes", "readonly", merchantRef(a.alpha.MerchantID()), "processor review")
				}
				fleet := quietFleet(t, a.world)
				a.clock.advanceTo(deleteAt.Add(time.Minute))
				heldAt := a.clock.Now()
				eventually(t, func() bool {
					wakeJobs(t, fleet, "openrails.provider_operation")
					return heldByWrites(t, a.world, 2, c.held)
				}, 20*time.Second, 100*time.Millisecond, "each held delete waits on the writes, with no next attempt")
				settleOperations(t, fleet)
				schedulesLive(t, p, schedules)

				// Hours on, its wakes and the overdue scan leave it as it is.
				held := nmiDeletes(t, a.world)
				a.clock.advanceTo(heldAt.Add(2 * time.Hour))
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				settleOperations(t, fleet)
				wakeJobs(t, fleet, "openrails.provider_operation")
				settleOperations(t, fleet)
				same(t, held, nmiDeletes(t, a.world), "nothing retries a held delete before the writes change")
				schedulesLive(t, p, schedules)
				waits := logged(t, logs, waiting)
				require.Len(t, waits, 1, "the merchant's held operations log once: %s", logs.text())
				require.Equal(t, a.alpha.MerchantID().String(), waits[0]["merchant_id"])
				require.Equal(t, incidents.HoldControls, waits[0]["type"])
				for _, record := range logged(t, logs, "intent parked (stays pending)") {
					require.NotEqual(t, "provider_cancel", record["intent_type"], "a held delete logs no park of its own")
				}
				require.Empty(t, logged(t, logs, "provider operation an hour past due; its wake is queued again"))

				// The change of writes wakes them; nothing else does.
				operator(t, a.world, "writes", raise, merchantRef(a.alpha.MerchantID()), "processor review done")
				eventually(t, func() bool { return schedulesDeleted(p, schedules) }, 20*time.Second, 100*time.Millisecond,
					"raising the writes to %s runs the customers' deletes", raise)
				for _, schedule := range schedules {
					require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
				}
				// NMI answers before the ledger records it.
				eventually(t, func() bool {
					for _, done := range nmiDeletes(t, a.world) {
						if done.Status != "succeeded" {
							return false
						}
					}
					return true
				}, 20*time.Second, 100*time.Millisecond, "each delete is recorded as succeeded")
			})
		}
	})
	t.Run("OR-J06-S148/a-new-merchant-is-readonly-and-disarmed-on-its-row", func(t *testing.T) {
		w := newWorld(t, asCreated)
		database := worldDB(t, w)
		view := controls.View{DB: database}
		for _, client := range []*openrails.Client{w.alpha, w.beta} {
			mid := client.MerchantID()
			var writes string
			var armed bool
			var firstPull *time.Time
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT writes, destructive_armed, first_pull_completed_at FROM "+
				pgx.Identifier{w.schema, "merchants"}.Sanitize()+" WHERE id = $1", mid.UUID()).Scan(&writes, &armed, &firstPull))
			require.Equal(t, "readonly", writes, "a new merchant writes nothing")
			require.False(t, armed, "its destructive actions are disarmed")
			require.Nil(t, firstPull)
			requireNewMerchantControls(t, client)
			require.Empty(t, controlsHistory(t, client), "no change is recorded")
			require.True(t, view.Posture(t.Context(), mid.UUID()).ReadOnly())
			require.False(t, destructive.New(database).CheckMerchant(t.Context(), mid.UUID()).Allowed)
		}
	})
	t.Run("OR-J06-S149/each-switch-change-is-recorded-with-its-actor-and-reason-and-takes-effect", func(t *testing.T) {
		a, _ := newPaymentWorld(t, asCreated)
		database := worldDB(t, a.world)
		view := controls.View{DB: database}
		gate := destructive.New(database)
		mid := a.alpha.MerchantID().UUID()
		stored := func(column string) any {
			t.Helper()
			var value any
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT "+pgx.Identifier{column}.Sanitize()+" FROM "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" WHERE id = $1", mid).Scan(&value))
			return value
		}
		for i, step := range []struct {
			column        string
			before, after any
			reason        string
			inEffect      func() bool
		}{
			{"writes", "readonly", "limited", "checkouts reviewed", func() bool { p := view.Posture(t.Context(), mid); return !p.ReadOnly() && p.Limited() }},
			{"writes", "limited", "full", "the PSP is reviewed", func() bool { return !view.Posture(t.Context(), mid).Limited() }},
			{"destructive_armed", false, true, "the first pull's findings are reviewed", func() bool { return gate.CheckMerchant(t.Context(), mid).Allowed }},
		} {
			require.Equal(t, step.before, stored(step.column))
			require.False(t, step.inEffect(), "%s is not in effect before its change", step.column)
			status, raw := a.request(t, http.MethodPatch, "/v1/controls", a.aliceToken, map[string]any{step.column: step.after, "reason": step.reason})
			require.Equal(t, http.StatusOK, status, string(raw))
			var c ops.MerchantControls
			require.NoError(t, json.Unmarshal(raw, &c))
			require.Equal(t, a.alice.ID, *c.ChangedBy)
			require.Equal(t, step.reason, *c.Reason)
			require.Equal(t, step.after, stored(step.column), "the merchant's row holds the change")
			require.True(t, step.inEffect(), "%s takes effect", step.column)
			entries := controlsHistory(t, a.alpha)
			require.Len(t, entries, i+1, "one entry per change")
			entry := entries[i]
			require.True(t, strings.HasPrefix(string(entry.Actor), "staff:"), "the person who changed it: %s", entry.Actor)
			require.Equal(t, billing.LogSourceConsole, entry.Source)
			require.Equal(t, step.reason, *entry.Reason)
			require.True(t, c.ChangedAt.Equal(entry.OccurredAt), "the controls' last change is the history's: %s, %s", c.ChangedAt, entry.OccurredAt)
			before, after := changedField(t, entry, step.column)
			require.Equal(t, step.before, before)
			require.Equal(t, step.after, after)
			_, by := changedField(t, entry, "changed_by")
			require.Equal(t, a.alice.ID, by)
		}
	})
	t.Run("OR-J06-S98/arming-a-copy-of-the-book-runs-what-the-copy-held", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub := nmiMembershipOn(t, a, p, catalog.Value(168))
		schedule := *sub.RailSubscriptionID
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		// The book was armed in another schema: this one is a copy.
		_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "book_identity"}.Sanitize()+" SET schema_oid = 0")
		require.NoError(t, err)
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(-subscriptions.NMIDeleteSafetyMargin + time.Minute))
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return heldByWrites(t, a.world, 1, "copy of the billing book")
		}, 20*time.Second, 100*time.Millisecond, "the copy holds the delete on its writes")
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule))
		hostCLI(t, a.world, "book", "arm", "--by", "critical verified operator")
		eventually(t, func() bool { return !p.core.ScheduleLive(schedule) }, 20*time.Second, 100*time.Millisecond, "arming the book runs the delete the copy held")
		require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
	})
	t.Run("OR-J06-S185/an-embedded-host-arms-a-copy-of-the-book-and-it-runs-what-the-copy-held", func(t *testing.T) {
		a, p := newNMIWorld(t)
		bookArmed := func() bool {
			t.Helper()
			book, err := a.engine.BookStatus(t.Context())
			require.NoError(t, err)
			return book.Armed
		}
		require.True(t, bookArmed(), "the database the book was created in is its live copy")
		sub := nmiMembershipOn(t, a, p, catalog.Value(168))
		schedule := *sub.RailSubscriptionID
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		// The book was armed in another schema: this one is a copy.
		identity := pgx.Identifier{a.schema, "book_identity"}.Sanitize()
		_, err := a.pool.Exec(t.Context(), "UPDATE "+identity+" SET schema_oid = 0")
		require.NoError(t, err)
		require.False(t, bookArmed(), "a copy is not armed")
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(-subscriptions.NMIDeleteSafetyMargin + time.Minute))
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return heldByWrites(t, a.world, 1, "copy of the billing book")
		}, 20*time.Second, 100*time.Millisecond, "the copy holds the delete on its writes")
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule), "the copy sends nothing")

		var refusal *billing.StatusError
		require.ErrorAs(t, a.engine.ArmBook(t.Context(), billing.ArmBookParams{By: "  "}), &refusal, "arming names who attests it")
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.False(t, bookArmed(), "a refused arming arms nothing")

		require.NoError(t, a.engine.ArmBook(t.Context(), billing.ArmBookParams{By: " embedded operator "}))
		require.True(t, bookArmed(), "the armed copy is the live one")
		var by string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT armed_by FROM "+identity+" WHERE singleton").Scan(&by))
		require.Equal(t, "embedded operator", by)
		eventually(t, func() bool { return !p.core.ScheduleLive(schedule) }, 20*time.Second, 100*time.Millisecond, "arming the book runs the delete the copy held")
		require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
	})
	t.Run("OR-J06-S99/a-system-delete-a-disarmed-merchant-holds-waits-on-the-arming-and-arming-runs-it", func(t *testing.T) {
		n := newNMIEnds(t)
		fleet := startFleet(t, n.a.world)
		n.declineRenewal(t, fleet, "202")
		n.dunToEnd(t, fleet)
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""), "ending it queues the NMI schedule's delete")
		operator(t, n.a.world, "destructive", "disarm", merchantRef(n.a.alpha.MerchantID()), "review the deletes")
		n.a.clock.Advance(8 * 24 * time.Hour)
		wakeOperations(t, fleet)
		eventually(t, func() bool {
			return allHeld(t, n.a.world, n.a.alpha, "provider_cancel", 1, incidents.HoldControls, incidents.ControlDisarmed)
		}, 20*time.Second, 50*time.Millisecond,
			"the delete waits on the arming, not a retry")
		// Woken before the arming, it stays held.
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.True(t, n.p.core.ScheduleLive(n.schedule), "disarmed: nothing is sent")

		// Arming runs it; nothing else is asked to.
		operator(t, n.a.world, "destructive", "arm", merchantRef(n.a.alpha.MerchantID()), "deletes reviewed")
		eventually(t, func() bool { return !n.p.core.ScheduleLive(n.schedule) }, 20*time.Second, 20*time.Millisecond, "arming sends the held delete")
		eventually(t, func() bool { return n.intents(t, "provider_cancel", "succeeded") == 1 }, 20*time.Second, 20*time.Millisecond, "the delete is recorded done")
	})
	t.Run("OR-J06-S188/a-refund-a-disarmed-merchant-holds-returns-pending-and-arming-runs-it", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.NotEmpty(t, payments.Items)
		paymentID := payments.Items[0].ID

		fleet := startFleet(t, a.world)
		status, raw := a.request(t, http.MethodPost, "/v1/payments/"+paymentID.String()+"/refunds", a.aliceToken,
			billing.RefundPaymentParams{Full: true, Reason: "Refund while disarmed"},
			map[string]string{"Idempotency-Key": "disarmed-refund"})
		require.Equal(t, http.StatusAccepted, status, "disarmed merchant parks the refund as 202 Accepted: %s", string(raw))
		var pending billing.Payment
		require.NoError(t, json.Unmarshal(raw, &pending))
		require.Equal(t, billing.PaymentPending, pending.Status)

		eventually(t, func() bool {
			return allHeld(t, a.world, a.alpha, "refund", 1, incidents.HoldControls, incidents.ControlDisarmed)
		}, 15*time.Second, 50*time.Millisecond, "the refund waits on hold.controls/disarmed")
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		for _, effect := range p.effects(t) {
			require.NotEqual(t, "refund", effect.Kind, "disarmed: no refund reaches the provider")
		}

		operator(t, a.world, "destructive", "arm", merchantRef(a.alpha.MerchantID()), "refunds reviewed")
		eventually(t, func() bool {
			for _, effect := range p.effects(t) {
				if effect.Kind == "refund" {
					return true
				}
			}
			return false
		}, 20*time.Second, 20*time.Millisecond, "arming sends the held refund")
		eventually(t, func() bool {
			got, err := a.alpha.Payments().Get(t.Context(), pending.ID)
			return err == nil && got.Status == billing.PaymentSucceeded
		}, 20*time.Second, 20*time.Millisecond, "the refund settles as succeeded")
	})
	t.Run("OR-J06-S194/one-held-staff-refund-is-released-by-destructive-confirmation-without-arming", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.NotEmpty(t, payments.Items)
		paymentID := payments.Items[0].ID

		fleet := startFleet(t, a.world)
		for _, key := range []string{"disarmed-partial-refund-1", "disarmed-partial-refund-2"} {
			status, raw := a.request(t, http.MethodPost, "/v1/payments/"+paymentID.String()+"/refunds", a.aliceToken,
				billing.RefundPaymentParams{Amount: decUSD(2_000_000), Reason: "Partial refund while disarmed"},
				map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusAccepted, status, string(raw))
		}
		eventually(t, func() bool {
			return allHeld(t, a.world, a.alpha, "refund", 2, incidents.HoldControls, incidents.ControlDisarmed)
		}, 15*time.Second, 50*time.Millisecond, "both refunds wait on hold.controls/disarmed")

		pending := getPendingActionsHTTP(t, a, a.aliceToken)
		var refundIDs []billing.ProviderOperationID
		for _, item := range pending.Items {
			if item.Kind != "refund" {
				continue
			}
			require.True(t, item.CanApprove, "held staff refund must be approvable")
			require.True(t, item.RequiresDestructiveConfirm, "held staff refund must require destructive confirmation")
			opID, err := billing.ParseProviderOperationID(item.ID)
			require.NoError(t, err)
			refundIDs = append(refundIDs, opID)
		}
		require.Len(t, refundIDs, 2)

		refundEffects := func() int {
			n := 0
			for _, effect := range p.effects(t) {
				if effect.Kind == "refund" {
					n++
				}
			}
			return n
		}

		skipped, err := a.alpha.Merchant().ApprovePendingActions(t.Context(), billing.ApprovePendingActionsParams{
			IDs:    []billing.ProviderOperationID{refundIDs[0]},
			Reason: "try without destructive confirmation",
		})
		require.NoError(t, err)
		require.Empty(t, skipped.Approved)
		require.Len(t, skipped.Skipped, 1)
		require.Equal(t, refundIDs[0].String(), skipped.Skipped[0].ID)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, 0, refundEffects(), "without destructive confirmation no refund reaches the provider")

		approved, err := a.alpha.Merchant().ApprovePendingActions(t.Context(), billing.ApprovePendingActionsParams{
			IDs:                  []billing.ProviderOperationID{refundIDs[0]},
			Reason:               "confirm single held staff refund",
			DestructiveConfirmed: true,
		})
		require.NoError(t, err)
		require.Equal(t, []billing.ProviderOperationID{refundIDs[0]}, approved.Approved)
		eventually(t, func() bool { return refundEffects() == 1 }, 20*time.Second, 20*time.Millisecond, "first refund reaches the provider")
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, 1, refundEffects(), "no second refund reaches the provider")
		var held int
		for _, op := range opsOf(t, a.world, "refund") {
			if op.ID == refundIDs[1].UUID() {
				require.Equal(t, "pending", op.Status, "second refund stays pending")
				require.NotNil(t, op.BlockedBy, "second refund stays blocked")
				typ, subject := holdKind(t, a.world, *op.BlockedBy)
				require.Equal(t, incidents.HoldControls, typ)
				require.Equal(t, incidents.ControlDisarmed, subject)
				held++
			}
		}
		require.Equal(t, 1, held, "second refund stays held on hold.controls/disarmed")
		require.False(t, destructiveArmed(t, a.world, a.alpha.MerchantID()), "merchant stays disarmed")
	})
}
