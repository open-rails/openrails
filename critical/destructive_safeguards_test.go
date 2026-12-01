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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/solanafake"
	"github.com/stretchr/testify/require"
)

func TestDestructiveSafeguards(t *testing.T) {
	t.Run("OR-J34-S39/a-spent-solana-schedule-waits-past-due-while-the-switch-is-off", func(t *testing.T) {
		// This policy retries no weekly renewal: the first refused pull spends it.
		s := newSolanaWorld(t, true, solanaFixtureOptions{dunning: &billing.DunningPolicy{Tiers: []billing.DunningTier{{}}}})
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		// The wallet can no longer pay the renewal.
		s.node.Fund(s.payer.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint), 1)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		s.clock.Advance(due.Add(pullMargin).Sub(s.clock.Now()))
		sends := s.wire.sends()
		wakeOperations(t, fleet)
		require.Eventually(t, func() bool { return s.wire.sends() > sends }, 20*time.Second, 20*time.Millisecond, "the due pull is sent and the chain refuses it")
		held := func() []billing.Finding {
			page, err := s.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.terminal_outcome.held"})
			require.NoError(t, err)
			return page.Items
		}
		require.Eventually(t, func() bool { return len(held()) == 1 }, 20*time.Second, 20*time.Millisecond, "the spent schedule's cancellation is refused")
		settleOperations(t, fleet)
		current, err := s.alpha.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionPastDue, current.Status, "with the switch off a spent schedule cancels nothing")
		require.True(t, s.entitled(t, sub.CustomerID, "chain:paid"), "and the member keeps access")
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
			res, err := b.a.alpha.ImportBilling(t.Context(), book)
			landA <- landed{res, err}
		}()
		select {
		case <-paused:
		case <-time.After(30 * time.Second):
			t.Fatal("A never reached its landing")
		}
		go func() {
			res, err := b.a.alpha.ImportBilling(t.Context(), book)
			landB <- landed{res, err}
		}()
		require.Eventually(t, func() bool { return b.waitingOn("name: LockMerchantImports") }, 30*time.Second, 20*time.Millisecond, "B waits for A's book")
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
			require.Equal(t, billing.SubscriptionUnverified, b.status(c.Customer), "each landed once")
		}
	})

	t.Run("OR-J34-S41/an-archive-exports-right-after-a-catalog-edit", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		meter, err := w.alpha.GetMeter(t.Context(), "compute")
		require.NoError(t, err)
		require.NotNil(t, meter.PriceID)
		price, err := w.alpha.GetPrice(t.Context(), *meter.PriceID)
		require.NoError(t, err)
		archived, err := w.alpha.UpdatePrice(t.Context(), price.ID, billing.UpdatePriceParams{
			Archived: catalog.Value(true), ExpectedRevision: &price.Revision,
		})
		require.NoError(t, err)
		require.True(t, archived.Archived)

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
		status, raw := a.request(t, http.MethodPost, "/v1/admin/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Stop future renewals"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, cancelActions(t, a, "started"), 1, "the staff cancel's NMI delete waits for its provider effect")
		var out bytes.Buffer
		err := a.alpha.ExportBillingArchive(t.Context(), &out)
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodeBillingArchiveUnsupportedState, refused.Code)
		require.Equal(t, "destructive_actions", refused.Metadata["table"], "its effect may still land")
	})

	t.Run("OR-J34-S43/a-restore-waits-a-day-after-a-prune-that-can-be-undone", func(t *testing.T) {
		source := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "pruned-target"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source)
		_, err = client.ImportBillingArchive(t.Context(), bytes.NewReader(archive))
		require.NoError(t, err)

		// A prune of the restored book ends now, by the target's clock: the
		// record its undo reads.
		database, err := producerDB(target.pool, target.schema)
		require.NoError(t, err)
		mid := client.MerchantID().UUID()
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), client.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			run := uuid.New()
			if _, err := q.CreateDestructiveRun(ctx, gen.CreateDestructiveRunParams{ID: run, MerchantID: mid, Kind: "prune", Actor: "critical operator", Coverage: []byte(`{}`)}); err != nil {
				return err
			}
			_, err := q.FinishDestructiveRun(ctx, gen.FinishDestructiveRunParams{MerchantID: mid, ID: run, Status: "completed", Now: target.clock.Now().UTC(), Affected: []byte(`{}`)})
			return err
		}))

		// The book's restore, replayed, waits while the prune can be undone.
		_, err = client.ImportBillingArchive(t.Context(), bytes.NewReader(archive))
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodeBillingArchiveUnsupportedState, refused.Code)
		require.Equal(t, "maintenance_runs", refused.Metadata["table"])
		target.clock.Advance(25 * time.Hour)
		replay, err := client.ImportBillingArchive(t.Context(), bytes.NewReader(archive))
		require.NoError(t, err, "a day on, by the deployment's clock")
		require.True(t, replay.AlreadyImported)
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
		res, err := b.a.alpha.ImportBilling(t.Context(), book)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"other-live", "holder-second"}, res.Imported, "NMI bills the second schedule whether or not the book records it")
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		held, err := b.a.alpha.ListSubscriptions(t.Context(), billing.SubscriptionListParams{CustomerID: holder})
		require.NoError(t, err)
		require.Len(t, held.Items, 2, "the second lands beside the first")
		for _, s := range held.Items {
			require.Equal(t, billing.SubscriptionUnverified, s.Status, "each awaits its read")
		}
		require.Equal(t, billing.SubscriptionUnverified, b.status(other))
	})

	t.Run("OR-J34-S34/a-card-removal-counts-once-whoever-asks", func(t *testing.T) {
		a, journal := newNMIWorld(t, merchantHourly(2))
		psps, err := a.alpha.ListPSPs(t.Context(), billing.PSPListParams{})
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
		status, raw := a.request(t, http.MethodDelete, "/v1/admin/customers/"+method.CustomerID.String()+"/payment-methods/"+method.ID.String(), a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusNoContent, status, string(raw))
		require.Equal(t, 1, removals(), "a staff removal is the staff member's admitted action")

		own := save()
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+own.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusNoContent, status, string(raw))
		require.Equal(t, 1, removals(), "the customer's own removal is counted by its operation, not as an admitted action")

		// Each counted once, its provider delete included: the hour's two are
		// spent, and the next removal is refused.
		third := save()
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+third.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusTooManyRequests, status, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		holds, err := a.alpha.ListDestructiveHolds(t.Context(), billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, holds.Items, 1)
		require.Equal(t, "merchant", holds.Items[0].Scope)
		require.Equal(t, "delete_payment_method", holds.Items[0].Action)
		require.EqualValues(t, 2, holds.Items[0].Observed)
		require.EqualValues(t, 2, holds.Items[0].Ceiling)
		kept, err := a.alpha.ListPaymentMethods(t.Context(), third.CustomerID, billing.PaymentMethodListParams{})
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
	product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	price, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD"})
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
	res, err := client.ImportBilling(b.t.Context(), book)
	require.NoError(b.t, err)
	require.Empty(b.t, res.Blocked, "%v", res.Reasons)
}

func (b *nmiBook) status(customer billing.CustomerID) billing.SubscriptionStatus {
	b.t.Helper()
	subs, err := b.a.alpha.ListSubscriptions(b.t.Context(), billing.SubscriptionListParams{CustomerID: customer})
	require.NoError(b.t, err)
	require.Len(b.t, subs.Items, 1)
	return subs.Items[0].Status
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
