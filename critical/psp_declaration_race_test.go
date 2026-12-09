//go:build integration

package critical_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchants"
)

// Replicas of a deployment start together, each declaring the merchant's
// PSPs and card vaults from its configuration. One registers each; every
// replica declaring the same one serves it, and one declaring another account
// under its key is refused until a later load finds the key its own. Each
// key a load moves is told, and replicas moving it back and forth hold one
// open incident.
func TestPSPDeclarationRace(t *testing.T) {
	t.Run("OR-J04-S133/replicas-declaring-one-psp-at-once-all-serve-it", replicasDeclareOnePSP)
	t.Run("OR-J04-S134/a-replica-that-lost-its-psp-key-to-another-account-is-refused-until-a-reload-finds-it-declared", replicaLosesPSPKey)
	t.Run("OR-J04-S135/replicas-declaring-one-card-vault-at-once-all-serve-it", replicasDeclareOneCustodian)
	t.Run("OR-J04-S136/each-psp-key-a-load-moves-is-told-and-loads-moving-it-back-and-forth-hold-one-open-incident", pspKeyMoves)
}

func replicasDeclareOnePSP(t *testing.T) {
	w := newWorld(t)
	psp := ccbillSandbox("999999")
	cfg := declaringCCBill(w, psp)
	id := merchants.PspID(string(psp.Rail), string(psp.Environment), psp.AccountID)
	// A row of alpha's under the id psp registers as, naming another
	// account: each registration finds no conflict to update and waits on
	// the id's unique index.
	held, release := holdInsert(t, w, "psps", "id, merchant_id, key, rail, environment, account_id",
		id, w.alpha.MerchantID().UUID(), "~held", string(psp.Rail), string(psp.Environment), "000001")
	engines := startHeld(t, w, cfg, 3, held, release)

	var registered billing.PSPID
	for i, engine := range engines {
		require.NoError(t, configurationState(t, engine), "replica %d serves the PSP one of them registered", i)
		listed := listedPSPs(t, engine)
		require.Len(t, listed, 1, "replica %d", i)
		require.Equal(t, "ccbill", listed[0].Key)
		require.False(t, listed[0].Archived, "replica %d serves it as it declares it", i)
		if i == 0 {
			registered = listed[0].ID
		}
		require.Equal(t, registered, listed[0].ID, "one PSP")
	}
}

func replicaLosesPSPKey(t *testing.T) {
	w := newWorld(t)
	declared, other := ccbillSandbox("999999"), ccbillSandbox("999998")
	id := merchants.PspID(string(other.Rail), string(other.Environment), other.AccountID)
	held, release := holdInsert(t, w, "psps", "id, merchant_id, key, rail, environment, account_id",
		id, w.alpha.MerchantID().UUID(), "~held", string(other.Rail), string(other.Environment), "000002")
	var replica *embedded.Engine
	var err error
	started := make(chan struct{})
	go func() {
		defer close(started)
		replica, err = embedded.New(t.Context(), declaringCCBill(w, other), w.deps)
	}()
	t.Cleanup(func() {
		release()
		<-started
		if replica != nil {
			require.NoError(t, replica.Close(context.Background()))
		}
	})
	together := await(func() bool { return blockedBy(t, w, held) >= 1 }, 20*time.Second, 10*time.Millisecond)
	if together {
		// Meanwhile the world's engine registers its own account under the
		// key, as its start would.
		redeclare(t, w, "alpha", func(m *billing.MerchantDeclaration) { m.PSPs = billing.PSPs{"ccbill": declared} })
	}
	release()
	<-started
	require.NoError(t, err)
	require.True(t, together, "the replica registers its account while the other does")
	require.NoError(t, configurationState(t, w.engine), "the replica that registered the key serves its account")
	require.ErrorContains(t, configurationState(t, replica), "merchants.alpha.psps/ccbill: another current PSP of this merchant holds the key",
		"another account under the key is never served")

	// The deployment settles on the replica's account: a reload once Recheck
	// has passed finds the key its own.
	redeclare(t, w, "alpha", func(m *billing.MerchantDeclaration) { m.PSPs = billing.PSPs{"ccbill": other} })
	cache := internalengine.Graph(replica).Runtime.MerchantConfig
	eventually(t, func() bool {
		cache.Expire()
		listedPSPs(t, replica)
		return configurationState(t, replica) == nil
	}, 30*time.Second, 100*time.Millisecond, "a reload of the refused replica serves its account")
	listed := listedPSPs(t, replica)
	i := slices.IndexFunc(listed, func(p billing.PSP) bool { return !p.Archived })
	require.GreaterOrEqual(t, i, 0, "the replica serves a PSP")
	require.Equal(t, "ccbill", listed[i].Key)
	require.Equal(t, billing.PSPID(id), listed[i].ID, "the replica serves its own account")
}

func replicasDeclareOneCustodian(t *testing.T) {
	w := newWorld(t)
	vault := billing.CardVaultDeclaration{Kind: "basis_theory", Environment: "test", AccountID: "00000000-0000-4000-8000-0000000000c2",
		Settings: map[string]any{"public_api_key": "public-cards"}, Secrets: map[string]string{"api_key": "private-cards"}}
	cfg := w.cfg
	cfg.Merchants = slices.Clone(w.cfg.Merchants)
	m := cfgMerchant(cfg, "alpha")
	m.CardVaults = billing.CardVaults{"cards": vault}
	setCfgMerchant(&cfg, "alpha", m)
	// A vault of alpha's under the key, naming another tenant: each
	// registration finds no conflict to update and waits on the key's
	// unique index.
	held, release := holdInsert(t, w, "card_vaults", "merchant_id, key, kind, environment, account_id",
		w.alpha.MerchantID().UUID(), "cards", string(vault.Kind), string(vault.Environment), "held")
	engines := startHeld(t, w, cfg, 3, held, release)

	for i, engine := range engines {
		require.NoError(t, configurationState(t, engine), "replica %d serves the vault one of them registered", i)
		client, err := declaredMerchant(engine, "alpha")
		require.NoError(t, err)
		listed, err := invoke[*billing.ListPage[billing.CardVault]](t.Context(), client, "ListCardVaults")
		require.NoError(t, err)
		require.Len(t, listed.Items, 1, "replica %d", i)
		require.Equal(t, "cards", listed.Items[0].Key)
		require.Equal(t, vault.AccountID, listed.Items[0].AccountID)
		require.False(t, listed.Items[0].Archived, "replica %d serves it as it declares it", i)
	}
}

func pspKeyMoves(t *testing.T) {
	first, second := ccbillSandbox("999999"), ccbillSandbox("999998")
	w := newWorld(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"ccbill": first}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	require.Empty(t, incidentsOf(t, w.alpha, incidents.ConfigPSPKeyMoved, "", ""), "a first declaration moves no key")

	// Two replicas declaring different accounts under one key: each load
	// moves the key to its own.
	var moved billing.Incident
	for n, to := range []billing.PSPConfig{second, first, second} {
		redeclare(t, w, "alpha", func(m *billing.MerchantDeclaration) { m.PSPs = billing.PSPs{"ccbill": to} })
		told := incidentsOf(t, w.alpha, incidents.ConfigPSPKeyMoved, "", "")
		require.Len(t, told, 1, "move %d is one incident", n+1)
		if n == 0 {
			moved = told[0]
		}
		require.Equal(t, moved.ID, told[0].ID, "move %d sees the open incident again", n+1)
		require.Equal(t, billing.IncidentOpen, told[0].Status)
		require.True(t, told[0].NeedsPerson)
		require.EqualValues(t, 1, told[0].Episode)
		require.Equal(t, []string{"psps/ccbill"}, incidentItems(t, w.alpha, told[0].ID), "an item per key")
		require.Equal(t, to.AccountID, told[0].Evidence["declared_account_id"], "it names the latest move")
		require.NotNil(t, told[0].Action)
		require.True(t, strings.Contains(*told[0].Action, to.AccountID), "its action names where the key went: %s", *told[0].Action)
	}
}

// ccbillSandbox is a sandbox CCBill account.
func ccbillSandbox(accnum string) billing.PSPConfig {
	return embedded.CCBillPSP{ClientAccnum: accnum, Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-ccbill-salt"}}.PSPConfig()
}

// declaringCCBill is w's configuration with alpha declaring psp as its
// ccbill PSP.
func declaringCCBill(w *world, psp billing.PSPConfig) embedded.Config {
	cfg := w.cfg
	cfg.Merchants = slices.Clone(w.cfg.Merchants)
	m := cfgMerchant(cfg, "alpha")
	m.PSPs = billing.PSPs{"ccbill": psp}
	setCfgMerchant(&cfg, "alpha", m)
	return cfg
}

// holdInsert inserts a row into the world's table, uncommitted, as a
// replica's registration still in flight: an insert meeting it on a unique
// index waits there until release, then goes on at once.
func holdInsert(t *testing.T, w *world, table, columns string, values ...any) (holder int32, release func()) {
	t.Helper()
	tx, err := w.pool.Begin(t.Context())
	require.NoError(t, err)
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
	t.Cleanup(release)
	params := make([]string, len(values))
	for i := range values {
		params[i] = "$" + strconv.Itoa(i+1)
	}
	_, err = tx.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, table}.Sanitize()+" ("+columns+") VALUES ("+strings.Join(params, ", ")+")", values...)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&holder))
	return holder, release
}

// startHeld starts n engines on cfg at once, as a deployment's replicas
// start, waits until each waits on holder's row, and releases them together.
// Each is closed at the end.
func startHeld(t *testing.T, w *world, cfg embedded.Config, n int, holder int32, release func()) []*embedded.Engine {
	t.Helper()
	engines, errs := make([]*embedded.Engine, n), make([]error, n)
	var started sync.WaitGroup
	for i := range engines {
		started.Go(func() { engines[i], errs[i] = embedded.New(t.Context(), cfg, w.deps) })
	}
	t.Cleanup(func() {
		release()
		started.Wait()
		for _, engine := range engines {
			if engine != nil {
				require.NoError(t, engine.Close(context.Background()))
			}
		}
	})
	together := await(func() bool { return blockedBy(t, w, holder) >= n }, 20*time.Second, 10*time.Millisecond)
	release()
	started.Wait()
	for i, err := range errs {
		require.NoError(t, err, "replica %d starts", i)
	}
	require.True(t, together, "every replica registers at once")
	return engines
}

// listedPSPs is every PSP of alpha's the engine lists.
func listedPSPs(t *testing.T, engine *embedded.Engine) []billing.PSP {
	t.Helper()
	client, err := declaredMerchant(engine, "alpha")
	require.NoError(t, err)
	page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), client, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	return page.Items
}
