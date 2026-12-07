//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// migrationHistory is what a subscription's history says of price
// migrations: the changes naming one (applied and blocked moves), and its
// pushes.
func migrationHistory(t *testing.T, client *openrails.Client, sub billing.SubscriptionID) (changes []billing.SubscriptionHistoryChange, pushes []billing.SubscriptionHistoryOperation) {
	t.Helper()
	history, err := invoke[*billing.SubscriptionHistory](t.Context(), client, "GetSubscriptionHistory", sub, billing.PageRequest{Limit: 100})
	require.NoError(t, err)
	require.Empty(t, history.Events.Next)
	for _, e := range history.Events.Items {
		switch {
		case e.Change != nil && e.Change.PriceMigrationID != nil:
			changes = append(changes, *e.Change)
		case e.Operation != nil && e.Operation.Kind == "price_migration_push":
			pushes = append(pushes, *e.Operation)
		}
	}
	return changes, pushes
}

// Every subscriber a migration targets ends with a recorded outcome in its
// history: an applied move is its price change, a push its operation and
// result, and a move that cannot be made one change naming the migration and
// why.
func TestPriceMigrationOutcomes(t *testing.T) {
	t.Run("OR-J19-S26", func(t *testing.T) {
		t.Run("an-engine-renewal-past-an-archived-target-records-its-blocked-move-once", func(t *testing.T) {
			a, _, alice := purchasedMembership(t)
			target := migrationPrice(t, a, alice, "outcome-withdrawn", amount("30 USD"))
			migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *alice.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
			require.NoError(t, err)
			require.Equal(t, 1, migration.Scheduled)
			_, err = invoke[*billing.Price](t.Context(), a.alpha, "UpdatePrice", target.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
			require.NoError(t, err)
			changes, _ := migrationHistory(t, a.alpha, alice.ID)
			require.Empty(t, changes, "nothing is recorded before the move falls due")

			fleet := startFleet(t, a.world)
			first := *alice.CurrentPeriodEndsAt
			renewTo(t, a, fleet, first, map[billing.SubscriptionID]billing.PriceID{alice.ID: *alice.PriceID})
			renewTo(t, a, fleet, first.Add(24*time.Hour), map[billing.SubscriptionID]billing.PriceID{alice.ID: *alice.PriceID})
			changes, pushes := migrationHistory(t, a.alpha, alice.ID)
			require.Empty(t, pushes, "an engine renewal pushes nothing")
			require.Len(t, changes, 1, "the renewal the move fell due at records it, once")
			blocked := changes[0]
			require.Equal(t, "price_migration_blocked", blocked.Kind)
			require.Equal(t, "price_change_target_archived", blocked.Decision)
			require.Equal(t, migration.ID, *blocked.PriceMigrationID)
			require.Equal(t, alice.PriceID, blocked.From.PriceID, "the price it stays on")
			require.Nil(t, blocked.To.PriceID)
			result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
			require.NoError(t, err)
			require.Equal(t, 1, result.Blocked)
			require.Zero(t, result.Applied, "a blocked move is not counted applied")
		})

		t.Run("an-nmi-push-records-its-result-and-a-refused-one-its-blocked-move", func(t *testing.T) {
			c := newClaimWorld(t)
			a := c.a
			target := weeklyTarget(t, c, c.price, "nmi-weekly-outcomes")
			movable := nmiScheduleMembers(t, c, 1, false)[0]
			named := nmiScheduleMembers(t, c, 1, true)[0]
			migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: c.price, ToPriceID: target, AcknowledgeShortNotice: true, ArchiveSource: ptr(false)})
			require.NoError(t, err)
			fleet := manualFleet(t, a.world)
			eventually(t, func() bool {
				wakeOperations(t, fleet)
				result, err := invoke[*billing.PriceMigration](t.Context(), a.alpha, "GetPriceMigration", migration.ID)
				return err == nil && result.Applied == 1 && result.Blocked == 1
			}, 30*time.Second, 50*time.Millisecond)

			moved := onlySubscription(t, a.alpha, movable.customer)
			changes, pushes := migrationHistory(t, a.alpha, moved.ID)
			require.Len(t, pushes, 1)
			require.Equal(t, billing.ProviderOperationSucceeded, pushes[0].Status)
			require.Len(t, changes, 1)
			require.Equal(t, "price", changes[0].Kind, "the push applied the move")
			require.Equal(t, migration.ID, *changes[0].PriceMigrationID)
			require.Equal(t, target, *changes[0].To.PriceID)

			kept := onlySubscription(t, a.alpha, named.customer)
			changes, pushes = migrationHistory(t, a.alpha, kept.ID)
			require.Len(t, pushes, 1)
			require.Equal(t, billing.ProviderOperationFailed, pushes[0].Status, "NMI moves a named plan only by a plan swap")
			require.Len(t, changes, 1)
			require.Equal(t, "price_migration_blocked", changes[0].Kind)
			require.Equal(t, "nmi_named_plan", changes[0].Decision)
			require.Equal(t, migration.ID, *changes[0].PriceMigrationID)
			require.Equal(t, c.price, *changes[0].From.PriceID)
		})

		t.Run("a-ccbill-subscriber-is-recorded-blocked-with-the-migration", func(t *testing.T) {
			a := ccbillWebhookWorld(t)
			price := ccbillMemberPrice(t, a.alpha)
			alice := customerOf(a.alice)
			now := a.clock.Now().UTC().Truncate(time.Second)
			importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, "0556677889900118826", "0812233445566718826", ccbillPaidThrough(now.Add(10*24*time.Hour))))
			sub := onlySubscription(t, a.alpha, alice)
			source, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", price)
			require.NoError(t, err)
			target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: source.ProductID, Key: "ccbill-monthly-outcomes", Currency: "USD", Kind: "fixed",
				FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
			require.NoError(t, err)
			params := billing.CreatePriceMigrationParams{FromPriceID: price, ToPriceID: target.ID, AcknowledgeShortNotice: true, ArchiveSource: ptr(false)}
			migration, err := a.alpha.Catalog().Migrate(t.Context(), params)
			require.NoError(t, err)
			require.Equal(t, 1, migration.Blocked)
			again, err := a.alpha.Catalog().Migrate(t.Context(), params)
			require.NoError(t, err)
			require.Equal(t, migration.ID, again.ID)
			changes, pushes := migrationHistory(t, a.alpha, sub.ID)
			require.Empty(t, pushes, "nothing is sent to CCBill")
			require.Len(t, changes, 1, "recorded once, with the migration")
			require.Equal(t, "price_migration_blocked", changes[0].Kind)
			require.Equal(t, "rail_requires_user_action", changes[0].Decision)
			require.Equal(t, migration.ID, *changes[0].PriceMigrationID)
			require.Equal(t, price, *changes[0].From.PriceID)
		})
	})
}
