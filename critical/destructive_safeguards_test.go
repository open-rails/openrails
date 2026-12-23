//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/solanafake"
	"github.com/stretchr/testify/require"
)

func TestDestructiveSafeguards(t *testing.T) {
	t.Run("OR-J34-S39/a-spent-solana-schedule-ends-locally-while-the-switch-is-off", func(t *testing.T) {
		// Solana subscriptions are engine-owned with no external schedule delete:
		// exhausting the weekly schedule ends locally immediately even while
		// destructive_armed=false.
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		armDestructive(t, s.authorityWorld, false)
		due := *sub.CurrentPeriodEndsAt
		// The wallet can no longer pay the renewal.
		s.node.Fund(s.payer.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint), 1)
		fleet := quietFleet(t, s.world)
		settleOperations(t, fleet)
		sends := s.wire.sends()
		s.clock.advanceTo(due.Add(pullMargin))
		for attempt := 1; attempt <= 3; attempt++ {
			wakeOperations(t, fleet)
			settleOperations(t, fleet)
			require.Equal(t, sends+attempt, s.wire.sends(), "attempt %d reaches the chain", attempt)
			if attempt < 3 {
				next := scheduledRenewalRetry(t, s.authorityWorld, sub.ID, attempt)
				s.clock.advanceTo(next.Add(pullMargin))
			}
		}
		ended := subscriptionState(t, s.authorityWorld, sub.ID, "ended")
		require.NotNil(t, ended.EndReason)
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		require.False(t, s.entitled(t, sub.CustomerID, "chain:paid"), "local access is revoked")
		require.Empty(t, incidentsOf(t, s.alpha, incidents.HoldControls, incidents.ControlDisarmed, ""))
	})

	t.Run("OR-J34-S37/a-merchants-books-land-one-at-a-time", func(t *testing.T) {
		b := newNMIBook(t)
		book := billing.DeclaredBilling{AsOf: b.started, DefaultPSP: billing.PSPRef{Key: "nmi"}}
		for i := range 3 {
			customer := billing.CustomerID(uuid.New())
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
			book.Subscriptions = append(book.Subscriptions, b.live(customer, fmt.Sprintf("race-%02d", i)))
		}
		// A pauses inside its landing, holding the merchant's import; B, the
		// same book, waits for it and then finds what A landed.
		paused, resume := make(chan struct{}), make(chan struct{})
		var pause sync.Once
		remove := failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.BeforeComplete && site.Kind == "billing_import" {
				pause.Do(func() {
					close(paused)
					<-resume
				})
			}
			return nil
		})
		t.Cleanup(remove)
		var once sync.Once
		release := func() { once.Do(func() { close(resume) }) }
		t.Cleanup(release)
		type landed struct {
			res *billing.BillingImportResult
			err error
		}
		landA, landB := make(chan landed, 1), make(chan landed, 1)
		go func() {
			res, err := b.a.alpha.Merchant().Import(t.Context(), book)
			landA <- landed{res, err}
		}()
		select {
		case <-paused:
		case <-time.After(30 * time.Second):
			t.Fatal("A never reached its landing")
		}
		go func() {
			res, err := b.a.alpha.Merchant().Import(t.Context(), book)
			landB <- landed{res, err}
		}()
		eventually(t, func() bool { return b.waitingOn("name: LockMerchantImports") }, 30*time.Second, 20*time.Millisecond, "B waits for A's book")
		release()
		a := <-landA
		require.NoError(t, a.err)
		require.Len(t, a.res.Imported, 3, "%v", a.res.Reasons)
		got := <-landB
		require.NoError(t, got.err)
		require.Empty(t, got.res.Imported, "B lands nothing A landed")
		require.Len(t, got.res.Skipped, 3)
		remove()
		for _, c := range book.Customers {
			require.Equal(t, "unverified", b.syncStatus(c.Customer), "each landed once")
		}
	})

	t.Run("OR-J34-S41/an-archive-exports-right-after-a-catalog-edit", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "compute")
		require.NoError(t, err)
		require.NotNil(t, meter.PriceID)
		price, err := invoke[*billing.Price](t.Context(), w.alpha, "GetPrice", *meter.PriceID)
		require.NoError(t, err)
		withdrawn, err := invoke[*billing.Price](t.Context(), w.alpha, "UpdatePrice", price.ID, billing.UpdatePriceParams{
			Archived: catalog.Value(true), ExpectedRevision: &price.Revision,
		})
		require.NoError(t, err)
		require.False(t, withdrawn.Archived)
		require.NotNil(t, withdrawn.EffectiveUntil)
		safe := w.clock.Now().Add(retention.UsageClockSkew).Truncate(time.Microsecond).Add(time.Microsecond)
		sameInstant(t, safe, *withdrawn.EffectiveUntil)
		read, err := invoke[*billing.Price](t.Context(), w.alpha, "GetPrice", price.ID)
		require.NoError(t, err)
		require.False(t, read.Archived)
		require.NotNil(t, read.EffectiveUntil)
		sameInstant(t, safe, *read.EffectiveUntil)

		var edits int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "destructive_actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND kind = 'catalog_change' AND target = $2 AND state = 'succeeded'",
			w.alpha.MerchantID().UUID(), "price/"+price.ID.String()).Scan(&edits))
		require.Equal(t, 1, edits, "archiving the metered price completed its catalog action")
		archiveBytes(t, w.alpha)
	})

	t.Run("OR-J34-S42/an-archive-export-beside-a-pending-destructive-action-is-refused", func(t *testing.T) {
		a, _, sub := nmiMembership(t)
		armDestructive(t, a, true)
		status, raw := a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Stop future renewals"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, cancelActions(t, a, "started"), 1, "the staff cancel's NMI delete waits for its provider effect")
		var out bytes.Buffer
		err := exportArchive(t.Context(), a.alpha, &out)
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodeBillingArchiveUnsupportedState, refused.Code)
		require.Equal(t, "destructive_actions", refused.Metadata["table"], "its effect may still land")
	})

	t.Run("OR-J34-S43/a-prune-left-running-holds-no-restore-or-export", func(t *testing.T) {
		source := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "CREDITS", Amount: decCredits(1000), Source: "critical", SourceID: "pruned-target"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source)
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)

		// A prune of the restored book that a crash left running.
		database, err := producerDB(target.pool, target.schema)
		require.NoError(t, err)
		mid := client.MerchantID().UUID()
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), client.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
			_, err := gen.New(tx).CreateDestructiveRun(ctx, gen.CreateDestructiveRunParams{ID: uuid.New(), MerchantID: mid, Kind: "prune", Actor: "critical operator", Coverage: []byte(`{}`)})
			return err
		}))

		// Its book's restore replays, and the book exports: a run is the
		// deployment's receipt, not the book's.
		replay, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		require.True(t, replay.AlreadyImported)
		archiveBytes(t, client)
	})

	t.Run("OR-J34-S44/a-provider-owned-subscription-of-a-held-product-lands-beside-it", func(t *testing.T) {
		b := newNMIBook(t)
		// The customer holds the product on a live schedule.
		holder := billing.CustomerID(uuid.New())
		b.land(b.a.alpha, billing.DeclaredBilling{AsOf: b.started, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers: []billing.DeclaredCustomer{{Customer: holder}}, Subscriptions: []billing.DeclaredSubscription{b.live(holder, "holder-live")}})

		// A later book names another live schedule of the customer's on the
		// same product, beside another customer's.
		other := billing.CustomerID(uuid.New())
		book := billing.DeclaredBilling{AsOf: b.started.Add(time.Hour), DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:     []billing.DeclaredCustomer{{Customer: holder}, {Customer: other}},
			Subscriptions: []billing.DeclaredSubscription{b.live(other, "other-live"), b.live(holder, "holder-second")}}
		res, err := b.a.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"other-live", "holder-second"}, res.Imported, "NMI bills the second schedule whether or not the book records it")
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		held, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), b.a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: holder})
		require.NoError(t, err)
		require.Len(t, held.Items, 2, "the second lands beside the first")
		for _, s := range held.Items {
			require.Equal(t, "unverified", subscriptionReadState(t, b.a.world, s.ID), "each awaits its read")
		}
		require.Equal(t, "unverified", b.syncStatus(other))
	})

	t.Run("OR-J34-S34/a-card-removal-counts-once-whoever-asks", func(t *testing.T) {
		a, journal := newNMIWorld(t, merchantHourly(2))
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		save := func() billing.PaymentMethod {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var method billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &method))
			return method
		}
		removals := func() int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+" WHERE merchant_id = $1 AND kind = 'delete_payment_method'", a.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		method := save()
		status, raw := a.request(t, http.MethodDelete, "/v1/customers/"+method.CustomerID.String()+"/payment-methods/"+method.ID.String(), a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, 1, removals(), "a staff removal is the staff member's admitted action")

		own := save()
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+own.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, 1, removals(), "the customer's own removal is counted by its operation, not as an admitted action")

		// Each counted once, its provider delete included: the hour's two are
		// spent, and the next removal is refused.
		third := save()
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+third.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusTooManyRequests, status, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		trip := onlyTrip(t, a.alpha)
		requireTrip(t, trip, "merchant", "hour", 2, 2)
		require.Equal(t, "delete_payment_method", trip.Evidence["kind"])
		kept, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", third.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		index := slices.IndexFunc(kept.Items, func(m billing.PaymentMethod) bool { return m.ID == third.ID })
		require.NotEqual(t, -1, index, "the refused removal keeps the card")
		require.Equal(t, billing.PaymentMethodActive, kept.Items[index].Status)
	})
}

// nmiBook is a merchant whose host lands billing books of NMI schedules on
// one weekly provider price.
type nmiBook struct {
	t       *testing.T
	a       *authorityWorld
	nmi     *nmiJournal
	price   billing.PriceID
	started time.Time
}

func newNMIBook(t *testing.T, configure ...func(*world)) *nmiBook {
	t.Helper()
	a, p := newNMIWorld(t, configure...)
	p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD"})
	require.NoError(t, err)
	return &nmiBook{t: t, a: a, nmi: p, price: price.ID, started: a.clock.Now()}
}

// waitingOn reports a session of the test database waiting on a lock in a
// statement containing marker. It runs off the test goroutine too.
func (b *nmiBook) waitingOn(marker string) bool {
	var n int
	err := b.a.pool.QueryRow(context.Background(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%' AND pid <> pg_backend_pid()", marker).Scan(&n)
	return err == nil && n > 0
}

// live is a book's row of a live NMI schedule ref.
func (b *nmiBook) live(customer billing.CustomerID, ref string) billing.DeclaredSubscription {
	return billing.DeclaredSubscription{SourceID: ref, Customer: customer, Price: b.price, Rail: "nmi", RailSubscriptionID: ref}
}

func (b *nmiBook) land(client *openrails.Client, book billing.DeclaredBilling) {
	b.t.Helper()
	res, err := client.Merchant().Import(b.t.Context(), book)
	require.NoError(b.t, err)
	require.Empty(b.t, res.Blocked, "%v", res.Reasons)
}

func (b *nmiBook) syncStatus(customer billing.CustomerID) string {
	b.t.Helper()
	subs, err := invoke[*billing.ListPage[billing.Subscription]](b.t.Context(), b.a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
	require.NoError(b.t, err)
	require.Len(b.t, subs.Items, 1)
	return subscriptionReadState(b.t, b.a.world, subs.Items[0].ID)
}

type cancelAction struct{ target, origin, issuer, state string }

// cancelActions are alpha's cancel_subscription actions in state ("" for
// every state), by target.
func cancelActions(t *testing.T, a *authorityWorld, state string) []cancelAction {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT target, origin, actor_issuer, state FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND kind = 'cancel_subscription' AND ($2 = '' OR state = $2) ORDER BY target", a.alpha.MerchantID().UUID(), state)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (cancelAction, error) {
		var got cancelAction
		return got, row.Scan(&got.target, &got.origin, &got.issuer, &got.state)
	})
	require.NoError(t, err)
	return out
}
