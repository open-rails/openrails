//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestIncidentApprovalRace(t *testing.T) {
	t.Run("OR-J15-S315/an-approved-grant-access-records-its-approval-with-the-grant-so-a-converge-cannot-drop-its-approver", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) { w.posture = "full" })
		mid := a.alpha.MerchantID()
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "grant-race", DisplayName: "Grant Race", Entitlements: []string{"grant:race"},
		})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		itemKey := "payment:" + uuid.NewString()
		body, err := json.Marshal(map[string]any{
			"local": map[string]any{
				"customer_id":         customer.String(),
				recommend.EvidenceKey: recommend.GrantAccessRec(customer, product.ID, "legitimize").Map(),
			},
		})
		require.NoError(t, err)
		var row gen.BillingIncident
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			row, err = incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{
				Merchant: mid.UUID(), Type: incidents.AccessMissing, Subject: itemKey, Evidence: body,
			}, incidents.Item{Key: itemKey, Body: body})
			return err
		}))
		incidentID := billing.IncidentID(row.ID)

		committed, release := make(chan struct{}, 1), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var stopped atomic.Bool
		t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point != failpoint.Committed || site.Kind != "grant_access" {
				return nil
			}
			if id, err := merchant.Require(ctx); err != nil || id != mid || !stopped.CompareAndSwap(false, true) {
				return nil
			}
			committed <- struct{}{}
			select {
			case <-release:
			case <-time.After(time.Minute):
			}
			return nil
		}))

		type answer struct {
			res *billing.IncidentActionResult
			err error
		}
		answered := make(chan answer, 1)
		go func() {
			res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, a), "ActOnIncident", incidentID, incidents.ActionGrantAccess,
				billing.IncidentActionParams{Items: []string{itemKey}, Reason: "legitimize grant"})
			answered <- answer{res, err}
		}()
		select {
		case <-committed:
		case <-time.After(30 * time.Second):
			t.Fatal("grant_access never committed")
		}

		// A converge runs before ActOnIncident finishes.
		custID := customer.UUID()
		_, err = converge.NewConvergeEngine(database, a.clock).Converge(merchant.WithID(t.Context(), mid), converge.Scope{Merchant: mid, Customer: &custID})
		require.NoError(t, err)

		releaseOnce()
		var got answer
		select {
		case got = <-answered:
		case <-time.After(time.Minute):
			t.Fatal("grant_access approval never answered")
		}
		require.NoError(t, got.err)
		require.Len(t, got.res.Done, 1)
		require.Equal(t, billing.IncidentActionCompleted, got.res.Done[0].Outcome)

		resolved := incidentByID(t, a.alpha, incidentID)
		require.Equal(t, billing.IncidentResolved, resolved.Status)
		require.NotNil(t, resolved.ResolvedBy, "resolved as its approver's, not OpenRails'")
		item := itemOf(t, a, a.aliceToken, incidentID)
		require.NotNil(t, item.ActedBy)
		require.Equal(t, *item.ActedBy, *resolved.ResolvedBy)
		require.NotNil(t, item.ClearedAt)
	})

	t.Run("OR-J15-S316/an-approved-revoke-access-records-its-approval-with-the-revoke-so-a-converge-cannot-drop-its-approver", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) { w.posture = "full" })
		mid := a.alpha.MerchantID()
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "revoke-race", DisplayName: "Revoke Race", Entitlements: []string{"revoke:race"},
		})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.New())
		granted, err := a.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{
			{CustomerID: customer, ProductID: product.ID, Hours: ptr(48), Reason: billing.GrantReasonComp},
		}, openrails.WithIdempotencyKey("revoke-race-grant"))
		require.NoError(t, err)
		require.Len(t, granted, 1)
		accessID := granted[0].ID.UUID()

		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		itemKey := "product_access:" + accessID.String()
		body, err := json.Marshal(map[string]any{
			"local": map[string]any{
				"customer_id":         customer.String(),
				recommend.EvidenceKey: recommend.RevokeAccessRec(accessID.String(), "").Map(),
			},
		})
		require.NoError(t, err)
		var row gen.BillingIncident
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			row, err = incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{
				Merchant: mid.UUID(), Type: incidents.AccessUnjustified, Subject: converge.KindGrantExcess.Subject, Evidence: body,
			}, incidents.Item{Key: itemKey, Body: body})
			return err
		}))
		incidentID := billing.IncidentID(row.ID)

		committed, release := make(chan struct{}, 1), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var stopped atomic.Bool
		t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point != failpoint.Committed || site.Kind != string(destructive.RevokeAccess) || site.Operation != accessID {
				return nil
			}
			if id, err := merchant.Require(ctx); err != nil || id != mid || !stopped.CompareAndSwap(false, true) {
				return nil
			}
			committed <- struct{}{}
			select {
			case <-release:
			case <-time.After(time.Minute):
			}
			return nil
		}))

		type answer struct {
			res *billing.IncidentActionResult
			err error
		}
		answered := make(chan answer, 1)
		go func() {
			res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, a), "ActOnIncident", incidentID, incidents.ActionRevokeAccess,
				billing.IncidentActionParams{Items: []string{itemKey}, Reason: "revoke excess grant"})
			answered <- answer{res, err}
		}()
		select {
		case <-committed:
		case <-time.After(30 * time.Second):
			t.Fatal("revoke_access never committed")
		}

		// A converge runs before ActOnIncident finishes.
		custID := customer.UUID()
		_, err = converge.NewConvergeEngine(database, a.clock).Converge(merchant.WithID(t.Context(), mid), converge.Scope{Merchant: mid, Customer: &custID})
		require.NoError(t, err)

		releaseOnce()
		var got answer
		select {
		case got = <-answered:
		case <-time.After(time.Minute):
			t.Fatal("revoke_access approval never answered")
		}
		require.NoError(t, got.err)
		require.Len(t, got.res.Done, 1)
		require.Equal(t, billing.IncidentActionCompleted, got.res.Done[0].Outcome)

		resolved := incidentByID(t, a.alpha, incidentID)
		require.Equal(t, billing.IncidentResolved, resolved.Status)
		require.NotNil(t, resolved.ResolvedBy, "resolved as its approver's, not OpenRails'")
		item := itemOf(t, a, a.aliceToken, incidentID)
		require.NotNil(t, item.ActedBy)
		require.Equal(t, *item.ActedBy, *resolved.ResolvedBy)
		require.NotNil(t, item.ClearedAt)
	})

	t.Run("OR-J15-S317/an-approved-cancel-operation-records-its-approval-with-the-cancel-so-a-health-pass-cannot-drop-its-approver", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		mid := a.alpha.MerchantID()
		fleet := quietFleet(t, a.world)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		psp := psps.Items[0].ID.UUID()
		actionsTable := pgx.Identifier{a.schema, "actions"}.Sanitize()
		now := a.clock.Now()
		var opID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"INSERT INTO "+actionsTable+" (merchant_id, rail, intent_type, idempotency_key, status, attempts, next_attempt_at, origin, psp_id, created_at) VALUES ($1, 'stripe', 'critical_operation', $2, 'pending', 0, $3, 'system', $4, $5) RETURNING id",
			mid.UUID(), "stuck-cancel-race", now.Add(-25*time.Hour), psp, now.Add(-48*time.Hour)).Scan(&opID))

		runRegistered(t, fleet, "openrails.merchant_health", 1)
		found := incidentsOf(t, a.alpha, incidents.OperationUnsettled, incidents.OperationStuck, "")
		require.Len(t, found, 1)
		incidentID := found[0].ID

		committed, release := make(chan struct{}, 1), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var stopped atomic.Bool
		t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point != failpoint.Committed || site.Kind != "cancel_operation" || site.Operation != opID {
				return nil
			}
			if id, err := merchant.Require(ctx); err != nil || id != mid || !stopped.CompareAndSwap(false, true) {
				return nil
			}
			committed <- struct{}{}
			select {
			case <-release:
			case <-time.After(time.Minute):
			}
			return nil
		}))

		type answer struct {
			res *billing.IncidentActionResult
			err error
		}
		answered := make(chan answer, 1)
		go func() {
			res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, a), "ActOnIncident", incidentID, incidents.ActionCancelOperation,
				billing.IncidentActionParams{Items: []string{opID.String()}, Reason: "cancel stuck op"})
			answered <- answer{res, err}
		}()
		select {
		case <-committed:
		case <-time.After(30 * time.Second):
			t.Fatal("cancel_operation never committed")
		}

		// The health pass sees the superseded operation before ActOnIncident finishes.
		runRegistered(t, fleet, "openrails.merchant_health", 1)

		releaseOnce()
		var got answer
		select {
		case got = <-answered:
		case <-time.After(time.Minute):
			t.Fatal("cancel_operation approval never answered")
		}
		require.NoError(t, got.err)
		require.Len(t, got.res.Done, 1)
		require.Equal(t, billing.IncidentActionCompleted, got.res.Done[0].Outcome)

		resolved := incidentByID(t, a.alpha, incidentID)
		require.Equal(t, billing.IncidentResolved, resolved.Status)
		require.NotNil(t, resolved.ResolvedBy, "resolved as its approver's, not OpenRails'")
		item := itemOf(t, a, a.aliceToken, incidentID)
		require.NotNil(t, item.ActedBy)
		require.Equal(t, *item.ActedBy, *resolved.ResolvedBy)
		require.NotNil(t, item.ClearedAt)
	})

	t.Run("OR-J15-S318/an-approved-cancel-and-refund-without-a-provider-schedule-records-its-approval-with-the-local-cancel-so-a-converge-leaves-the-record-waiting-for-its-refunds", func(t *testing.T) {
		a, provider, keptSub := purchasedMembership(t, 7*24)
		mid := a.alpha.MerchantID()
		a.clock.Advance(time.Hour)
		// Buy a second engine-owned subscription for another customer sharing the
		// same email: neither has a provider schedule, and the duplicate has a
		// settled charge.
		token2 := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		input2 := billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: *keptSub.PriceID}},
			ExpectedTotal: ptr(decUSD(10_000_000)),
			Reusable:      ptr(true),
			Payment:       &billing.PaymentParams{Token: token2},
		}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, input2, map[string]string{"Idempotency-Key": "membership-dup-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice2 := paidCheckoutInvoiceOf(t, a.alpha, raw)
		require.NotNil(t, invoice2.Lines[0].SubscriptionID)
		dupSub := *invoice2.Lines[0].SubscriptionID
		contactsTable := pgx.Identifier{a.schema, "customer_contacts"}.Sanitize()
		_, err := a.pool.Exec(t.Context(),
			"INSERT INTO "+contactsTable+" (merchant_id, customer_id, email) VALUES ($1, $2, 'same@example.com'), ($1, $3, 'same@example.com') ON CONFLICT (merchant_id, customer_id) DO UPDATE SET email = EXCLUDED.email",
			mid.UUID(), keptSub.CustomerID.UUID(), uuid.MustParse(a.bob.ID))
		require.NoError(t, err)

		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		fleet := quietFleet(t, a.world)
		runConverge := func() {
			t.Helper()
			bobID := uuid.MustParse(a.bob.ID)
			_, err := converge.NewConvergeEngine(database, a.clock).Converge(merchant.WithID(t.Context(), mid), converge.Scope{Merchant: mid, Customer: &bobID})
			require.NoError(t, err)
		}
		runConverge()
		duplicates := func(state billing.IncidentStatus) ([]billing.Incident, []billing.IncidentItem) {
			t.Helper()
			found := incidentsOf(t, a.alpha, incidents.BillingDuplicate, duplicateSubscriptions, state)
			if len(found) != 1 {
				return found, nil
			}
			items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{IncludeCleared: true})
			require.NoError(t, err)
			return found, items.Items
		}
		found, records := duplicates("")
		require.Len(t, found, 1)
		require.Len(t, records, 1)
		require.Equal(t, duplicatePair(dupSub, keptSub.ID), records[0].Key)

		armDestructive(t, a, true)
		setWritePosture(t, a.world, "readonly", mid)

		committed, release := make(chan struct{}, 1), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var stopped atomic.Bool
		t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point != failpoint.Committed || site.Kind != string(destructive.CancelSubscription) || site.Subscription != dupSub.UUID() {
				return nil
			}
			if id, err := merchant.Require(ctx); err != nil || id != mid || !stopped.CompareAndSwap(false, true) {
				return nil
			}
			committed <- struct{}{}
			select {
			case <-release:
			case <-time.After(time.Minute):
			}
			return nil
		}))

		type answer struct {
			res *billing.IncidentActionResult
			err error
		}
		answered := make(chan answer, 1)
		go func() {
			res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, a), "ActOnIncident", found[0].ID, incidents.ActionCancelAndRefund,
				billing.IncidentActionParams{Items: []string{records[0].Key}, Reason: "billed twice without schedule"})
			answered <- answer{res, err}
		}()
		select {
		case <-committed:
		case <-time.After(30 * time.Second):
			t.Fatal("CancelDuplicate never committed")
		}

		// Local cancel committed with no provider stop and before refunds are queued:
		// a converge sees only the kept subscription live, yet must leave the approved
		// record open with its approver named.
		runConverge()
		open, items := duplicates("")
		require.Len(t, open, 1, "the record stays open until its refund is queued and completes")
		require.Equal(t, found[0].ID, open[0].ID)
		require.Equal(t, found[0].Episode, open[0].Episode)
		require.Len(t, items, 1)
		require.NotNil(t, items[0].ActedBy)
		require.NotNil(t, items[0].Action)
		require.Equal(t, string(incidents.ActionCancelAndRefund), *items[0].Action)
		require.Nil(t, items[0].ClearedAt)

		// Approval resumes: refund is queued on the open record and held under readonly.
		releaseOnce()
		var got answer
		select {
		case got = <-answered:
		case <-time.After(time.Minute):
			t.Fatal("cancel_and_refund approval never answered")
		}
		require.NoError(t, got.err)
		require.Len(t, got.res.Done, 1)
		require.Equal(t, billing.IncidentActionQueued, got.res.Done[0].Outcome)
		require.Len(t, got.res.Done[0].Operations, 1)

		open, items = duplicates("")
		require.Len(t, open, 1)
		require.Len(t, items, 1)
		require.Equal(t, got.res.Done[0].Operations, items[0].Operations)
		require.Nil(t, items[0].ClearedAt)
		approver := *items[0].ActedBy

		// Writes resume: the refund runs and the incident resolves as its approver's.
		setWritePosture(t, a.world, "full", mid)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			openNow, _ := duplicates("")
			return len(openNow) == 0
		}, time.Minute, 200*time.Millisecond, "refund ran: the record clears and its incident resolves")
		resolved, _ := duplicates(billing.IncidentResolved)
		require.Len(t, resolved, 1)
		require.Equal(t, found[0].Episode, resolved[0].Episode)
		require.NotNil(t, resolved[0].ResolvedBy, "as its approver's")
		require.Equal(t, approver, *resolved[0].ResolvedBy)
	})

	t.Run("OR-J15-S319/an-approved-subscription-access-revoke-records-its-approval-with-the-revoke-so-a-system-resolve-cannot-drop-its-approver", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		mid := a.alpha.MerchantID()
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		psp := psps.Items[0].ID.UUID()

		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		subject := "subscription:" + sub.ID.UUID().String()
		body, err := json.Marshal(map[string]any{recommend.EvidenceKey: recommend.RevokeSubscriptionAccessRec(sub.ID, sub.CustomerID).Map()})
		require.NoError(t, err)
		var row gen.BillingIncident
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			row, err = incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{
				Merchant: mid.UUID(), Type: incidents.PullDisputeChargeback, PSP: &psp, Subject: subject, Evidence: body,
			}, incidents.Item{Key: subject, Body: body})
			return err
		}))
		incidentID := billing.IncidentID(row.ID)

		committed, release := make(chan struct{}, 1), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var stopped atomic.Bool
		t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point != failpoint.Committed || site.Kind != "revoke_subscription_access" || site.Subscription != sub.ID.UUID() {
				return nil
			}
			if id, err := merchant.Require(ctx); err != nil || id != mid || !stopped.CompareAndSwap(false, true) {
				return nil
			}
			committed <- struct{}{}
			select {
			case <-release:
			case <-time.After(time.Minute):
			}
			return nil
		}))

		type answer struct {
			res *billing.IncidentActionResult
			err error
		}
		answered := make(chan answer, 1)
		go func() {
			res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, a), "ActOnIncident", incidentID, incidents.ActionRevokeAccess,
				billing.IncidentActionParams{Items: []string{subject}, Reason: "chargeback access revoke"})
			answered <- answer{res, err}
		}()
		select {
		case <-committed:
		case <-time.After(30 * time.Second):
			t.Fatal("subscription revoke_access never committed")
		}

		// A provider read resolves the pull incident before ActOnIncident finishes.
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			_, err := incidents.Resolve(ctx, database.Gen(ctx), mid.UUID(), incidents.PullDisputeChargeback, &psp, subject)
			return err
		}))

		releaseOnce()
		var got answer
		select {
		case got = <-answered:
		case <-time.After(time.Minute):
			t.Fatal("subscription revoke_access approval never answered")
		}
		require.NoError(t, got.err)
		require.Len(t, got.res.Done, 1)
		require.Equal(t, billing.IncidentActionCompleted, got.res.Done[0].Outcome)

		resolved := incidentByID(t, a.alpha, incidentID)
		require.Equal(t, billing.IncidentResolved, resolved.Status)
		require.NotNil(t, resolved.ResolvedBy, "resolved as its approver's, not OpenRails'")
		item := itemOf(t, a, a.aliceToken, incidentID)
		require.NotNil(t, item.ActedBy)
		require.Equal(t, *item.ActedBy, *resolved.ResolvedBy)
		require.NotNil(t, item.ClearedAt)
	})
}
