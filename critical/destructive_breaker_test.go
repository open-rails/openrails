//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

// breakerMember is a signed-in customer of alpha's daily membership.
type breakerMember struct {
	user  authtest.User
	token string
	sub   billing.SubscriptionID
}

// engineMembers has n new customers each buy alpha's daily membership, which
// OpenRails renews, with a kept NMI card: n active customers.
func engineMembers(t *testing.T, a *authorityWorld, journal *nmiJournal, n int) []breakerMember {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "breaker-membership", DisplayName: "Membership"})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "breaker-day", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
	require.NoError(t, err)
	members := make([]breakerMember, n)
	for i := range members {
		user := authtest.NewUser(t, a.auth)
		token := signIn(t, a.auth, user).AccessToken
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": fmt.Sprintf("breaker-member-%d", i)})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.NotNil(t, invoice.Lines[0].SubscriptionID)
		members[i] = breakerMember{user: user, token: token, sub: *invoice.Lines[0].SubscriptionID}
	}
	return members
}

// breakerCall is one request's status, Retry-After and body. It runs off the
// test goroutine too.
func breakerCall(ctx context.Context, a *authorityWorld, method, path, credential string, body any) (int, string, []byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, "", nil, err
	}
	request, err := http.NewRequestWithContext(ctx, method, a.server.URL+path, bytes.NewReader(data))
	if err != nil {
		return 0, "", nil, err
	}
	present(a.tb, a.auth, request, credential)
	request.Header.Set("Content-Type", "application/json")
	response, err := a.server.Client().Do(request)
	if err != nil {
		return 0, "", nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	return response.StatusCode, response.Header.Get("Retry-After"), raw, err
}

// cancelOwn is m's own cancel of its membership.
func cancelOwn(ctx context.Context, a *authorityWorld, m breakerMember) (int, string, []byte, error) {
	return breakerCall(ctx, a, http.MethodPost, "/v1/me/subscriptions/"+m.sub.String()+"/cancel", m.token, map[string]any{})
}

// requireTripped asserts the breaker's refusal: 429 rate_limit_exceeded, and
// when to look again.
func requireTripped(t *testing.T, status int, retryAfter string, raw []byte) {
	t.Helper()
	require.Equal(t, http.StatusTooManyRequests, status, string(raw))
	require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
	require.Equal(t, strconv.Itoa(int(destructive.HeldRetryAfter/time.Second)), retryAfter)
}

func statusOf(t *testing.T, client *openrails.Client, id billing.SubscriptionID) billing.SubscriptionStatus {
	t.Helper()
	sub, err := client.Subscriptions().Get(t.Context(), id)
	require.NoError(t, err)
	return sub.Status
}

// trips are the breaker findings at client's merchant: one per tripped
// scope, the cause its held work waits on.
func trips(t *testing.T, client *openrails.Client) []billing.Finding {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), client, "ListFindings", billing.FindingListParams{Type: "life.block.breaker"})
	require.NoError(t, err)
	return page.Items
}

// tripCause is the cause a trip holds work on.
func tripCause(hold billing.DestructiveHold) string {
	switch hold.Scope {
	case "deployment":
		return "breaker:deployment"
	case "erasure":
		return "breaker:erasure:" + hold.MerchantID.UUID().String()
	}
	return "breaker:merchant:" + hold.MerchantID.UUID().String()
}

// onlyTrip is the one trip recorded at client's merchant.
func onlyTrip(t *testing.T, client *openrails.Client) billing.DestructiveHold {
	t.Helper()
	holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), client, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
	require.NoError(t, err)
	require.Len(t, holds.Items, 1)
	return holds.Items[0]
}

func listHold(t *testing.T, client *openrails.Client, id billing.DestructiveHoldID) billing.DestructiveHold {
	t.Helper()
	holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), client, "ListDestructiveHolds", billing.DestructiveHoldListParams{IDs: []billing.DestructiveHoldID{id}})
	require.NoError(t, err)
	require.Len(t, holds.Items, 1)
	return holds.Items[0]
}

// tripFinding is hold's finding.
func tripFinding(t *testing.T, client *openrails.Client, hold billing.DestructiveHold) billing.Finding {
	t.Helper()
	for _, f := range trips(t, client) {
		if f.CauseKey == tripCause(hold) {
			return f
		}
	}
	t.Fatalf("no finding of trip %s", hold.ID)
	return billing.Finding{}
}

func holdEvents(t *testing.T, client *openrails.Client, eventType billing.HostEventType) int {
	t.Helper()
	events, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", billing.EventListParams{Types: []string{string(eventType)}, Limit: 100})
	require.NoError(t, err)
	return len(events.Events)
}

// holdAlerts counts the operator alerts queued for hold.
func holdAlerts(t *testing.T, w *world, hold billing.DestructiveHoldID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+
		" WHERE kind = 'openrails.operator_alert' AND args->'hold'->>'id' = $1", hold.UUID().String()).Scan(&n))
	return n
}

// withGamma declares a third merchant beside alpha and beta.
func withGamma(w *world) {
	setCfgMerchant(&w.cfg, "gamma", billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{DisplayName: "Gamma"}})
}

// accessGrants are n product-access windows at client's merchant.
func accessGrants(t *testing.T, client *openrails.Client, n int, key string) []billing.ProductAccessGrant {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key})
	require.NoError(t, err)
	items := make([]billing.CreateProductAccessParams, n)
	for i := range items {
		items[i] = billing.CreateProductAccessParams{CustomerID: billing.CustomerID(uuid.New()), ProductID: product.ID}
	}
	grants, err := client.Access().Grant(t.Context(), "breaker-"+key, items)
	require.NoError(t, err)
	require.Len(t, grants, n)
	return grants
}

func accessOf(t *testing.T, client *openrails.Client, id billing.ProductAccessID) billing.ProductAccessGrant {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.ProductAccessGrant]](t.Context(), client, "ListProductAccess", billing.ProductAccessListParams{IDs: []billing.ProductAccessID{id}})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	return page.Items[0]
}

func revokeAccess(ctx context.Context, client *openrails.Client, grant billing.ProductAccessGrant) error {
	return client.Access().Revoke(ctx, grant.ID, billing.RevokeProductAccessParams{Reason: "operator correction"})
}

// configManager is a person holding alpha's configuration authority alone.
func configManager(t *testing.T, a *authorityWorld) (authtest.User, string) {
	t.Helper()
	user := authtest.NewUser(t, a.auth)
	role, err := a.auth.CreateGroupRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewGroupRole{Name: "breaker-config-" + user.ID[:8],
		Permissions: []iam.Perm{mustPermission(t, string(billing.MerchantConfigManage))}})
	require.NoError(t, err)
	_, err = a.auth.SetGroupRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.UserSubject(user.ID), role.Name)
	require.NoError(t, err)
	return user, signIn(t, a.auth, user).AccessToken
}

func TestDestructiveBreaker(t *testing.T) {
	t.Run("OR-J34-S45/customer-cancels-past-the-merchant-quota-trip-its-breaker", func(t *testing.T) {
		a, journal := newNMIWorld(t, merchantHourly(3))
		members := engineMembers(t, a, journal, 4)
		for _, m := range members[:3] {
			status, _, raw, err := cancelOwn(t.Context(), a, m)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		require.Empty(t, trips(t, a.alpha), "three cancels fit the hour's three")

		// The fourth is refused and trips the merchant's breaker; its retry
		// is refused by the same trip.
		for range 2 {
			status, retry, raw, err := cancelOwn(t.Context(), a, members[3])
			require.NoError(t, err)
			requireTripped(t, status, retry, raw)
		}
		require.Equal(t, billing.SubscriptionActive, statusOf(t, a.alpha, members[3].sub), "a refused cancel changes nothing")
		hold := onlyTrip(t, a.alpha)
		require.Equal(t, "merchant", hold.Scope)
		require.Equal(t, "cancel_subscription", hold.Action)
		require.Equal(t, "hour", hold.Window)
		require.EqualValues(t, 3, hold.Observed)
		require.EqualValues(t, 1, hold.Requested)
		require.EqualValues(t, 3, hold.Ceiling)
		require.Nil(t, hold.ClearedAt)
		trigger, target, clearedBy := holdEvidence(t, a, hold)
		require.Equal(t, members[3].user.ID, trigger.ID, "the trip names the customer whose cancel opened it")
		require.Equal(t, members[3].sub.UUID().String(), target)
		require.Nil(t, clearedBy)
		found := trips(t, a.alpha)
		require.Len(t, found, 1, "one finding per trip, however many refusals")
		require.Equal(t, "critical", found[0].Severity)
		require.Equal(t, billing.FindingStatus("requires_review"), found[0].Status)
		require.Equal(t, 1, holdEvents(t, a.alpha, billing.HostEventDestructiveHoldOpened))
		require.Equal(t, 1, holdAlerts(t, a.world, hold.ID), "staff hear of the trip once")
		holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.beta, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Empty(t, holds.Items, "another merchant's breaker is its own")
	})

	t.Run("OR-J34-S46/a-burst-spread-over-merchants-trips-the-deployment-and-refuses-every-merchant", func(t *testing.T) {
		// Three an hour per merchant; the deployment's own floor of one is
		// lifted to twice that.
		w := newWorld(t, withGamma, func(w *world) {
			w.limits = func(l *destructive.Limits) { l.Merchant.Hour, l.Deployment.Hour = flat(3), flat(1) }
		})
		gamma, err := declaredMerchant(w.engine, "gamma")
		require.NoError(t, err)
		alphas, betas, gammas := accessGrants(t, w.alpha, 3, "alpha-access"), accessGrants(t, w.beta, 3, "beta-access"), accessGrants(t, gamma, 2, "gamma-access")
		// The host's own revocations count: three, two and one, each merchant
		// under its quota.
		for _, g := range alphas {
			require.NoError(t, revokeAccess(t.Context(), w.alpha, g))
		}
		for _, g := range betas[:2] {
			require.NoError(t, revokeAccess(t.Context(), w.beta, g))
		}
		require.NoError(t, revokeAccess(t.Context(), gamma, gammas[0]))

		// Gamma's second is the deployment's seventh: refused, and the
		// deployment trips where it opened.
		requireCode(t, revokeAccess(t.Context(), gamma, gammas[1]), billing.CodeRateLimitExceeded)
		hold := onlyTrip(t, gamma)
		require.Equal(t, "deployment", hold.Scope)
		require.Equal(t, gamma.MerchantID(), hold.MerchantID)
		require.Equal(t, "hour", hold.Window)
		require.EqualValues(t, 6, hold.Observed)
		require.EqualValues(t, 6, hold.Ceiling, "twice the largest merchant's quota")
		require.Len(t, trips(t, gamma), 1)

		// Beta, under its own quota, is refused too, and opens no trip of
		// its own: it lists the deployment's.
		requireCode(t, revokeAccess(t.Context(), w.beta, betas[2]), billing.CodeRateLimitExceeded)
		require.Nil(t, accessOf(t, w.beta, betas[2].ID).RevokedAt)
		require.Equal(t, hold.ID, onlyTrip(t, w.beta).ID)
		require.Empty(t, trips(t, w.beta))
	})

	t.Run("OR-J34-S47/while-tripped-new-actions-are-refused-and-queued-provider-writes-wait", func(t *testing.T) {
		a, p := newNMIWorld(t)
		bob := customerOf(a.bob)
		sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, func(book *billing.DeclaredBilling) {
			nmiMember(t, p, book, book.Subscriptions[0].Price, bob, "bob-nmi-membership")
		})
		schedule := *sub.RailSubscriptionID
		bobs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: bob})
		require.NoError(t, err)
		require.Len(t, bobs.Items, 1)
		// A one-off purchase of hers is staff's to refund.
		sale := payNMICheckout(t, a, nmiCheckoutInvoice(t, a, "tripped-sale", false), p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false)
		require.Equal(t, billing.InvoicePaid, sale.Status)
		require.NotNil(t, sale.Payment.PaymentID)
		// Alice's own cancel queues NMI's delete for the safety margin before
		// her period ends.
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		deleteAt := sub.CurrentPeriodEndsAt.Add(-subscriptions.NMIDeleteSafetyMargin)

		// Days on, staff trip the merchant's breaker minutes before it is due.
		a.clock.advanceTo(deleteAt.Add(-10 * time.Minute))
		a.setLimits(func(l *destructive.Limits) { l.Merchant.Hour = flat(2) })
		grants := destructiveAccesses(t, a, 3, "tripping-access")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		hold := onlyTrip(t, a.alpha)
		require.Equal(t, "merchant", hold.Scope)

		// While tripped a customer's own cancel is refused, and so is a staff
		// refund, before anything reaches NMI.
		code, retry, raw, err := breakerCall(t.Context(), a, http.MethodPost, "/v1/me/subscriptions/"+bobs.Items[0].ID.String()+"/cancel", a.bobToken, map[string]any{})
		require.NoError(t, err)
		requireTripped(t, code, retry, raw)
		require.Equal(t, billing.SubscriptionActive, statusOf(t, a.alpha, bobs.Items[0].ID))
		_, err = a.alphaRemote.Payments().Refund(t.Context(), "tripped-refund", *sale.Payment.PaymentID, billing.RefundPaymentParams{Full: true, Reason: "Customer asked"})
		require.Equal(t, http.StatusTooManyRequests, requireCode(t, err, billing.CodeRateLimitExceeded).Status)
		p.money(t, 3, 2500)

		// Alice's delete comes due while tripped: it waits on the trip.
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(deleteAt.Add(time.Minute))
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			held := nmiDeletes(t, a.world)
			return allBlocked(t, a.world, "nmi_delete_subscription", 1, tripCause(hold)) && strings.Contains(*held[0].Reason, "quota")
		}, 20*time.Second, 100*time.Millisecond, "the trip holds the queued delete")
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule))
		require.Zero(t, p.core.ScheduleDeletes(schedule))

		// The hour rolls back under quota, but the trip holds its day: nothing
		// tries the delete again.
		parked := nmiDeletes(t, a.world)
		a.clock.Advance(time.Hour)
		wakeJobs(t, fleet, "openrails.provider_operation")
		settleOperations(t, fleet)
		same(t, parked, nmiDeletes(t, a.world), "the trip still holds the delete, untried")
		require.True(t, p.core.ScheduleLive(schedule))
		require.Zero(t, p.core.ScheduleDeletes(schedule))

		// A day after the trip the recheck of its cause ends it, and the
		// delete runs once.
		a.clock.advanceTo(hold.OpenedAt.Add(24 * time.Hour))
		runRegistered(t, fleet, "openrails.block_recheck", 1)
		eventually(t, func() bool {
			return !p.core.ScheduleLive(schedule)
		}, 20*time.Second, 100*time.Millisecond, "the held delete runs once the trip ends")
		require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
		require.NotNil(t, listHold(t, a.alpha, hold.ID).ClearedAt)
		p.money(t, 3, 2500)
	})

	t.Run("OR-J34-S48/a-trip-holds-a-day-whatever-its-windows-and-a-reset-releases-it-at-once", func(t *testing.T) {
		a := newAuthorityWorld(t, merchantHourly(2))
		grants := destructiveAccesses(t, a, 5, "held-access")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		hold := onlyTrip(t, a.alpha)
		finding := tripFinding(t, a.alpha, hold)
		release := hold.OpenedAt.Add(24 * time.Hour)
		require.NotNil(t, hold.EndsAt)
		require.True(t, release.Equal(*hold.EndsAt), "it is listed with its release, a day after the trip: %s", hold.EndsAt)

		// Its hour rolls back under quota, then its day all but a minute: it
		// still holds, and refuses the revoke.
		for _, at := range []time.Time{hold.OpenedAt.Add(61 * time.Minute), release.Add(-time.Minute)} {
			a.clock.advanceTo(at)
			requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
			require.Nil(t, destructiveAccess(t, a, grants[2].ID).RevokedAt)
			require.Nil(t, listHold(t, a.alpha, hold.ID).ClearedAt)
		}

		// A day after the trip the next action is admitted, and the trip ends
		// at its release with no person.
		a.clock.advanceTo(release)
		require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]))
		require.NotNil(t, destructiveAccess(t, a, grants[2].ID).RevokedAt)
		ended := listHold(t, a.alpha, hold.ID)
		require.NotNil(t, ended.ClearedAt)
		require.True(t, release.Equal(*ended.ClearedAt), "it ended at its release: %s", ended.ClearedAt)
		require.Nil(t, ended.EndsAt)
		_, _, clearedBy := holdEvidence(t, a, hold)
		require.Nil(t, clearedBy, "no person ended it")
		resolved, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", finding.ID)
		require.NoError(t, err)
		require.NotNil(t, resolved.ResolvedAt)
		require.Equal(t, billing.FindingStatus("auto_fixed"), resolved.Status)
		require.Equal(t, "enforced", *resolved.Resolution, "OpenRails ended it")
		require.Equal(t, 1, holdEvents(t, a.alpha, billing.HostEventDestructiveHoldCleared))
		requireTypedHostFacts(t, eventLog(t, a.alpha))

		// An ended trip has nothing to reset.
		clear := "/v1/merchant/destructive-holds/" + hold.ID.String() + "/clear"
		status, raw := a.request(t, "POST", clear, a.aliceToken, billing.ClearDestructiveHoldParams{Reason: "reviewed"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"resource_conflict"`)

		// The hour holds the one admitted: one more fits, and the next trips
		// again. A person's reset releases that trip at once.
		require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, grants[3]))
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[4]), billing.CodeRateLimitExceeded)
		holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, holds.Items, 2)
		again := holds.Items[1]
		require.Nil(t, again.ClearedAt)
		_, managerToken := configManager(t, a)
		status, raw = a.request(t, "POST", "/v1/merchant/destructive-holds/"+again.ID.String()+"/clear", managerToken, billing.ClearDestructiveHoldParams{Reason: "reviewed the revocations"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, grants[4]))
		require.NotNil(t, destructiveAccess(t, a, grants[4].ID).RevokedAt)
	})

	t.Run("OR-J34-S57/a-persons-reset-closes-the-trips-finding-as-theirs", func(t *testing.T) {
		a := newAuthorityWorld(t, merchantHourly(2))
		grants := destructiveAccesses(t, a, 3, "reset-finding")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		hold := onlyTrip(t, a.alpha)
		finding := tripFinding(t, a.alpha, hold)
		_, managerToken := configManager(t, a)
		status, raw := a.request(t, "POST", "/v1/merchant/destructive-holds/"+hold.ID.String()+"/clear", managerToken, billing.ClearDestructiveHoldParams{Reason: "reviewed the revocations"})
		require.Equal(t, http.StatusOK, status, string(raw))
		reset, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", finding.ID)
		require.NoError(t, err)
		require.NotNil(t, reset.ResolvedAt)
		require.Equal(t, billing.FindingStatus("fixed"), reset.Status, "a person fixed it; OpenRails repaired nothing")
		require.Equal(t, "admin_fixed", *reset.Resolution)
		require.NotNil(t, reset.ResolvedBy)
		require.Equal(t, "reviewed the revocations", *reset.Notes)
	})

	t.Run("OR-J34-S49/only-the-right-person-resets-a-trip-and-a-reset-restarts-its-windows", func(t *testing.T) {
		reason := billing.ClearDestructiveHoldParams{Reason: "reviewed the revocations"}
		t.Run("merchant", func(t *testing.T) {
			a := newAuthorityWorld(t, merchantHourly(2))
			grants := destructiveAccesses(t, a, 5, "reset-access")
			// Alice, who holds the merchant's configuration authority, trips it.
			revoke := func(g billing.ProductAccessGrant) (int, []byte) {
				return a.request(t, "POST", "/v1/admin/product-access/"+g.ID.String()+"/revoke", a.aliceToken, billing.RevokeProductAccessParams{Reason: "operator correction"})
			}
			for _, g := range grants[:2] {
				status, raw := revoke(g)
				require.Equal(t, http.StatusNoContent, status, string(raw))
			}
			status, raw := revoke(grants[2])
			require.Equal(t, http.StatusTooManyRequests, status, string(raw))
			hold := onlyTrip(t, a.alpha)
			require.Equal(t, "merchant", hold.Scope)
			trigger, _, _ := holdEvidence(t, a, hold)
			require.Equal(t, a.alice.ID, trigger.ID)
			clear := "/v1/merchant/destructive-holds/" + hold.ID.String() + "/clear"

			// Not by the person who tripped it, an application, or an
			// application naming a manager as its invoker: the route takes a
			// person.
			manager, managerToken := configManager(t, a)
			for _, c := range []struct {
				who, credential string
				headers         []map[string]string
				code            billing.ErrorCode
			}{
				{"the triggering person", a.aliceToken, nil, billing.CodePermissionRequired},
				{"an application", a.alphaKey.Secret, nil, billing.CodePersonRequired},
				{"an application acting for a manager", a.alphaKey.Secret, []map[string]string{{"X-Actor-ID": manager.ID, "X-Invoker-ID": manager.ID}}, billing.CodePersonRequired},
			} {
				status, raw := a.request(t, "POST", clear, c.credential, reason, c.headers...)
				require.Equal(t, http.StatusForbidden, status, "%s: %s", c.who, raw)
				require.Contains(t, string(raw), `"code":"`+string(c.code)+`"`, c.who)
			}
			// Nor by the host naming the person who tripped it.
			self, err := a.alpha.ActingFor(trigger)
			require.NoError(t, err)
			_, err = invoke[*billing.DestructiveHold](t.Context(), self, "ClearDestructiveHold", hold.ID, reason)
			requireCode(t, err, billing.CodePermissionRequired)
			require.Nil(t, listHold(t, a.alpha, hold.ID).ClearedAt)

			// The merchant's configuration manager resets it.
			finding := tripFinding(t, a.alpha, hold)
			status, raw = a.request(t, "POST", clear, managerToken, reason)
			require.Equal(t, http.StatusOK, status, string(raw))
			_, _, clearedBy := holdEvidence(t, a, hold)
			require.NotNil(t, clearedBy)
			require.Equal(t, manager.ID, clearedBy.ID)
			resolved, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", finding.ID)
			require.NoError(t, err)
			require.NotNil(t, resolved.ResolvedAt)
			require.Equal(t, 1, holdEvents(t, a.alpha, billing.HostEventDestructiveHoldCleared))

			// The reset restarts the merchant's windows: two more fit the same
			// hour, and the next trips it again.
			a.clock.Advance(time.Minute)
			for _, g := range grants[2:4] {
				status, raw := revoke(g)
				require.Equal(t, http.StatusNoContent, status, string(raw))
			}
			status, raw = revoke(grants[4])
			require.Equal(t, http.StatusTooManyRequests, status, string(raw))
			holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
			require.NoError(t, err)
			require.Len(t, holds.Items, 2)
		})
		t.Run("deployment", func(t *testing.T) {
			var operator iam.Role
			a := newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
				operator = c.Roles.Root.Role("breaker-operator", mustPermission(t, string(billing.RootConfigManage)), mustPermission(t, string(billing.RootAdminRateLimitsUnlock)))
			}, withGamma, func(w *world) {
				w.limits = func(l *destructive.Limits) { l.Merchant.Hour, l.Deployment.Hour = flat(2), flat(4) }
			})
			gamma, err := declaredMerchant(a.engine, "gamma")
			require.NoError(t, err)
			alphas := accessGrants(t, a.alpha, 2, "alpha-access")
			for _, client := range []*openrails.Client{a.beta, gamma} {
				for _, g := range accessGrants(t, client, 2, "filling-access") {
					require.NoError(t, revokeAccess(t.Context(), client, g))
				}
			}
			// Alpha's first is the deployment's fifth: refused, and the
			// deployment trips.
			requireCode(t, revokeAccess(t.Context(), a.alpha, alphas[0]), billing.CodeRateLimitExceeded)
			hold := onlyTrip(t, a.alpha)
			require.Equal(t, "deployment", hold.Scope)
			clear := "/v1/merchant/destructive-holds/" + hold.ID.String() + "/clear"

			// Merchant authority alone resets no deployment trip.
			_, managerToken := configManager(t, a)
			for _, token := range []string{managerToken, a.aliceToken} {
				status, raw := a.request(t, "POST", clear, token, reason)
				require.Equal(t, http.StatusForbidden, status, string(raw))
				require.Contains(t, string(raw), `"code":"permission_required"`)
			}
			require.Nil(t, listHold(t, a.alpha, hold.ID).ClearedAt)

			// A root operator holding the unlock does.
			user := authtest.NewUser(t, a.auth)
			authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(user.ID), operator)
			status, raw := a.request(t, "POST", clear, signIn(t, a.auth, user).AccessToken, reason)
			require.Equal(t, http.StatusOK, status, string(raw))
			_, _, clearedBy := holdEvidence(t, a, hold)
			require.NotNil(t, clearedBy)
			require.Equal(t, user.ID, clearedBy.ID)

			// The reset restarts the deployment's windows: alpha's two fit
			// beside beta's and gamma's four of the same hour.
			for _, g := range alphas {
				require.NoError(t, revokeAccess(t.Context(), a.alpha, g))
			}
		})
	})

	t.Run("OR-J34-S50/a-days-ordinary-churn-under-its-customers-quota-trips-nothing", func(t *testing.T) {
		// Ten active customers allow four cancels an hour (one per three)
		// and five a day (one per two).
		a, journal := newNMIWorld(t, func(w *world) {
			w.limits = func(l *destructive.Limits) {
				l.Merchant = destructive.Windows{Hour: destructive.Quota{Floor: 1, Per: 3}, Day: destructive.Quota{Floor: 1, Per: 2}}
			}
		})
		members := engineMembers(t, a, journal, 10)
		cancel := func(m breakerMember) {
			t.Helper()
			status, _, raw, err := cancelOwn(t.Context(), a, m)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		// A price change's wave fills the hour, and the day's churn goes on.
		for _, m := range members[:4] {
			cancel(m)
		}
		a.clock.Advance(time.Hour + time.Minute)
		cancel(members[4])
		require.Empty(t, trips(t, a.alpha), "a day under its customers' quota trips nothing")
		holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Empty(t, holds.Items)

		// The day's quota is exactly what its customers allow.
		status, retry, raw, err := cancelOwn(t.Context(), a, members[5])
		require.NoError(t, err)
		requireTripped(t, status, retry, raw)
		hold := onlyTrip(t, a.alpha)
		require.Equal(t, "day", hold.Window)
		require.EqualValues(t, 5, hold.Observed)
		require.EqualValues(t, 5, hold.Ceiling)
	})

	t.Run("OR-J34-S51/concurrent-cancels-at-the-edge-admit-exactly-what-fits", func(t *testing.T) {
		a, journal := newNMIWorld(t, merchantHourly(3))
		members := engineMembers(t, a, journal, 6)
		type outcome struct {
			status int
			raw    []byte
			err    error
		}
		start := make(chan struct{})
		outcomes := make(chan outcome, len(members))
		for _, m := range members {
			go func() {
				<-start
				status, _, raw, err := cancelOwn(t.Context(), a, m)
				outcomes <- outcome{status, raw, err}
			}()
		}
		close(start)
		statuses := map[int]int{}
		for range members {
			o := <-outcomes
			require.NoError(t, o.err)
			statuses[o.status]++
			if o.status == http.StatusTooManyRequests {
				require.Contains(t, string(o.raw), `"code":"rate_limit_exceeded"`)
			}
		}
		require.Equal(t, map[int]int{http.StatusOK: 3, http.StatusTooManyRequests: 3}, statuses)
		canceled := 0
		for _, m := range members {
			if statusOf(t, a.alpha, m.sub) == billing.SubscriptionCanceled {
				canceled++
			}
		}
		require.Equal(t, 3, canceled, "exactly the admitted cancels took effect")
		hold := onlyTrip(t, a.alpha)
		require.EqualValues(t, 3, hold.Observed)
		require.EqualValues(t, 3, hold.Ceiling)
		require.Len(t, trips(t, a.alpha), 1)
	})

	t.Run("OR-J34-S52/every-merchant-lists-the-deployments-open-trip-and-when-it-ends", func(t *testing.T) {
		// Two an hour per merchant, four for the deployment.
		w := newWorld(t, withGamma, func(w *world) {
			w.limits = func(l *destructive.Limits) { l.Merchant.Hour, l.Deployment.Hour = flat(2), flat(4) }
		})
		gamma, err := declaredMerchant(w.engine, "gamma")
		require.NoError(t, err)
		alphas := accessGrants(t, w.alpha, 1, "alpha-access")
		for _, g := range accessGrants(t, w.beta, 2, "beta-access") {
			require.NoError(t, revokeAccess(t.Context(), w.beta, g))
		}
		for _, g := range accessGrants(t, gamma, 2, "gamma-access") {
			require.NoError(t, revokeAccess(t.Context(), gamma, g))
		}
		// Alpha's first is the deployment's fifth: the deployment trips at
		// alpha.
		requireCode(t, revokeAccess(t.Context(), w.alpha, alphas[0]), billing.CodeRateLimitExceeded)
		hold := onlyTrip(t, w.alpha)
		require.Equal(t, "deployment", hold.Scope)

		// Every merchant lists it, and reads it by id, with when it ends: a
		// day after the trip, and still then once its hour rolled back.
		for _, advance := range []time.Duration{0, 90 * time.Minute} {
			w.clock.Advance(advance)
			for _, client := range []*openrails.Client{w.alpha, w.beta, gamma} {
				for _, listed := range []billing.DestructiveHold{onlyTrip(t, client), listHold(t, client, hold.ID)} {
					require.Equal(t, hold.ID, listed.ID)
					require.Equal(t, w.alpha.MerchantID(), listed.MerchantID, "where it opened")
					require.Nil(t, listed.ClearedAt)
					require.NotNil(t, listed.EndsAt)
					require.True(t, hold.OpenedAt.Add(24*time.Hour).Equal(*listed.EndsAt), "%s", listed.EndsAt)
				}
			}
		}
		require.Empty(t, trips(t, w.beta), "the finding stays where it opened")

		// A reviewer at beta resets it while it holds; alpha keeps it, cleared,
		// and the deployment's windows restarted, alpha's refused revoke fits.
		reviewer, err := w.beta.ActingFor(holdReviewer)
		require.NoError(t, err)
		cleared, err := invoke[*billing.DestructiveHold](t.Context(), reviewer, "ClearDestructiveHold", hold.ID, billing.ClearDestructiveHoldParams{Reason: "reviewed the deployment's revocations"})
		require.NoError(t, err)
		require.Equal(t, hold.ID, cleared.ID)
		require.NotNil(t, cleared.ClearedAt)
		require.Nil(t, cleared.EndsAt)
		require.NotNil(t, listHold(t, w.alpha, hold.ID).ClearedAt)
		holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), w.beta, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Empty(t, holds.Items, "an ended deployment trip is listed where it opened")
		require.NoError(t, revokeAccess(t.Context(), w.alpha, alphas[0]))
	})

	t.Run("OR-J34-S56/an-approver-cannot-reset-the-trip-their-approved-writes-opened", func(t *testing.T) {
		a, p := newNMIWorld(t)
		a.setLimits(func(l *destructive.Limits) { l.CleanupMerchant.Hour = flat(1) })
		// Two declined checkouts each leave a vault: two system decline
		// cleanups, which limited writes hold until a person approves them.
		for i := range 2 {
			invoice := nmiCheckoutInvoice(t, a, fmt.Sprintf("approved-cleanup-%d", i), false)
			invoice = payNMICheckout(t, a, invoice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Decline: "200", VaultsDeclined: true}), true)
			require.Equal(t, billing.InvoiceOpen, invoice.Status)
		}
		require.Len(t, p.core.Vaults(), 2)
		setPosture(t, a, "limited")
		rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
			" WHERE merchant_id = $1 AND intent_type = 'nmi_vault_discard' AND origin = 'system'", a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		require.Len(t, ids, 2)
		approve := billing.PendingActionDecisionParams{Reason: "reviewed: declined cards' vaults", IDs: []billing.ProviderIntentID{billing.ProviderIntentID(ids[0]), billing.ProviderIntentID(ids[1])}}
		status, raw := a.request(t, http.MethodPost, "/v1/merchant/pending-actions/approve", a.aliceToken, approve)
		require.Equal(t, http.StatusOK, status, string(raw))

		// The first fits the hour's quota of one; the second trips it, as
		// Alice's: she approved it.
		runVaultDiscards(t, a)
		require.Len(t, p.core.Vaults(), 1)
		hold := onlyTrip(t, a.alpha)
		require.Equal(t, "merchant", hold.Scope)
		trigger, _, _ := holdEvidence(t, a, hold)
		require.Equal(t, a.alice.ID, trigger.ID)

		// She cannot reset it; the merchant's configuration manager can, and
		// the reset releases the held cleanup.
		clear := "/v1/merchant/destructive-holds/" + hold.ID.String() + "/clear"
		reason := billing.ClearDestructiveHoldParams{Reason: "reviewed the approved cleanups"}
		status, raw = a.request(t, http.MethodPost, clear, a.aliceToken, reason)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		require.Nil(t, listHold(t, a.alpha, hold.ID).ClearedAt)
		manager, managerToken := configManager(t, a)
		status, raw = a.request(t, http.MethodPost, clear, managerToken, reason)
		require.Equal(t, http.StatusOK, status, string(raw))
		_, _, clearedBy := holdEvidence(t, a, hold)
		require.NotNil(t, clearedBy)
		require.Equal(t, manager.ID, clearedBy.ID)
		a.clock.Advance(intents.ParkRetryInterval)
		runVaultDiscards(t, a)
		require.Empty(t, p.core.Vaults())
	})
}
