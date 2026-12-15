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
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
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
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
	require.NoError(t, err)
	members := make([]breakerMember, n)
	for i := range members {
		user := authtest.NewUser(t, a.auth)
		token := signIn(t, a.auth, user).AccessToken
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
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
func requireTripped(t *testing.T, status int, retryAfter string, raw []byte, remaining time.Duration) {
	t.Helper()
	require.Equal(t, http.StatusTooManyRequests, status, string(raw))
	require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
	retrySeconds := strconv.Itoa(int(remaining / time.Second))
	require.Equal(t, retrySeconds, retryAfter)
	require.Contains(t, string(raw), `"retry_after_seconds":`+retrySeconds)
}

func statusOf(t *testing.T, client *openrails.Client, id billing.SubscriptionID) billing.SubscriptionStatus {
	t.Helper()
	sub, err := client.Subscriptions().Get(t.Context(), id)
	require.NoError(t, err)
	return sub.Status
}

// trips are the breaker incidents open at client's merchant: one per tripped
// class, what its held work waits on.
func trips(t *testing.T, client *openrails.Client) []billing.Incident {
	t.Helper()
	return incidentsOf(t, client, incidents.HoldBreaker, "", "")
}

// deploymentTrips are the deployment's open breaker incidents, which client
// reads with root.
func deploymentTrips(t *testing.T, client *openrails.Client) []billing.Incident {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), client, "ListIncidents", billing.IncidentListParams{Scope: billing.IncidentScopeDeployment,
		Type: incidents.HoldBreaker, PageRequest: billing.PageRequest{Limit: 100}})
	require.NoError(t, err)
	return page.Items
}

// onlyTrip is the one breaker trip open at client's merchant.
func onlyTrip(t *testing.T, client *openrails.Client) billing.Incident {
	t.Helper()
	found := trips(t, client)
	require.Len(t, found, 1)
	return found[0]
}

// onlyDeploymentTrip is the deployment's one open breaker trip.
func onlyDeploymentTrip(t *testing.T, client *openrails.Client) billing.Incident {
	t.Helper()
	found := deploymentTrips(t, client)
	require.Len(t, found, 1)
	return found[0]
}

// trippedAt is when the trip opened, on the breaker's clock.
func trippedAt(t *testing.T, trip billing.Incident) time.Time {
	t.Helper()
	raw, ok := trip.Evidence["tripped_at"].(string)
	require.True(t, ok, "the trip records when it tripped: %v", trip.Evidence)
	at, err := time.Parse(time.RFC3339Nano, raw)
	require.NoError(t, err)
	return at
}

// requireTrip asserts the quota trip's evidence states.
func requireTrip(t *testing.T, trip billing.Incident, scope, window string, observed, limit int64) {
	t.Helper()
	require.Equal(t, incidents.HoldBreaker, trip.Type)
	require.Equal(t, scope, trip.Evidence["scope"])
	require.Equal(t, window, trip.Evidence["window"])
	require.EqualValues(t, observed, trip.Evidence["observed"])
	require.EqualValues(t, limit, trip.Evidence["limit"])
}

// resolveHoldPath is the route that resolves a hold's incident.
func resolveHoldPath(id billing.IncidentID) string {
	return "/v1/incidents/" + id.String() + "/resolve"
}

// incidentEvents counts client's host events of eventType about incident.
func incidentEvents(t *testing.T, client *openrails.Client, eventType billing.HostEventType, incident billing.IncidentID) int {
	t.Helper()
	events, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", billing.EventListParams{Types: []string{string(eventType)}, Limit: 100})
	require.NoError(t, err)
	n := 0
	for _, e := range events.Data {
		if strings.Contains(string(e.Data), incident.String()) {
			n++
		}
	}
	return n
}

// incidentNotices counts the notice jobs queued that tell of incident while
// open: one per episode, and one more each time it grows graver.
func incidentNotices(t *testing.T, w *world, incident billing.IncidentID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+
		" WHERE kind = $1 AND args->>'incident_id' = $2 AND args->>'state' = 'open'", incidents.NoticeKind, incident.UUID().String()).Scan(&n))
	return n
}

// withGamma declares a third merchant beside alpha and beta.
func withGamma(w *world) {
	setCfgMerchant(&w.cfg, "gamma", billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{DisplayName: "Gamma"}})
}

// accessGrants are n product-access windows at client's merchant.
func accessGrants(t *testing.T, client *openrails.Client, n int, key string) []billing.EntitlementGrant {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key})
	require.NoError(t, err)
	items := make([]billing.CreateEntitlementGrantParams, n)
	for i := range items {
		items[i] = billing.CreateEntitlementGrantParams{CustomerID: billing.CustomerID(uuid.New()), ProductID: product.ID}
	}
	grants, err := client.Entitlements().Grant(t.Context(), items, openrails.WithIdempotencyKey("breaker-"+key))
	require.NoError(t, err)
	require.Len(t, grants, n)
	return grants
}

func accessOf(t *testing.T, client *openrails.Client, id billing.EntitlementGrantID) billing.EntitlementGrant {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), client, "ListEntitlementGrants", billing.EntitlementGrantListParams{IDs: []billing.EntitlementGrantID{id}})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	return page.Items[0]
}

func revokeAccess(ctx context.Context, client *openrails.Client, grant billing.EntitlementGrant) error {
	_, err := client.Entitlements().Revoke(ctx, grant.ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
	return err
}

// configManager is a person holding alpha's configuration authority alone.
func configManager(t *testing.T, a *authorityWorld) (authtest.User, string) {
	t.Helper()
	user := authtest.NewUser(t, a.auth)
	role, err := a.auth.Groups().CreateRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewGroupRole{Name: "breaker-config-" + user.ID[:8],
		Permissions: []iam.Perm{mustPermission(t, string(billing.MerchantConfigRead)), mustPermission(t, string(billing.MerchantConfigManage))}})
	require.NoError(t, err)
	_, err = a.auth.Groups().SetRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.UserSubject(user.ID), role.Name)
	require.NoError(t, err)
	return user, signIn(t, a.auth, user).AccessToken
}

func holdResets(t *testing.T, a *authorityWorld, credential string) billing.HoldResets {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/access", credential, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var access billing.AdminAccess
	require.NoError(t, json.Unmarshal(raw, &access))
	return access.HoldResets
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
		status, retry, raw, err := cancelOwn(t.Context(), a, members[3])
		require.NoError(t, err)
		requireTripped(t, status, retry, raw, destructive.TripHold)
		a.clock.Advance(time.Hour + 1500*time.Millisecond)
		status, retry, raw, err = cancelOwn(t.Context(), a, members[3])
		require.NoError(t, err)
		requireTripped(t, status, retry, raw, destructive.TripHold-time.Hour-time.Second)
		require.Equal(t, billing.SubscriptionActive, statusOf(t, a.alpha, members[3].sub), "a refused cancel changes nothing")
		trip := onlyTrip(t, a.alpha)
		requireTrip(t, trip, "merchant", "hour", 3, 3)
		require.Equal(t, "actions", trip.Subject)
		require.Equal(t, "cancel_subscription", trip.Evidence["kind"])
		require.EqualValues(t, 1, trip.Evidence["requested"])
		require.NotNil(t, trip.ExpiresAt)
		require.True(t, trippedAt(t, trip).Add(24*time.Hour).Equal(*trip.ExpiresAt), "it ends a day after the trip")
		trigger, target, resolvedBy := holdEvidence(t, a.alpha, trip)
		require.Equal(t, members[3].user.ID, trigger.ID, "the trip names the customer whose cancel opened it")
		require.Equal(t, members[3].sub.UUID().String(), target)
		require.Nil(t, resolvedBy)
		require.Equal(t, "critical", trip.Severity)
		require.True(t, trip.NeedsPerson)
		require.Equal(t, 1, incidentEvents(t, a.alpha, billing.HostEventIncidentOpened, trip.ID))
		require.Equal(t, 1, incidentNotices(t, a.world, trip.ID), "staff are told of the trip once")
		require.Empty(t, trips(t, a.beta), "another merchant's breaker is its own")
	})

	t.Run("OR-J34-S46/a-burst-spread-over-merchants-trips-the-deployment-and-refuses-every-merchant", func(t *testing.T) {
		// Three an hour per merchant; the deployment's own floor of one is
		// lifted to twice that.
		w := newAuthorityWorld(t, withGamma, func(w *world) {
			setCfgMerchant(&w.cfg, "delta", billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{DisplayName: "Delta"}})
			w.limits = func(l *destructive.Limits) { l.Merchant.Hour, l.Deployment.Hour = flat(3), flat(1) }
		})
		gamma, err := declaredMerchant(w.engine, "gamma")
		require.NoError(t, err)
		delta, err := declaredMerchant(w.engine, "delta")
		require.NoError(t, err)
		alphas := accessGrants(t, w.alpha, 5, "alpha-access")
		betas, gammas, deltas := accessGrants(t, w.beta, 3, "beta-access"), accessGrants(t, gamma, 2, "gamma-access"), accessGrants(t, delta, 3, "delta-access")
		for _, g := range alphas[:3] {
			require.NoError(t, revokeAccess(t.Context(), w.alpha, g))
		}
		requireCode(t, revokeAccess(t.Context(), w.alpha, alphas[3]), billing.CodeRateLimitExceeded)
		alphaTrip := onlyTrip(t, w.alpha)
		requireTrip(t, alphaTrip, "merchant", "hour", 3, 3)
		w.clock.Advance(3 * time.Hour)

		// The host's own revocations count: three, two and one, each merchant
		// under its quota.
		for _, g := range deltas {
			require.NoError(t, revokeAccess(t.Context(), delta, g))
		}
		for _, g := range betas[:2] {
			require.NoError(t, revokeAccess(t.Context(), w.beta, g))
		}
		require.NoError(t, revokeAccess(t.Context(), gamma, gammas[0]))

		// Gamma's second is the deployment's seventh: refused, and the
		// deployment trips without opening a new merchant incident.
		requireCode(t, revokeAccess(t.Context(), gamma, gammas[1]), billing.CodeRateLimitExceeded)
		trip := onlyDeploymentTrip(t, gamma)
		requireTrip(t, trip, "deployment", "hour", 6, 6)
		require.True(t, trip.Deployment)
		for _, client := range []*openrails.Client{w.beta, gamma, delta} {
			require.Empty(t, trips(t, client), "no merchant's incident")
		}

		// Beta, under its own quota, is refused too, and opens no trip of
		// its own: the deployment's holds it.
		requireCode(t, revokeAccess(t.Context(), w.beta, betas[2]), billing.CodeRateLimitExceeded)
		require.Nil(t, accessOf(t, w.beta, betas[2].ID).RevokedAt)
		require.Equal(t, trip.ID, onlyDeploymentTrip(t, w.beta).ID)
		require.Empty(t, trips(t, w.beta))

		// Alpha's next revoke must wait for the later deployment expiry.
		require.NotNil(t, trip.ExpiresAt)
		w.clock.advanceTo(trip.ExpiresAt.Add(-destructive.TripHold + 1500*time.Millisecond))
		status, retry, raw, err := breakerCall(t.Context(), w, http.MethodPost, "/v1/entitlement-grants/"+alphas[4].ID.String()+"/revoke", w.alphaKey.Secret, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
		require.NoError(t, err)
		requireTripped(t, status, retry, raw, destructive.TripHold-time.Second)
	})

	t.Run("OR-J34-S47/while-tripped-new-actions-are-refused-and-queued-provider-writes-wait-on-the-trip", func(t *testing.T) {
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
		trip := onlyTrip(t, a.alpha)
		require.Equal(t, "merchant", trip.Evidence["scope"])

		// While tripped a customer's own cancel is refused, and so is a staff
		// refund, before anything reaches NMI.
		code, retry, raw, err := breakerCall(t.Context(), a, http.MethodPost, "/v1/me/subscriptions/"+bobs.Items[0].ID.String()+"/cancel", a.bobToken, map[string]any{})
		require.NoError(t, err)
		requireTripped(t, code, retry, raw, destructive.TripHold)
		require.Equal(t, billing.SubscriptionActive, statusOf(t, a.alpha, bobs.Items[0].ID))
		_, err = a.alphaRemote.Payments().Refund(t.Context(), *sale.Payment.PaymentID, billing.RefundPaymentParams{Full: true, Reason: "Customer asked"}, openrails.WithIdempotencyKey("tripped-refund"))
		require.Equal(t, http.StatusTooManyRequests, requireCode(t, err, billing.CodeRateLimitExceeded).Status)
		p.money(t, 3, 2500)

		// Alice's delete comes due while tripped: it waits on the trip's
		// incident.
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(deleteAt.Add(time.Minute))
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			held := nmiDeletes(t, a.world)
			return heldOn(t, a.world, "provider_cancel", 1) == trip.ID && strings.Contains(*held[0].Reason, trip.ID.String())
		}, 20*time.Second, 100*time.Millisecond, "the trip holds the queued delete")
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule))
		require.Zero(t, p.core.ScheduleDeletes(schedule))
		require.Equal(t, json.Number("1"), incidentByID(t, a.alpha, trip.ID).Evidence["operations"], "the trip counts what it holds")

		// The hour rolls back under quota, but the trip holds its day: nothing
		// tries the delete again.
		parked := nmiDeletes(t, a.world)
		a.clock.Advance(time.Hour)
		wakeJobs(t, fleet, "openrails.provider_operation")
		settleOperations(t, fleet)
		same(t, parked, nmiDeletes(t, a.world), "the trip still holds the delete, untried")
		require.True(t, p.core.ScheduleLive(schedule))
		require.Zero(t, p.core.ScheduleDeletes(schedule))

		// A day after the trip the recheck ends it, and the delete runs once.
		a.clock.advanceTo(*trip.ExpiresAt)
		runRegistered(t, fleet, "openrails.hold_recheck", 1)
		eventually(t, func() bool {
			return !p.core.ScheduleLive(schedule)
		}, 20*time.Second, 100*time.Millisecond, "the held delete runs once the trip ends")
		require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
		require.Equal(t, billing.IncidentResolved, incidentByID(t, a.alpha, trip.ID).Status)
		p.money(t, 3, 2500)
	})

	t.Run("OR-J34-S58/a-held-write-whose-window-ends-while-tripped-expires-and-never-runs", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)
		schedule := *sub.RailSubscriptionID
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		deleteAt := sub.CurrentPeriodEndsAt.Add(-subscriptions.NMIDeleteSafetyMargin)
		// Its window ends half an hour after it is due.
		window := deleteAt.Add(30 * time.Minute)
		_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" SET expires_at = $2 WHERE merchant_id = $1 AND intent_type = 'provider_cancel'",
			a.alpha.MerchantID().UUID(), window)
		require.NoError(t, err)

		// Staff trip the breaker before it is due; it comes due and waits on
		// the trip.
		a.clock.advanceTo(deleteAt.Add(-10 * time.Minute))
		a.setLimits(func(l *destructive.Limits) { l.Merchant.Hour = flat(2) })
		grants := destructiveAccesses(t, a, 3, "expiring-access")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		trip := onlyTrip(t, a.alpha)
		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(deleteAt.Add(time.Minute))
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return heldOn(t, a.world, "provider_cancel", 1) == trip.ID
		}, 20*time.Second, 100*time.Millisecond, "the trip holds the delete")
		settleOperations(t, fleet)

		// Its window ends while the trip holds: it expires, waiting on nothing.
		a.clock.advanceTo(window.Add(time.Minute))
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			ops := opsOf(t, a.world, "provider_cancel")
			return len(ops) == 1 && ops[0].Status == "expired" && ops[0].BlockedBy == nil
		}, 20*time.Second, 100*time.Millisecond, "the held delete expires at its window")
		settleOperations(t, fleet)
		require.Equal(t, json.Number("0"), incidentByID(t, a.alpha, trip.ID).Evidence["operations"], "the trip holds it no more")

		// The trip ends: nothing runs.
		a.clock.advanceTo(*trip.ExpiresAt)
		runRegistered(t, fleet, "openrails.hold_recheck", 1)
		require.Equal(t, billing.IncidentResolved, incidentByID(t, a.alpha, trip.ID).Status)
		wakeJobs(t, fleet, "openrails.provider_operation")
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule), "an expired write is dropped, never run")
		require.Zero(t, p.core.ScheduleDeletes(schedule))
		require.Equal(t, "expired", opsOf(t, a.world, "provider_cancel")[0].Status)
	})

	t.Run("OR-J34-S48/a-trip-holds-a-day-whatever-its-windows-and-a-reset-releases-it-at-once", func(t *testing.T) {
		a := newAuthorityWorld(t, merchantHourly(2))
		grants := destructiveAccesses(t, a, 5, "held-access")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		trip := onlyTrip(t, a.alpha)
		release := trippedAt(t, trip).Add(24 * time.Hour)
		require.NotNil(t, trip.ExpiresAt)
		require.True(t, release.Equal(*trip.ExpiresAt), "it is listed with its expiry, a day after the trip: %s", trip.ExpiresAt)

		// Its hour rolls back under quota, then its day all but a minute: it
		// still holds, and refuses the revoke.
		for _, at := range []time.Time{trippedAt(t, trip).Add(61 * time.Minute), release.Add(-time.Minute)} {
			a.clock.advanceTo(at)
			requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
			require.Nil(t, destructiveAccess(t, a, grants[2].ID).RevokedAt)
			require.Equal(t, billing.IncidentOpen, incidentByID(t, a.alpha, trip.ID).Status)
		}

		// A day after the trip the next action is admitted, and the trip ends
		// at its expiry with no person.
		a.clock.advanceTo(release)
		require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]))
		require.NotNil(t, destructiveAccess(t, a, grants[2].ID).RevokedAt)
		ended := incidentByID(t, a.alpha, trip.ID)
		require.Equal(t, billing.IncidentResolved, ended.Status)
		require.True(t, release.Equal(*ended.ResolvedAt), "it ended at its expiry: %s", ended.ResolvedAt)
		require.Nil(t, ended.ResolvedBy, "OpenRails ended it")
		require.Equal(t, 1, incidentEvents(t, a.alpha, billing.HostEventIncidentResolved, trip.ID))
		requireTypedHostFacts(t, eventLog(t, a.alpha))

		// An ended trip has nothing to reset.
		status, raw := a.request(t, "POST", resolveHoldPath(trip.ID), a.aliceToken, billing.ResolveIncidentParams{Reason: "reviewed"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"resource_conflict"`)

		// The hour holds the one admitted: one more fits, and the next trips
		// again, a new episode of the trip's incident. A person's reset
		// releases it at once.
		require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, grants[3]))
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[4]), billing.CodeRateLimitExceeded)
		again := onlyTrip(t, a.alpha)
		require.Equal(t, trip.ID, again.ID)
		require.EqualValues(t, 2, again.Episode)
		_, managerToken := configManager(t, a)
		status, raw = a.request(t, "POST", resolveHoldPath(again.ID), managerToken, billing.ResolveIncidentParams{Reason: "reviewed the revocations"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, grants[4]))
		require.NotNil(t, destructiveAccess(t, a, grants[4].ID).RevokedAt)
	})

	t.Run("OR-J34-S57/a-persons-reset-resolves-the-trips-incident-as-theirs", func(t *testing.T) {
		a := newAuthorityWorld(t, merchantHourly(2))
		grants := destructiveAccesses(t, a, 3, "reset-incident")
		for _, g := range grants[:2] {
			require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, g))
		}
		requireCode(t, revokeAccess(t.Context(), a.alphaRemote, grants[2]), billing.CodeRateLimitExceeded)
		trip := onlyTrip(t, a.alpha)
		manager, managerToken := configManager(t, a)

		// Dismissing a hold is refused: it is resolved, saying why.
		status, raw := a.request(t, "POST", "/v1/incidents/"+trip.ID.String()+"/dismiss", managerToken, billing.DismissIncidentParams{Reason: "not ours"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_not_actionable"`)
		status, raw = a.request(t, "POST", resolveHoldPath(trip.ID), managerToken, billing.ResolveIncidentParams{})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)

		status, raw = a.request(t, "POST", resolveHoldPath(trip.ID), managerToken, billing.ResolveIncidentParams{Reason: "reviewed the revocations"})
		require.Equal(t, http.StatusOK, status, string(raw))
		reset := incidentByID(t, a.alpha, trip.ID)
		require.Equal(t, billing.IncidentResolved, reset.Status)
		require.NotNil(t, reset.ResolvedBy, "a person resolved it")
		require.Contains(t, *reset.ResolvedBy, manager.ID)
		require.Equal(t, "reviewed the revocations", *reset.Reason)
	})

	t.Run("OR-J34-S49/only-the-right-person-resets-a-trip-and-a-reset-restarts-its-windows", func(t *testing.T) {
		reason := billing.ResolveIncidentParams{Reason: "reviewed the revocations"}
		t.Run("merchant", func(t *testing.T) {
			a := newAuthorityWorld(t, merchantHourly(2))
			grants := destructiveAccesses(t, a, 5, "reset-access")
			// Alice, who holds the merchant's configuration authority, trips it.
			revoke := func(g billing.EntitlementGrant) (int, []byte) {
				return a.request(t, "POST", "/v1/entitlement-grants/"+g.ID.String()+"/revoke", a.aliceToken, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
			}
			for _, g := range grants[:2] {
				status, raw := revoke(g)
				require.Equal(t, http.StatusOK, status, string(raw))
			}
			status, raw := revoke(grants[2])
			require.Equal(t, http.StatusTooManyRequests, status, string(raw))
			trip := onlyTrip(t, a.alpha)
			require.Equal(t, "merchant", trip.Evidence["scope"])
			trigger, _, _ := holdEvidence(t, a.alpha, trip)
			require.Equal(t, a.alice.ID, trigger.ID)
			resolve := resolveHoldPath(trip.ID)

			manager, managerToken := configManager(t, a)
			managerResets := holdResets(t, a, managerToken)
			require.True(t, managerResets.MerchantBreaker)
			require.False(t, managerResets.DeploymentBreaker)
			require.Equal(t, billing.HoldResets{}, holdResets(t, a, a.alphaKey.Secret))
			require.True(t, holdResets(t, a, a.aliceToken).MerchantBreaker)

			for _, caller := range []struct {
				token  string
				opened bool
			}{{a.aliceToken, true}, {managerToken, false}} {
				status, raw := a.request(t, http.MethodGet, "/v1/incidents/"+trip.ID.String(), caller.token, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				var view billing.Incident
				require.NoError(t, json.Unmarshal(raw, &view))
				require.Equal(t, caller.opened, view.HoldOpenedByCaller)
			}

			// Not by the person who tripped it, an application, or an
			// application naming a manager as its invoker: it takes a person.
			for _, c := range []struct {
				who, credential string
				headers         []map[string]string
				code            billing.ErrorCode
			}{
				{"the triggering person", a.aliceToken, nil, billing.CodePermissionRequired},
				{"an application", a.alphaKey.Secret, nil, billing.CodePersonRequired},
				{"an application acting for a manager", a.alphaKey.Secret, []map[string]string{{"X-Actor-ID": manager.ID, "X-Invoker-ID": manager.ID}}, billing.CodePersonRequired},
			} {
				status, raw := a.request(t, "POST", resolve, c.credential, reason, c.headers...)
				require.Equal(t, http.StatusForbidden, status, "%s: %s", c.who, raw)
				require.Contains(t, string(raw), `"code":"`+string(c.code)+`"`, c.who)
			}
			// Nor by the host naming the person who tripped it.
			self, err := embedded.ActingFor(a.alpha, trigger)
			require.NoError(t, err)
			_, err = invoke[*billing.Incident](t.Context(), self, "ResolveIncident", trip.ID, reason)
			requireCode(t, err, billing.CodePermissionRequired)
			require.Equal(t, billing.IncidentOpen, incidentByID(t, a.alpha, trip.ID).Status)

			// The merchant's configuration manager resets it.
			status, raw = a.request(t, "POST", resolve, managerToken, reason)
			require.Equal(t, http.StatusOK, status, string(raw))
			_, _, resolvedBy := holdEvidence(t, a.alpha, trip)
			require.NotNil(t, resolvedBy)
			require.Contains(t, *resolvedBy, manager.ID)
			require.Equal(t, 1, incidentEvents(t, a.alpha, billing.HostEventIncidentResolved, trip.ID))

			// The reset restarts the merchant's windows: two more fit the same
			// hour, and the next trips it again.
			a.clock.Advance(time.Minute)
			for _, g := range grants[2:4] {
				status, raw := revoke(g)
				require.Equal(t, http.StatusOK, status, string(raw))
			}
			status, raw = revoke(grants[4])
			require.Equal(t, http.StatusTooManyRequests, status, string(raw))
			require.EqualValues(t, 2, onlyTrip(t, a.alpha).Episode)
		})
		t.Run("deployment", func(t *testing.T) {
			var operator, rootManager iam.Role
			a := newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
				operator = c.Roles.Root.Role("breaker-operator", mustPermission(t, string(billing.RootConfigManage)), mustPermission(t, string(billing.RootAdminRateLimitsUnlock)))
				rootManager = c.Roles.Root.Role("breaker-root-manager", mustPermission(t, string(billing.RootConfigManage)))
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
			trip := onlyDeploymentTrip(t, a.alpha)
			require.Equal(t, "deployment", trip.Evidence["scope"])
			resolve := resolveHoldPath(trip.ID)

			// Merchant authority alone does not reach the deployment's
			// incident.
			_, managerToken := configManager(t, a)
			for _, token := range []string{managerToken, a.aliceToken} {
				status, raw := a.request(t, "POST", resolve, token, reason)
				require.Equal(t, http.StatusNotFound, status, string(raw))
			}
			require.Equal(t, billing.IncidentOpen, onlyDeploymentTrip(t, a.alpha).Status)

			manager := authtest.NewUser(t, a.auth)
			authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(manager.ID), rootManager)
			rootManagerToken := signIn(t, a.auth, manager).AccessToken
			require.False(t, holdResets(t, a, rootManagerToken).DeploymentBreaker)
			status, raw := a.request(t, "POST", resolve, rootManagerToken, reason)
			require.Equal(t, http.StatusForbidden, status, string(raw))
			require.Contains(t, string(raw), `"code":"permission_required"`)

			// A root operator holding the unlock resets it.
			user := authtest.NewUser(t, a.auth)
			authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(user.ID), operator)
			operatorToken := signIn(t, a.auth, user).AccessToken
			require.True(t, holdResets(t, a, operatorToken).DeploymentBreaker)
			status, raw = a.request(t, "POST", resolve, operatorToken, reason)
			require.Equal(t, http.StatusOK, status, string(raw))
			_, _, resolvedBy := holdEvidence(t, a.alpha, trip)
			require.NotNil(t, resolvedBy)
			require.Contains(t, *resolvedBy, user.ID)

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
		require.Empty(t, incidentsOf(t, a.alpha, incidents.HoldBreaker, "", billing.IncidentResolved))

		// The day's quota is exactly what its customers allow.
		status, retry, raw, err := cancelOwn(t.Context(), a, members[5])
		require.NoError(t, err)
		requireTripped(t, status, retry, raw, destructive.TripHold)
		requireTrip(t, onlyTrip(t, a.alpha), "merchant", "day", 5, 5)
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
			sub, err := a.alpha.Subscriptions().Get(t.Context(), m.sub)
			require.NoError(t, err)
			if sub.Status == billing.SubscriptionActive && sub.CancelAtPeriodEnd {
				canceled++
			}
		}
		require.Equal(t, 3, canceled, "exactly the admitted cancels took effect")
		requireTrip(t, onlyTrip(t, a.alpha), "merchant", "hour", 3, 3)
	})

	t.Run("OR-J34-S52/the-deployments-trip-is-the-deployments-incident-and-root-resets-it-from-any-merchant", func(t *testing.T) {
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
		// Alpha's first is the deployment's fifth: the deployment trips.
		requireCode(t, revokeAccess(t.Context(), w.alpha, alphas[0]), billing.CodeRateLimitExceeded)
		trip := onlyDeploymentTrip(t, w.alpha)
		require.Equal(t, "deployment", trip.Evidence["scope"])

		// Root reads it from every merchant with when it ends: a day after the
		// trip, and still then once its hour rolled back. No merchant lists it
		// as its own.
		for _, advance := range []time.Duration{0, 90 * time.Minute} {
			w.clock.Advance(advance)
			for _, client := range []*openrails.Client{w.alpha, w.beta, gamma} {
				for _, listed := range []billing.Incident{onlyDeploymentTrip(t, client), incidentByID(t, client, trip.ID)} {
					require.Equal(t, trip.ID, listed.ID)
					require.True(t, listed.Deployment)
					require.Equal(t, billing.IncidentOpen, listed.Status)
					require.NotNil(t, listed.ExpiresAt)
					require.True(t, trippedAt(t, trip).Add(24*time.Hour).Equal(*listed.ExpiresAt), "%s", listed.ExpiresAt)
				}
				require.Empty(t, trips(t, client))
			}
		}

		// A reviewer at beta resets it while it holds; the deployment's windows
		// restarted, alpha's refused revoke fits.
		reviewer, err := embedded.ActingFor(w.beta, holdReviewer)
		require.NoError(t, err)
		resolved, err := invoke[*billing.Incident](t.Context(), reviewer, "ResolveIncident", trip.ID, billing.ResolveIncidentParams{Reason: "reviewed the deployment's revocations"})
		require.NoError(t, err)
		require.Equal(t, trip.ID, resolved.ID)
		require.Equal(t, billing.IncidentResolved, resolved.Status)
		require.Empty(t, deploymentTrips(t, w.alpha))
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
		rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND intent_type = 'nmi_vault_discard' AND origin = 'system'", a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		require.Len(t, ids, 2)
		// Limited writes hold the system's discards; Alice releases both.
		runVaultDiscards(t, a)
		require.Len(t, p.core.Vaults(), 2, "limited writes hold them")
		held := incidentsOf(t, a.alpha, incidents.HoldControls, incidents.ControlLimited, "")
		require.Len(t, held, 1)
		release := billing.IncidentActionParams{Reason: "reviewed: declined cards' vaults", Operations: []billing.ProviderOperationID{billing.ProviderOperationID(ids[0]), billing.ProviderOperationID(ids[1])}}
		status, raw := actOn(t, a, a.aliceToken, held[0].ID, incidents.ActionReleaseHeld, release)
		require.Equal(t, http.StatusOK, status, string(raw))

		// The first fits the hour's quota of one; the second trips it, as
		// Alice's: she approved it.
		runVaultDiscards(t, a)
		require.Len(t, p.core.Vaults(), 1)
		trip := onlyTrip(t, a.alpha)
		require.Equal(t, "decline_cleanup", trip.Subject)
		trigger, _, _ := holdEvidence(t, a.alpha, trip)
		require.Equal(t, a.alice.ID, trigger.ID)

		// She cannot reset it; the merchant's configuration manager can, and
		// the reset releases the held cleanup.
		reason := billing.ResolveIncidentParams{Reason: "reviewed the approved cleanups"}
		status, raw = a.request(t, http.MethodPost, resolveHoldPath(trip.ID), a.aliceToken, reason)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		require.Equal(t, billing.IncidentOpen, incidentByID(t, a.alpha, trip.ID).Status)
		manager, managerToken := configManager(t, a)
		status, raw = a.request(t, http.MethodPost, resolveHoldPath(trip.ID), managerToken, reason)
		require.Equal(t, http.StatusOK, status, string(raw))
		_, _, resolvedBy := holdEvidence(t, a.alpha, trip)
		require.NotNil(t, resolvedBy)
		require.Contains(t, *resolvedBy, manager.ID)
		a.clock.Advance(intents.ParkRetryInterval)
		runVaultDiscards(t, a)
		require.Empty(t, p.core.Vaults())
	})
}
