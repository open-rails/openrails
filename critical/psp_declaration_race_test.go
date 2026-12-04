//go:build integration

package critical_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchants"
)

// Replicas of a deployment start together, each declaring the merchant's
// PSPs from its configuration. One registers a PSP; every replica declaring
// the same one serves it, and one declaring another account under its key is
// refused until a later load finds the key its own.
func TestPSPDeclarationRace(t *testing.T) {
	t.Run("OR-J04-S133/replicas-declaring-one-psp-at-once-all-serve-it", replicasDeclareOnePSP)
	t.Run("OR-J04-S134/a-replica-that-lost-its-psp-key-to-another-account-is-refused-until-a-reload-finds-it-declared", replicaLosesPSPKey)
}

func replicasDeclareOnePSP(t *testing.T) {
	w := newWorld(t)
	psp := ccbillSandbox("0000")
	cfg := declaringCCBill(w, psp)
	held, release := holdPSPID(t, w, psp)
	engines, errs := make([]*openrails.Engine, 3), make([]error, 3)
	var started sync.WaitGroup
	for i := range engines {
		started.Go(func() { engines[i], errs[i] = openrails.New(t.Context(), cfg, w.deps) })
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
	together := await(func() bool { return blockedBy(t, w, held) >= len(engines) }, 20*time.Second, 10*time.Millisecond)
	release()
	started.Wait()
	for i, err := range errs {
		require.NoError(t, err, "replica %d starts", i)
	}
	require.True(t, together, "every replica registers the PSP at once")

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
	declared, other := ccbillSandbox("0000"), ccbillSandbox("0001")
	held, release := holdPSPID(t, w, other)
	var replica *openrails.Engine
	var err error
	started := make(chan struct{})
	go func() {
		defer close(started)
		replica, err = openrails.New(t.Context(), declaringCCBill(w, other), w.deps)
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
	cache := embedded.Graph(replica).Runtime.MerchantConfig
	eventually(t, func() bool {
		cache.Expire()
		listedPSPs(t, replica)
		return configurationState(t, replica) == nil
	}, 30*time.Second, 100*time.Millisecond, "a reload of the refused replica serves its account")
	listed := listedPSPs(t, replica)
	i := slices.IndexFunc(listed, func(p billing.PSP) bool { return !p.Archived })
	require.GreaterOrEqual(t, i, 0, "the replica serves a PSP")
	require.Equal(t, "ccbill", listed[i].Key)
	require.Equal(t, billing.PSPID(merchants.PspID(string(other.Rail), string(other.Environment), other.AccountID)), listed[i].ID, "the replica serves its own account")
}

// ccbillSandbox is a sandbox CCBill account of one client account.
func ccbillSandbox(subaccount string) billing.PSPConfig {
	return openrails.CCBillPSP{ClientAccnum: "999999", ClientSubacc: subaccount, Environment: billing.EnvironmentSandbox, Salt: "critical-ccbill-salt"}.PSPConfig()
}

// declaringCCBill is w's configuration with alpha declaring psp as its
// ccbill PSP.
func declaringCCBill(w *world, psp billing.PSPConfig) openrails.Config {
	cfg := w.cfg
	cfg.Merchants = slices.Clone(w.cfg.Merchants)
	m := cfgMerchant(cfg, "alpha")
	m.PSPs = billing.PSPs{"ccbill": psp}
	setCfgMerchant(&cfg, "alpha", m)
	return cfg
}

// holdPSPID holds, uncommitted, a row of alpha's under the id psp registers
// as, naming another account: a registration of psp finds no conflict to
// update and waits on that id's unique index, as on a replica's registration
// still in flight. Released, the waiters go on at once.
func holdPSPID(t *testing.T, w *world, psp billing.PSPConfig) (holder int32, release func()) {
	t.Helper()
	tx, err := w.pool.Begin(t.Context())
	require.NoError(t, err)
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
	t.Cleanup(release)
	id := merchants.PspID(string(psp.Rail), string(psp.Environment), psp.AccountID)
	_, err = tx.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "psps"}.Sanitize()+" (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, '~held', $3, $4, 'held')",
		id, w.alpha.MerchantID().UUID(), string(psp.Rail), string(psp.Environment))
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&holder))
	return holder, release
}

// listedPSPs is every PSP of alpha's the engine lists.
func listedPSPs(t *testing.T, engine *openrails.Engine) []billing.PSP {
	t.Helper()
	client, err := declaredMerchant(engine, "alpha")
	require.NoError(t, err)
	page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), client, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	return page.Items
}
