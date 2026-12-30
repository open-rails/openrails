//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchants"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

func hostProvision(t *testing.T, w *standaloneWorld, slug string) billing.ProvisionMerchantResult {
	t.Helper()
	var m billing.ProvisionMerchantResult
	w.command(t, map[string]any{"Op": "host-provision", "Body": billing.ProvisionMerchantParams{Slug: slug}}, &m)
	return m
}

func TestMerchantHost(t *testing.T) {
	t.Run("OR-J32-S01/provision-find-list-rename-retains-identity", func(t *testing.T) {
		w := newStandaloneWorld(t)
		m := hostProvision(t, w, "host-shop")
		require.True(t, m.Created)
		require.Equal(t, m.MerchantID.String(), m.GroupID)
		require.NotNil(t, m.PairedMerchantID, "provisioning a live merchant auto-pairs a test book")
		replay := hostProvision(t, w, "host-shop")
		require.False(t, replay.Created)
		require.Equal(t, m.MerchantID, replay.MerchantID)
		require.Equal(t, m.PairedMerchantID, replay.PairedMerchantID)
		var entry billing.Merchant
		w.command(t, map[string]any{"Op": "host-get", "Merchant": m.MerchantID}, &entry)
		require.Equal(t, "host-shop", entry.Slug)
		require.Equal(t, billing.MerchantActive, entry.Status)
		var members []billing.UserMerchant
		var assigned bool
		w.command(t, map[string]any{"Op": "host-membership", "Merchant": m.MerchantID, "ID": w.AliceID}, &assigned)
		w.command(t, map[string]any{"Op": "host-memberships", "ID": w.AliceID}, &members)
		require.Len(t, members, 1)
		require.Equal(t, m.MerchantID, members[0].ID)
		w.command(t, map[string]any{"Op": "host-memberships", "ID": w.BobID}, &members)
		require.Empty(t, members)
		var renamed billing.MerchantName
		w.command(t, map[string]any{"Op": "host-rename", "Merchant": m.MerchantID, "Body": billing.RenameMerchantParams{Name: "host-renamed"}}, &renamed)
		require.Equal(t, m.MerchantID, renamed.ID)
		var found billing.MerchantName
		w.command(t, map[string]any{"Op": "host-find", "ID": "host-renamed"}, &found)
		require.Equal(t, m.MerchantID, found.ID)
		require.Equal(t, "host-renamed", found.Name)
		var page billing.ListPage[billing.Merchant]
		w.command(t, map[string]any{"Op": "host-list", "Body": billing.MerchantListParams{Query: "host-renamed"}}, &page)
		require.Len(t, page.Items, 2)
		listedByID := map[billing.MerchantID]billing.Merchant{}
		for _, item := range page.Items {
			listedByID[item.ID] = item
		}
		require.Contains(t, listedByID, m.MerchantID)
		require.Contains(t, listedByID, *m.PairedMerchantID)
		require.Equal(t, "host-renamed", listedByID[*m.PairedMerchantID].Slug)
	})
	t.Run("OR-J32-S02/concurrent-name-claim-has-one-winner-and-renames-again-at-once", func(t *testing.T) {
		w := newStandaloneWorld(t)
		first := hostProvision(t, w, "first-shop")
		second := hostProvision(t, w, "second-shop")
		var results []struct {
			Result *billing.MerchantName
			Error  string
		}
		w.command(t, map[string]any{"Op": "host-concurrent-renames", "Body": []any{map[string]any{"Merchant": first.MerchantID, "Name": "single-owner"}, map[string]any{"Merchant": second.MerchantID, "Name": "single-owner"}}}, &results)
		require.Len(t, results, 2)
		successes := 0
		var winner billing.MerchantID
		for _, result := range results {
			if result.Error == "" {
				successes++
				require.NotNil(t, result.Result)
				winner = result.Result.ID
			} else {
				require.Contains(t, result.Error, "taken")
			}
		}
		require.Equal(t, 1, successes)
		var found billing.MerchantName
		w.command(t, map[string]any{"Op": "host-find", "ID": "single-owner"}, &found)
		require.Equal(t, winner, found.ID)
		var assigned bool
		w.command(t, map[string]any{"Op": "host-membership", "Merchant": winner, "ID": w.AliceID}, &assigned)
		var again billing.MerchantName
		w.command(t, map[string]any{"Op": "host-rename", "Merchant": winner, "Account": w.AliceID, "Body": billing.RenameMerchantParams{Name: "renamed-again"}}, &again)
		require.Equal(t, winner, again.ID, "no interval holds a second rename")
		w.command(t, map[string]any{"Op": "host-find", "ID": "renamed-again"}, &found)
		require.Equal(t, winner, found.ID)
	})
	t.Run("OR-J32-S03/used-merchant-deletion-refused-and-deletion-closes-authority", func(t *testing.T) {
		w := newStandaloneWorld(t)
		alpha := w.Merchants["alpha"]
		beta := w.Merchants["beta"]
		price := hostProduct(t, w.alpha, "retained-catalog")
		var deletion billing.UnusedMerchantDeletion
		w.command(t, map[string]any{"Op": "host-delete-unused", "Merchant": alpha.ID, "ID": alpha.ID.String()}, &deletion)
		require.False(t, deletion.Deleted)
		require.Equal(t, billing.UnusedMerchantRefusedUsed, deletion.Refusal)
		before, err := invoke[*billing.Price](t.Context(), w.alpha, "GetPrice", price.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), before.UnitAmount)
		w.command(t, map[string]any{"Op": "host-delete-unused", "Merchant": beta.ID, "ID": alpha.ID.String()}, &deletion)
		require.Equal(t, billing.UnusedMerchantRefusedGroupMismatch, deletion.Refusal)
		var deleted billing.Merchant
		w.command(t, map[string]any{"Op": "host-delete", "Merchant": alpha.ID}, &deleted)
		require.Equal(t, billing.MerchantDeleted, deleted.Status)
		for _, token := range []string{alpha.Key, alpha.CustomerToken} {
			status, raw := w.request(t, "GET", "/v1/me/config", token, nil)
			require.Contains(t, []int{401, 403, 404}, status, string(raw))
		}
		status, raw := w.request(t, "GET", "/v1/me/config", beta.CustomerToken, nil)
		require.Equal(t, 200, status, string(raw))
		var page billing.ListPage[billing.Merchant]
		w.command(t, map[string]any{"Op": "host-list", "Body": billing.MerchantListParams{}}, &page)
		for _, item := range page.Items {
			require.NotEqual(t, alpha.ID, item.ID)
		}
		var restored billing.Merchant
		w.command(t, map[string]any{"Op": "host-restore", "Merchant": alpha.ID}, &restored)
		require.Equal(t, billing.MerchantActive, restored.Status)
		after, err := invoke[*billing.Price](t.Context(), w.alpha, "GetPrice", price.ID)
		require.NoError(t, err)
		require.Equal(t, before.ID, after.ID)
		require.Equal(t, before.UnitAmount, after.UnitAmount)
	})
	t.Run("OR-J32-S09/a-merchant-still-billing-its-customers-is-not-deleted", func(t *testing.T) {
		a, _, sub := purchasedMembership(t, 7*24)
		directory := internalengine.Graph(a.engine).Runtime.Merchants
		id := a.alpha.MerchantID()
		// Deleted, every route would refuse it and its customers could no
		// longer cancel: a live subscription refuses the deletion.
		_, err := directory.SoftDelete(t.Context(), id)
		require.ErrorIs(t, err, billing.ErrConflict)
		require.ErrorContains(t, err, "live subscriptions")
		status, raw := a.request(t, http.MethodGet, "/v1/me/subscriptions", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, "its customer still reaches it: %s", raw)
		// Canceled, its customer still holds the access they paid for: the
		// deletion waits for it.
		_, err = a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "merchant winding down"})
		require.NoError(t, err)
		_, err = directory.SoftDelete(t.Context(), id)
		require.ErrorIs(t, err, billing.ErrConflict)
		require.ErrorContains(t, err, "paid access still running")
		// Its access ended, it deletes.
		access, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}})
		require.NoError(t, err)
		for _, w := range access.Items {
			if w.Status == "active" {
				{
					_, err := a.alpha.Entitlements().Revoke(t.Context(), w.ID, billing.RevokeEntitlementGrantParams{Reason: "merchant winding down"})
					require.NoError(t, err)
				}
			}
		}
		deleted, err := directory.SoftDelete(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, billing.MerchantDeleted, deleted.Status)
		status, raw = a.request(t, http.MethodGet, "/v1/me/subscriptions", a.aliceToken, nil)
		require.Contains(t, []int{401, 403, 404}, status, string(raw))
	})
	t.Run("OR-J32-S04/unused-deletion-retry-preserves-reclaimed-name-owner", func(t *testing.T) {
		w := newStandaloneWorld(t)
		old := hostProvision(t, w, "unused-shop")
		var key iam.APIKeyCreated
		w.command(t, map[string]any{"Op": "host-key", "Merchant": old.MerchantID}, &key)
		var deletion billing.UnusedMerchantDeletion
		w.command(t, map[string]any{"Op": "host-delete-unused", "Merchant": old.MerchantID, "ID": old.GroupID}, &deletion)
		require.True(t, deletion.Deleted)
		require.NotEmpty(t, w.hostResult(t, map[string]any{"Op": "host-restore", "Merchant": old.MerchantID}, nil))
		fresh := hostProvision(t, w, "unused-shop")
		require.True(t, fresh.Created)
		require.NotEqual(t, old.MerchantID, fresh.MerchantID)
		var freshKey iam.APIKeyCreated
		w.command(t, map[string]any{"Op": "host-key", "Merchant": fresh.MerchantID}, &freshKey)
		for range 2 {
			var completed int
			w.command(t, map[string]any{"Op": "host-complete-group-deletions"}, &completed)
			require.Zero(t, completed)
		}
		status, raw := w.request(t, "GET", "/v1/customers", key.Secret, nil)
		require.Contains(t, []int{401, 403}, status, string(raw))
		status, raw = w.request(t, "GET", "/v1/customers", freshKey.Secret, nil)
		require.Equal(t, 200, status, string(raw))
		var found billing.MerchantName
		w.command(t, map[string]any{"Op": "host-find", "ID": "unused-shop"}, &found)
		require.Equal(t, fresh.MerchantID, found.ID)
		w.command(t, map[string]any{"Op": "host-delete-unused", "Merchant": old.MerchantID, "ID": old.GroupID}, &deletion)
		require.False(t, deletion.Deleted)
		require.Equal(t, billing.UnusedMerchantRefusedNotLive, deletion.Refusal)
	})
	t.Run("OR-J32-S12/only-an-owner-renames-a-merchant", func(t *testing.T) {
		w := newStandaloneWorld(t)
		m := hostProvision(t, w, "owned-shop")
		var assigned bool
		w.command(t, map[string]any{"Op": "host-membership", "Merchant": m.MerchantID, "ID": w.AliceID}, &assigned)
		refused := w.commandError(t, map[string]any{"Op": "host-rename", "Merchant": m.MerchantID, "Account": w.BobID, "Body": billing.RenameMerchantParams{Name: "taken-over"}})
		require.Contains(t, refused, "only an owner", "a user on no team of the merchant renames nothing")
		var found billing.MerchantName
		w.command(t, map[string]any{"Op": "host-find", "ID": "owned-shop"}, &found)
		require.Equal(t, m.MerchantID, found.ID, "the refused rename leaves the name in place")
		var renamed billing.MerchantName
		w.command(t, map[string]any{"Op": "host-rename", "Merchant": m.MerchantID, "Account": w.AliceID, "Body": billing.RenameMerchantParams{Name: "owner-renamed"}}, &renamed)
		require.Equal(t, "owner-renamed", renamed.Name, "its owner renames it")
	})
	t.Run("OR-J32-S29/test-book-only-owner-cannot-rename-paired-live-merchant", func(t *testing.T) {
		w := newStandaloneWorld(t)
		m := hostProvision(t, w, "paired-shop")
		require.NotNil(t, m.PairedMerchantID, "provisioning a live merchant auto-pairs a test book")
		var assigned bool
		w.command(t, map[string]any{"Op": "host-membership", "Merchant": m.MerchantID, "ID": w.AliceID}, &assigned)
		w.command(t, map[string]any{"Op": "host-membership", "Merchant": *m.PairedMerchantID, "ID": w.BobID}, &assigned)

		refused := w.commandError(t, map[string]any{"Op": "host-rename", "Merchant": *m.PairedMerchantID, "Account": w.BobID, "Body": billing.RenameMerchantParams{Name: "hijacked"}})
		require.Contains(t, refused, billing.ErrDenied.Error(), "owning only the paired test book is denied")
		require.Contains(t, refused, "only an owner")

		var liveBook, testBook billing.Merchant
		w.command(t, map[string]any{"Op": "host-get", "Merchant": m.MerchantID}, &liveBook)
		w.command(t, map[string]any{"Op": "host-get", "Merchant": *m.PairedMerchantID}, &testBook)
		require.Equal(t, "paired-shop", liveBook.Slug, "the refused test-book rename leaves the live slug unchanged")
		require.Equal(t, "paired-shop", testBook.Slug, "the refused test-book rename leaves the test slug unchanged")

		w.command(t, map[string]any{"Op": "host-membership", "Merchant": *m.PairedMerchantID, "ID": w.AliceID}, &assigned)
		var renamed billing.MerchantName
		w.command(t, map[string]any{"Op": "host-rename", "Merchant": *m.PairedMerchantID, "Account": w.AliceID, "Body": billing.RenameMerchantParams{Name: "renamed-via-test"}}, &renamed)
		require.Equal(t, *m.PairedMerchantID, renamed.ID)
		require.Equal(t, "renamed-via-test", renamed.Name)

		w.command(t, map[string]any{"Op": "host-get", "Merchant": m.MerchantID}, &liveBook)
		w.command(t, map[string]any{"Op": "host-get", "Merchant": *m.PairedMerchantID}, &testBook)
		require.Equal(t, "renamed-via-test", liveBook.Slug, "owning both books renames the live book")
		require.Equal(t, "renamed-via-test", testBook.Slug, "owning both books renames the test book")
	})
	t.Run("OR-J32-S13/the-manifest-never-configures-a-merchant-a-user-claimed-under-a-declared-name", func(t *testing.T) {
		w := newWorld(t)
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
		})
		keys := staffKeys(t)
		run := func(args ...string) string {
			t.Helper()
			out, err := staffCLI(t, w, keys, nil, args...).CombinedOutput()
			require.NoError(t, err, "%v: %s", args, out)
			return string(out)
		}
		users := filepath.Join(t.TempDir(), "users.yaml")
		require.NoError(t, os.WriteFile(users, []byte(`users:
  - email: claimer@critical.invalid
    username: claimer
    email_verified: true
    password: { plaintext: "Seeded-member-7", enforce: true }
`), 0o600))
		run("push-auth-bootstrap", "--file", users)
		var claimer string
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id::text FROM "+pgx.Identifier{w.schema + "_auth", "users"}.Sanitize()+" WHERE email = 'claimer@critical.invalid'").Scan(&claimer))
		run("merchants", "create", "claimed-shop", "--owner-user-id", claimer)
		run("merchants", "create", "operator-shop")

		manifest := filepath.Join(t.TempDir(), "merchant.yaml")
		require.NoError(t, os.WriteFile(manifest, []byte("version: 1\nmerchants:\n  claimed-shop:\n    display_name: Declared Shop\n  operator-shop:\n    display_name: Operator Shop\n  fresh-shop:\n    display_name: Fresh Shop\n"), 0o600))
		cmd := staffCLI(t, w, keys, nil, "run-worker", "--merchant-manifest", manifest)
		log := &lockedBuffer{}
		cmd.Stdout, cmd.Stderr = log, log
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		eventually(t, func() bool { return strings.Contains(log.String(), "merchant startup: manifest applied") }, 90*time.Second, 200*time.Millisecond, "the boot applies its manifest: %s", log)
		require.Contains(t, log.String(), "the manifest did not create", "the boot reports the name it would not bind: %s", log)
		holds(t, func() bool { return !strings.Contains(log.String(), "retrying in the background") }, 5*time.Second, 200*time.Millisecond, "a name another's merchant holds is not retried: %s", log)

		bound := map[string]bool{}
		rows, err := w.pool.Query(t.Context(), "SELECT slug, manifest_bound_at IS NOT NULL FROM "+pgx.Identifier{w.schema, "merchants"}.Sanitize()+" WHERE environment = 'live'")
		require.NoError(t, err)
		for rows.Next() {
			var slug string
			var ok bool
			require.NoError(t, rows.Scan(&slug, &ok))
			bound[slug] = ok
		}
		require.NoError(t, rows.Err())
		require.False(t, bound["claimed-shop"], "the merchant a user claimed never receives the manifest's configuration")
		require.True(t, bound["operator-shop"], "an operator's merchant without a user owner is bound")
		require.True(t, bound["fresh-shop"], "a merchant the manifest creates is bound")
	})
	t.Run("OR-J32-S16/a-one-off-command-never-applies-the-manifest-to-a-merchant-a-user-claimed", func(t *testing.T) {
		w := newWorld(t)
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
		})
		keys := staffKeys(t)
		users := filepath.Join(t.TempDir(), "users.yaml")
		require.NoError(t, os.WriteFile(users, []byte(`users:
  - email: claimer@critical.invalid
    username: claimer
    email_verified: true
    password: { plaintext: "Seeded-member-7", enforce: true }
`), 0o600))
		out, err := staffCLI(t, w, keys, nil, "push-auth-bootstrap", "--file", users).CombinedOutput()
		require.NoError(t, err, "%s", out)
		var claimer string
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id::text FROM "+pgx.Identifier{w.schema + "_auth", "users"}.Sanitize()+" WHERE email = 'claimer@critical.invalid'").Scan(&claimer))
		out, err = staffCLI(t, w, keys, nil, "merchants", "create", "claimed-shop", "--owner-user-id", claimer).CombinedOutput()
		require.NoError(t, err, "%s", out)

		dir := t.TempDir()
		manifest := filepath.Join(dir, "merchant.yaml")
		require.NoError(t, os.WriteFile(manifest, []byte("version: 1\nmerchants:\n  claimed-shop:\n    display_name: Declared Shop\n"), 0o600))
		catalogFile := filepath.Join(dir, "catalog.yaml")
		require.NoError(t, os.WriteFile(catalogFile, []byte(`schema_version: 1
products:
  claimed-course:
    display_name: Claimed course
    entitlements: ["course:claimed"]
    prices:
      purchase:
        kind: fixed
        fixed:
          amount: 4.99 USD
          access_duration: forever
`), 0o600))
		out, err = staffCLI(t, w, keys, nil, "catalog", "apply", catalogFile, "--merchant", "claimed-shop", "--merchant-manifest", manifest).CombinedOutput()
		require.Error(t, err, "a one-off reads no manifest entry into a merchant a user claimed: %s", out)
		require.Contains(t, string(out), "the manifest has not bound this merchant", "%s", out)
		var products int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "products"}.Sanitize()+" p JOIN "+pgx.Identifier{w.schema, "merchants"}.Sanitize()+" m ON m.id = p.merchant_id WHERE m.slug = 'claimed-shop'").Scan(&products))
		require.Zero(t, products, "nothing ran under the manifest's configuration")
	})
	t.Run("OR-J32-S18/a-manifest-apply-converges-an-existing-merchants-trusted-application-added-changed-and-removed", func(t *testing.T) {
		w := newWorld(t)
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
		})
		keys := staffKeys(t)
		manifest := filepath.Join(t.TempDir(), "merchant.yaml")
		const merchant = "version: 1\nmerchants:\n  trusted-shop:\n    display_name: Trusted Shop\n"
		applications := pgx.Identifier{w.schema + "_auth", "remote_applications"}.Sanitize()
		bootManifest(t, w, keys, manifest, merchant)
		group := merchantGroup(t, w, "trusted-shop")
		var count int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+applications+" WHERE permission_group_id = $1::uuid", group).Scan(&count))
		require.Zero(t, count, "the first boot declares no trusted application")

		const issuer = "https://trusted-shop.critical.invalid"
		for _, kid := range []string{"first", "rotated"} {
			x := manifestJWKX(t)
			bootManifest(t, w, keys, manifest, merchant+manifestApplication("remote_application", issuer, kid, x))
			var app iam.RemoteApplication
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT permission_group_id::text, enabled, public_keys FROM "+applications+" WHERE issuer = $1", issuer).Scan(&app.GroupID, &app.Enabled, &app.PublicKeys), "the later boot registers the declared application")
			require.Equal(t, group, app.GroupID, "the issuer belongs to the existing merchant's group")
			require.True(t, app.Enabled, "the declared issuer is enabled")
			require.Len(t, app.PublicKeys, 1)
			require.NotNil(t, app.PublicKeys[0].JWK)
			require.Equal(t, kid, app.PublicKeys[0].JWK.Kid)
			require.Equal(t, x, app.PublicKeys[0].JWK.X, "a later declaration replaces its verification key")
		}
		bootManifest(t, w, keys, manifest, merchant)
		require.False(t, issuerEnabled(t, w, issuer, group), "removing remote_application disables the previously declared issuer")
	})
	t.Run("OR-J32-S19/an-issuer-the-manifest-cannot-declare-is-refused-alone-and-the-merchants-declaration-serves", func(t *testing.T) {
		w := newWorld(t)
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
		})
		keys := staffKeys(t)
		out, err := staffCLI(t, w, keys, nil, "billing", "prepare-target", "--merchant", uuid.NewString(), "--slug", "unbound-shop", "--unbound-merchants").CombinedOutput()
		require.NoError(t, err, "%s", out)
		manifest := filepath.Join(t.TempDir(), "merchant.yaml")
		const issuer = "https://first-shop.critical.invalid"
		application := manifestApplication("remote_application", issuer, "first", manifestJWKX(t))
		first := "version: 1\nmerchants:\n  first-shop:\n    display_name: First Shop\n" + application
		bootManifest(t, w, keys, manifest, first+"  second-shop:\n    display_name: Second Shop\n")
		group := merchantGroup(t, w, "first-shop")
		require.True(t, issuerEnabled(t, w, issuer, group))

		// second-shop declares first-shop's issuer; unbound-shop has no permission group.
		log := bootManifest(t, w, keys, manifest, first+"  second-shop:\n    display_name: Second Shop Renamed\n"+application+"  unbound-shop:\n    display_name: Unbound Shop\n")
		refused := map[string]bool{}
		for _, record := range bootLogged(log, "openrails: not served; everything else serves") {
			subject, _ := record["subject"].(string)
			refused[subject] = true
		}
		require.True(t, refused["merchants.second-shop.remote_application"], "the issuer it cannot declare is refused under its own name: %s", log)
		require.False(t, refused["merchants.second-shop"], "the merchant whose issuer is refused is provisioned: %s", log)
		require.False(t, refused["merchants.unbound-shop"], "a merchant without a permission group is provisioned: %s", log)
		require.False(t, refused["merchants.unbound-shop.remote_application"], "a merchant without a permission group and without an application has nothing to refuse: %s", log)
		ensured := map[string]bool{}
		for _, record := range bootLogged(log, "merchant bootstrap: merchant ensured") {
			slug, _ := record["merchant"].(string)
			ensured[slug] = true
		}
		require.True(t, ensured["second-shop"], "its declaration is in place: %s", log)
		require.True(t, ensured["unbound-shop"], "its declaration is in place: %s", log)
		require.NotContains(t, log, "retrying in the background", "nothing is unprovisioned")
		require.True(t, issuerEnabled(t, w, issuer, group), "the issuer stays with the merchant that declared it")
	})
	t.Run("OR-J32-S20/a-misspelled-remote-application-leaves-the-declared-issuer-enabled", func(t *testing.T) {
		w := newWorld(t)
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
		})
		keys := staffKeys(t)
		manifest := filepath.Join(t.TempDir(), "merchant.yaml")
		const merchant = "version: 1\nmerchants:\n  trusted-shop:\n    display_name: Trusted Shop\n"
		const issuer = "https://trusted-shop.critical.invalid"
		x := manifestJWKX(t)
		bootManifest(t, w, keys, manifest, merchant+manifestApplication("remote_application", issuer, "first", x))
		group := merchantGroup(t, w, "trusted-shop")
		require.True(t, issuerEnabled(t, w, issuer, group))
		for _, key := range []string{"remote_aplication", "remote_app", "remote_application"} {
			application := manifestApplication(key, issuer, "first", x)
			if key == "remote_application" {
				application += "      jwks_url: " + issuer + "/jwks\n"
			}
			log := bootManifest(t, w, keys, manifest, merchant+application)
			require.True(t, issuerEnabled(t, w, issuer, group), "%s: an entry that may mean an application it does not declare leaves the issuer enabled", key)
			subjects := []string{}
			for _, record := range bootLogged(log, "openrails: not served; everything else serves") {
				subject, _ := record["subject"].(string)
				subjects = append(subjects, subject)
			}
			require.Contains(t, subjects, "merchants.trusted-shop.remote_application", "%s: the boot reports the application it left as it is: %s", key, log)
		}
	})
	t.Run("OR-J32-S10/a-renamed-merchant-answers-only-at-its-new-name", func(t *testing.T) {
		w := newStandaloneWorld(t)
		m := hostProvision(t, w, "first-name")
		var renamed billing.MerchantName
		w.command(t, map[string]any{"Op": "host-rename", "Merchant": m.MerchantID, "Body": billing.RenameMerchantParams{Name: "second-name"}}, &renamed)
		require.Equal(t, "second-name", renamed.Name)
		var found billing.MerchantName
		w.command(t, map[string]any{"Op": "host-find", "ID": "second-name"}, &found)
		require.Equal(t, m.MerchantID, found.ID)
		require.Contains(t, w.hostResult(t, map[string]any{"Op": "host-find", "ID": "first-name"}, nil), "unresolved", "the former name resolves nothing")
		claimed := hostProvision(t, w, "first-name")
		require.True(t, claimed.Created, "the former name is free to claim")
		require.NotEqual(t, m.MerchantID, claimed.MerchantID)
		w.command(t, map[string]any{"Op": "host-find", "ID": "second-name"}, &found)
		require.Equal(t, m.MerchantID, found.ID, "the renamed merchant keeps its new name")
	})
	t.Run("OR-J32-S14/a-users-concurrent-claims-create-no-more-merchants-than-the-free-allowance", func(t *testing.T) {
		w := newStandaloneWorld(t, func(s map[string]any) { s["MerchantCreation"], s["FreeAllowance"] = true, 1 })
		var owner string
		w.command(t, map[string]any{"Op": "host-user", "ID": "racer@critical.invalid", "Account": "verified"}, &owner)
		var claims []billing.ProvisionMerchantParams
		for i := range 6 {
			claims = append(claims, billing.ProvisionMerchantParams{Slug: fmt.Sprintf("racer-shop-%d", i), OwnerUserID: owner})
		}
		var results []struct {
			Result *billing.ProvisionMerchantResult
			Error  string
		}
		w.command(t, map[string]any{"Op": "host-concurrent-provisions", "Body": claims}, &results)
		created := 0
		for _, result := range results {
			if result.Error == "" {
				require.True(t, result.Result.Created)
				created++
				continue
			}
			require.Regexp(t, "payment method|in progress", result.Error, "a claim past the allowance, or beside one of the user's running, is refused")
		}
		require.Equal(t, 1, created, "claims sent at once never exceed the allowance")
		var members []billing.UserMerchant
		w.command(t, map[string]any{"Op": "host-memberships", "ID": owner}, &members)
		require.Len(t, members, 2, "the user owns one merchant (its paired live and test books)")
		require.Equal(t, members[0].Slug, members[1].Slug)
		require.NotNil(t, members[0].PairedMerchantID)
		require.Equal(t, members[1].ID, *members[0].PairedMerchantID)
	})
	t.Run("OR-J32-S26/the-original-claim-finishes-naming-both-books-after-a-test-book-write-fails", func(t *testing.T) {
		t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
		t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
		vault := vaulttest.New(t)
		proxy := &world{}
		proxy.deps.Vault = vault.Client()
		gate := gateVault(t, proxy)
		w := newStandaloneWorld(t, func(s map[string]any) {
			s["VaultAddr"], s["VaultToken"], s["VaultMount"] = proxy.deps.Vault.Address(), vault.Token, vault.Mount
			s["MerchantCreation"], s["FreeAllowance"] = true, 1
		})
		var owner, other string
		w.command(t, map[string]any{"Op": "host-user", "ID": "claimant@critical.invalid", "Account": "verified"}, &owner)
		w.command(t, map[string]any{"Op": "host-user", "ID": "other-claimant@critical.invalid", "Account": "verified"}, &other)

		var livePath atomic.Pointer[string]
		gate.intercept(func(out http.ResponseWriter, r *http.Request, _ http.Handler) bool {
			if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/merchant") {
				return false
			}
			path := r.URL.Path
			livePath.CompareAndSwap(nil, &path)
			if path == *livePath.Load() {
				return false
			}
			http.Error(out, "test book write unavailable", http.StatusBadRequest)
			return true
		})

		claim := billing.ProvisionMerchantParams{Slug: "resume-shop", OwnerUserID: owner, DisplayName: "Resume Shop"}
		cmd := map[string]any{"Op": "host-provision", "Body": claim}
		require.Contains(t, w.commandError(t, cmd), "test display name")
		gate.intercept(nil)

		var live, test billing.MerchantName
		w.command(t, map[string]any{"Op": "host-find", "ID": claim.Slug}, &live)
		w.command(t, map[string]any{"Op": "host-find", "ID": claim.Slug + ":test"}, &test)
		getBook := func(id billing.MerchantID) billing.Merchant {
			t.Helper()
			var book billing.Merchant
			w.command(t, map[string]any{"Op": "host-get", "Merchant": id}, &book)
			return book
		}
		require.Equal(t, &test.ID, getBook(live.ID).PairedMerchantID)
		require.Equal(t, &claim.DisplayName, getBook(live.ID).DisplayName)
		require.Nil(t, getBook(test.ID).DisplayName)

		var result billing.ProvisionMerchantResult
		changed := claim
		changed.DisplayName = "Different Name"
		w.command(t, map[string]any{"Op": "host-provision", "Body": changed}, &result)
		changed.OwnerUserID = other
		changed.DisplayName = claim.DisplayName
		w.command(t, map[string]any{"Op": "host-provision", "Body": changed}, &result)
		require.Equal(t, &claim.DisplayName, getBook(live.ID).DisplayName)
		require.Nil(t, getBook(test.ID).DisplayName)

		w.command(t, cmd, &result)
		require.False(t, result.Created)
		require.Equal(t, live.ID, result.MerchantID)
		require.Equal(t, &test.ID, result.PairedMerchantID)
		require.Equal(t, &claim.DisplayName, getBook(live.ID).DisplayName)
		require.Equal(t, &claim.DisplayName, getBook(test.ID).DisplayName)
		docPath := "openrails/merchants/" + test.ID.String() + "/merchant"
		var doc struct {
			DisplayName string `json:"display_name"`
		}
		revision := vault.Get(t, docPath, &doc)
		require.Equal(t, claim.DisplayName, doc.DisplayName)
		w.command(t, cmd, &result)
		require.Equal(t, revision, vault.Get(t, docPath, &doc))
	})
	t.Run("OR-J32-S27/a-file-backed-name-claim-creates-neither-book", func(t *testing.T) {
		w := newStandaloneWorld(t)
		claim := billing.ProvisionMerchantParams{Slug: "file-backed-claim", OwnerUserID: w.AliceID, DisplayName: "File-backed Claim"}
		w.commandError(t, map[string]any{"Op": "host-provision", "Body": claim})
		w.commandError(t, map[string]any{"Op": "host-find", "ID": claim.Slug})
		w.commandError(t, map[string]any{"Op": "host-find", "ID": claim.Slug + ":test"})
		var members []billing.UserMerchant
		w.command(t, map[string]any{"Op": "host-memberships", "ID": w.AliceID}, &members)
		require.Empty(t, members)
	})
	t.Run("OR-J32-S15/under-a-creation-policy-a-user-whose-email-is-unverified-claims-no-merchant", func(t *testing.T) {
		w := newStandaloneWorld(t, func(s map[string]any) { s["MerchantCreation"] = true })
		var unverified, verified string
		w.command(t, map[string]any{"Op": "host-user", "ID": "unverified@critical.invalid"}, &unverified)
		w.command(t, map[string]any{"Op": "host-user", "ID": "verified@critical.invalid", "Account": "verified"}, &verified)
		refused := w.commandError(t, map[string]any{"Op": "host-provision", "Body": billing.ProvisionMerchantParams{Slug: "unverified-shop", OwnerUserID: unverified}})
		require.Contains(t, refused, "verified email", "no allowance declared still needs a verified email")
		w.commandError(t, map[string]any{"Op": "host-find", "ID": "unverified-shop"})
		var found billing.MerchantName
		var claimed billing.ProvisionMerchantResult
		w.command(t, map[string]any{"Op": "host-provision", "Body": billing.ProvisionMerchantParams{Slug: "verified-shop", OwnerUserID: verified}}, &claimed)
		require.True(t, claimed.Created, "a verified user claims a merchant")
		w.command(t, map[string]any{"Op": "host-find", "ID": "verified-shop"}, &found)
		require.Equal(t, claimed.MerchantID, found.ID)
	})
	t.Run("OR-J32-S17/claims-hold-no-pooled-connection-and-an-unverified-email-takes-no-lock", func(t *testing.T) {
		w := newStandaloneWorld(t, func(s map[string]any) { s["MerchantCreation"], s["PoolMaxConns"] = true, 6 })
		var claims []billing.ProvisionMerchantParams
		for i := range 12 {
			var owner string
			w.command(t, map[string]any{"Op": "host-user", "ID": fmt.Sprintf("crowd-%d@critical.invalid", i), "Account": "verified"}, &owner)
			claims = append(claims, billing.ProvisionMerchantParams{Slug: fmt.Sprintf("crowd-shop-%d", i), OwnerUserID: owner})
		}
		type outcome struct {
			Result *billing.ProvisionMerchantResult
			Error  string
		}
		var crowd []outcome
		w.command(t, map[string]any{"Op": "host-concurrent-provisions", "Body": claims}, &crowd)
		require.Len(t, crowd, 12)
		for _, result := range crowd {
			require.Empty(t, result.Error, "twelve users' claims at once on a six-connection pool all complete")
			require.True(t, result.Result.Created)
		}
		var unverified string
		w.command(t, map[string]any{"Op": "host-user", "ID": "hasty@critical.invalid"}, &unverified)
		claims = nil
		for i := range 4 {
			claims = append(claims, billing.ProvisionMerchantParams{Slug: fmt.Sprintf("hasty-shop-%d", i), OwnerUserID: unverified})
		}
		var hasty []outcome
		w.command(t, map[string]any{"Op": "host-concurrent-provisions", "Body": claims}, &hasty)
		require.Len(t, hasty, 4)
		for _, result := range hasty {
			require.Contains(t, result.Error, "verified email", "the email is checked before the user's lock")
			require.NotContains(t, result.Error, "in progress")
		}
	})
	t.Run("OR-J32-S11/deleting-a-merchant-deletes-its-permission-group", func(t *testing.T) {
		w := newStandaloneWorld(t)
		merchants := pgx.Identifier{w.schema, "merchants"}.Sanitize()
		groupDeletedAt := func(id billing.MerchantID) *time.Time {
			t.Helper()
			var deletedAt, groupDeletedAt *time.Time
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT deleted_at, permission_group_deleted_at FROM "+merchants+" WHERE id = $1", id.UUID()).Scan(&deletedAt, &groupDeletedAt))
			require.NotNil(t, deletedAt, "the merchant is deleted")
			return groupDeletedAt
		}
		group := func(id billing.MerchantID) iam.Group {
			t.Helper()
			var g iam.Group
			w.command(t, map[string]any{"Op": "host-group", "Merchant": id}, &g)
			require.Equal(t, id.String(), g.ID)
			return g
		}
		completed := func() int {
			t.Helper()
			var n int
			w.command(t, map[string]any{"Op": "host-complete-group-deletions"}, &n)
			return n
		}

		// An unused merchant's deletion deletes its group at once.
		hostProduct(t, w.alpha, "used-catalog")
		unused := hostProvision(t, w, "never-used")
		var key iam.APIKeyCreated
		w.command(t, map[string]any{"Op": "host-key", "Merchant": unused.MerchantID}, &key)
		var page billing.UnusedMerchantPage
		w.command(t, map[string]any{"Op": "host-unused", "Body": billing.UnusedMerchantListParams{CreatedBefore: time.Now().Add(time.Hour), Limit: 500}}, &page)
		var listed []billing.MerchantID
		for _, m := range page.Merchants {
			listed = append(listed, m.MerchantID)
		}
		require.Contains(t, listed, unused.MerchantID, "a merchant that never used OpenRails is listed")
		require.NotContains(t, listed, w.Merchants["alpha"].ID, "one with a catalog is not")
		var deletion billing.UnusedMerchantDeletion
		w.command(t, map[string]any{"Op": "host-delete-unused", "Merchant": unused.MerchantID, "ID": unused.GroupID}, &deletion)
		require.True(t, deletion.Deleted)
		require.NotNil(t, groupDeletedAt(unused.MerchantID), "its group's deletion is recorded")
		require.NotNil(t, group(unused.MerchantID).DeletedAt, "its AuthKit group is deleted")
		status, raw := w.request(t, "GET", "/v1/customers", key.Secret, nil)
		require.Contains(t, []int{401, 403}, status, string(raw))

		// A merchant staff delete queues its group's deletion; restored
		// before it runs, a merchant keeps its group.
		staff := hostProvision(t, w, "staff-deleted")
		kept := hostProvision(t, w, "restored-in-time")
		for _, m := range []billing.ProvisionMerchantResult{staff, kept} {
			var deleted billing.Merchant
			w.command(t, map[string]any{"Op": "host-delete", "Merchant": m.MerchantID}, &deleted)
			require.Equal(t, billing.MerchantDeleted, deleted.Status)
			require.Nil(t, groupDeletedAt(m.MerchantID), "its group's deletion is pending")
			require.Nil(t, group(m.MerchantID).DeletedAt)
		}
		var restored billing.Merchant
		w.command(t, map[string]any{"Op": "host-restore", "Merchant": kept.MerchantID}, &restored)
		require.Equal(t, billing.MerchantActive, restored.Status)
		require.Equal(t, 1, completed(), "only the merchant still deleted loses its group")
		require.NotNil(t, groupDeletedAt(staff.MerchantID))
		require.NotNil(t, group(staff.MerchantID).DeletedAt, "the staff-deleted merchant's AuthKit group is deleted")
		require.Nil(t, group(kept.MerchantID).DeletedAt, "the restored merchant keeps its group")
		require.Contains(t, w.hostResult(t, map[string]any{"Op": "host-restore", "Merchant": staff.MerchantID}, nil), "permission group is deleted", "a merchant whose group is gone stays deleted")
		require.Zero(t, completed(), "nothing is left pending")
	})
	t.Run("OR-J32-S05/cli-purge-queues-its-vault-cleanup", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		merchant := a.alpha.MerchantID().UUID()
		otherMerchant := a.beta.MerchantID().UUID()
		customer, method, checkout := uuid.New(), uuid.New(), uuid.New()
		keptCheckout, keptInvoice, otherCheckout := uuid.New(), uuid.New(), uuid.New()
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "customers"}.Sanitize()+
			" (merchant_id, id) VALUES ($1, $3), ($2, $3)", merchant, otherMerchant, customer)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+`
			(merchant_id, id, customer_id, rail, psp_id, custodian, card_vault_id, charge_via, status, rail_method_ref)
			SELECT $1, $2, $3, 'stripe', c.psp_id, c.kind, c.id, 'pan_proxy', 'active', 'pm_checkout_purge' FROM `+pgx.Identifier{a.schema, "card_vaults"}.Sanitize()+` c
			WHERE c.merchant_id = $1 AND c.psp_id = $4`,
			merchant, method, customer, psp.ID.UUID())
		require.NoError(t, err)
		checkouts := pgx.Identifier{a.schema, "checkout_sessions"}.Sanitize()
		lines := pgx.Identifier{a.schema, "checkout_session_lines"}.Sanitize()
		invoices := pgx.Identifier{a.schema, "invoices"}.Sanitize()
		prices := pgx.Identifier{a.schema, "prices"}.Sanitize()
		paidPrice := hostProduct(t, a.alpha, "purge-checkout")
		freePrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: paidPrice.ProductID, Key: "free", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{},
		})
		require.NoError(t, err)
		expiredAt := a.clock.Now().Add(-time.Hour)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+checkouts+`
			(merchant_id, id, customer_id, origin, status, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, payment_method_id, payment_status, expires_at, expired_at, attribution_source)
			VALUES ($1, $2, $3, 'customer', 'expired', 'USD', $4, 0, 0, 0, 'none', 'none', $4, $5, 'requires_payment_method', $6, $6, 'discarded'),
			       ($7, $8, $3, 'customer', 'expired', 'USD', $4, 0, 0, 0, 'none', 'none', $4, NULL, 'requires_payment_method', $6, $6, 'other merchant')`,
			merchant, checkout, customer, paidPrice.UnitAmount, method, expiredAt, otherMerchant, otherCheckout)
		require.NoError(t, err)
		// A zero-total purchase preserves both receipt links without creating a
		// payment that would exercise the separate retained-history refusal.
		_, err = a.pool.Exec(t.Context(), "WITH completed AS (INSERT INTO "+checkouts+`
			(merchant_id, id, customer_id, origin, status, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, invoice_id, payment_method_id, payment_status, expires_at, completed_at,
			 last_payment_error, idempotency_key, request_digest, lines_digest, customer_type, purchase_number, opened_at, submitted_at,
			 pay_url_secret_hash, success_url, cancel_url, saved_payment_methods, embedded, billing_country, ip_country, language,
			 attribution_source, attribution_medium, attribution_campaign, attribution_term, attribution_content, attribution_referrer, attribution_affiliate)
			VALUES ($1, $2, $3, 'merchant', 'complete', 'USD', 0, 0, 0, 0, 'none', 'none', 0, $4, $5, 'succeeded', $6, $7,
			        '{"message":"prior attempt"}', 'checkout-purge', repeat('b', 32)::bytea, repeat('c', 32)::bytea, 'new', 1, $7, $7,
			        repeat('a', 32)::bytea, 'https://example.com/paid', 'https://example.com/canceled', true, false, 'US', 'CA', 'en',
			        'email', 'online', 'promotion', 'term', 'content', 'referrer', 'affiliate')
			RETURNING merchant_id, id, customer_id, invoice_id, completed_at
			) INSERT INTO `+invoices+`
			(merchant_id, id, customer_id, origin, status, currency, subtotal, total, number, payment_status, finalized_at, completed_at, checkout_session_id, collection_method)
			SELECT merchant_id, invoice_id, customer_id, 'checkout', 'paid', 'USD', 0, 0, 1001, 'succeeded', completed_at, completed_at, id, 'charge_automatically' FROM completed`,
			merchant, keptCheckout, customer, keptInvoice, method, a.clock.Now(), expiredAt)
		require.NoError(t, err)
		inserted, err := a.pool.Exec(t.Context(), "INSERT INTO "+lines+`
			(merchant_id, checkout_session_id, "position", price_id, product_id, description, unit_amount, amount, ownership)
			SELECT p.merchant_id, fixture.checkout_id, 0, p.id, p.product_id, p.key, p.amount, p.amount, 'consumable'
			FROM `+prices+` p
			JOIN (VALUES ($2::uuid, $3::text), ($4::uuid, $5::text)) AS fixture(checkout_id, price_id) ON fixture.price_id = p.public_id
			WHERE p.merchant_id = $1`, merchant, checkout, string(paidPrice.ID), keptCheckout, string(freePrice.ID))
		require.NoError(t, err)
		require.EqualValues(t, 2, inserted.RowsAffected())
		documents := func() []any {
			listed, err := a.deps.Vault.Logical().ListWithContext(t.Context(), a.cfg.Vault.KVMount+"/metadata/openrails/merchants/"+merchant.String()+"/psps")
			require.NoError(t, err)
			if listed == nil {
				return nil
			}
			keys, _ := listed.Data["keys"].([]any)
			return keys
		}
		require.NotEmpty(t, documents(), "the PSP's credentials live in Vault")
		put := func(name string) {
			t.Helper()
			_, err := a.deps.Vault.Logical().WriteWithContext(t.Context(), vaultDocPath(a, "data", name), map[string]any{"data": map[string]any{"not_a_field": true}})
			require.NoError(t, err)
		}
		// A messages document and one OpenRails refuses are the merchant's
		// configuration too.
		put("messages")
		put("psps/refused")
		enableLifecycleMaintenance(t, a)
		vault := map[string]any{"vault": map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount}}
		purge := func(out any, args ...string) error {
			stdout, err := hostCLICommand(t, a.world, vault, append([]string{"merchant", "purge", "--merchant", merchantRef(a.alpha.MerchantID()), "--by", "critical operator"}, args...)...).Output()
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return fmt.Errorf("%w: %s", err, exit.Stderr)
			}
			if err != nil {
				return err
			}
			return json.Unmarshal(stdout, out)
		}

		var inventory billing.MerchantPurgeInventory
		require.NoError(t, purge(&inventory))
		require.Equal(t, "alpha", inventory.Name)
		require.Subset(t, inventory.Documents, []string{"messages", "psps/refused", "psps/stripe"}, "the inventory names every document the cleanup deletes")
		require.Equal(t, "purge merchant alpha permanently, no backup exists", inventory.ConfirmPhrase)
		require.Equal(t, 2, inventory.RowCounts["checkout_sessions"])
		require.Equal(t, 1, inventory.RowCounts["checkout_session_lines"])
		// A document written after the inventory makes it stale: the purge
		// refuses before it changes anything.
		put("psps/late")
		require.ErrorContains(t, purge(nil, "--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows)),
			"the purge inventory does not match")
		var live bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT deleted_at IS NULL FROM "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" WHERE id=$1", merchant).Scan(&live))
		require.True(t, live, "the stale inventory changed nothing")
		require.NoError(t, purge(&inventory))
		require.Contains(t, inventory.Documents, "psps/late", "a fresh inventory names it")
		confirm := []string{"--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase}
		require.ErrorContains(t, purge(nil, append(confirm, "--expect-rows", strconv.Itoa(inventory.TotalRows+1))...), "refusing to purge")
		var purged billing.MerchantPurge
		require.NoError(t, purge(&purged, append(confirm, "--expect-rows", strconv.Itoa(inventory.TotalRows))...))
		require.True(t, purged.CleanupQueued)
		require.Equal(t, inventory.TotalRows, purged.Rows)
		require.Equal(t, 1, inventory.RowCounts["payment_methods"])
		var discardedSessions, discardedLines int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM "+checkouts+" WHERE merchant_id=$1 AND id=$2), "+
			"(SELECT count(*) FROM "+lines+" WHERE merchant_id=$1 AND checkout_session_id=$2)", merchant, checkout).Scan(&discardedSessions, &discardedLines))
		require.Zero(t, discardedSessions, "an abandoned checkout is removed")
		require.Zero(t, discardedLines, "the abandoned checkout's line is removed")
		var keptReceipt, scrubbed, keptLine bool
		require.NoError(t, a.pool.QueryRow(t.Context(), `
			SELECT s.status = 'complete' AND i.status = 'paid' AND i.number = 1001 AND i.total = s.total,
			       num_nonnulls(s.payment_method_id, s.pay_url_secret_hash, s.success_url, s.cancel_url, s.saved_payment_methods, s.embedded,
			                    s.last_payment_error, s.idempotency_key, s.request_digest, s.lines_digest, s.customer_type, s.purchase_number, s.opened_at, s.submitted_at,
			                    s.billing_country, s.ip_country, s.language, s.attribution_source, s.attribution_medium, s.attribution_campaign,
			                    s.attribution_term, s.attribution_content, s.attribution_referrer, s.attribution_affiliate) = 0,
			       EXISTS (SELECT 1 FROM `+lines+` l WHERE l.merchant_id = s.merchant_id AND l.checkout_session_id = s.id AND l.amount = 0)
			FROM `+checkouts+` s
			JOIN `+invoices+` i ON i.merchant_id = s.merchant_id AND i.id = s.invoice_id AND i.checkout_session_id = s.id
			WHERE s.merchant_id = $1 AND s.id = $2 AND i.id = $3`, merchant, keptCheckout, keptInvoice).Scan(&keptReceipt, &scrubbed, &keptLine))
		require.True(t, keptReceipt, "the linked paid invoice and checkout survive")
		require.True(t, scrubbed, "personal fields, the pay link and stored-card reference are cleared")
		require.True(t, keptLine, "the retained checkout keeps its frozen line")
		var otherAttribution string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT attribution_source FROM "+checkouts+" WHERE merchant_id=$1 AND id=$2",
			otherMerchant, otherCheckout).Scan(&otherAttribution))
		require.Equal(t, "other merchant", otherAttribution)
		var deleted bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT deleted_at IS NOT NULL FROM "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" WHERE id=$1", merchant).Scan(&deleted))
		require.True(t, deleted, "the purge tombstones the merchant")
		require.NotEmpty(t, documents(), "the cleanup waits for a worker")
		// Written after the confirmed inventory, it is not this purge's to delete.
		put("psps/after")

		fleet := hostFleet(t, a.world)
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		run := func() string {
			var status string
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "maintenance_runs"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2", merchant, purged.RunID.UUID()).Scan(&status))
			return status
		}
		eventually(t, func() bool { return run() == "completed" && len(documents()) == 1 },
			30*time.Second, 100*time.Millisecond, "the job queued with the purge deletes the merchant's Vault configuration")
		require.Equal(t, []any{"after"}, documents(), "only the documents the inventory named are deleted")
		messages, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), vaultDocPath(a, "metadata", "messages"))
		require.NoError(t, err)
		require.Nil(t, messages, "the messages document is deleted with the rest")
	})
	t.Run("OR-J32-S23/late-checkout-funds-block-merchant-purge", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		price := hostProduct(t, a.alpha, "late-checkout-purge")
		merchant, customer, checkout := a.alpha.MerchantID().UUID(), uuid.New(), uuid.New()
		payment, refund := uuid.New(), uuid.New()
		table := func(name string) string { return pgx.Identifier{a.schema, name}.Sanitize() }
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+table("customers")+" (merchant_id, id) VALUES ($1, $2)", merchant, customer)
		require.NoError(t, err)
		// A provider capture arrived after expiry and could not issue an invoice.
		// The checkout and payment both record that the refund is still owed.
		occurred := a.clock.Now()
		_, err = a.pool.Exec(t.Context(), "WITH expired AS (INSERT INTO "+table("checkout_sessions")+`
			(merchant_id, id, customer_id, origin, status, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, payment_id, payment_status, expires_at, expired_at, attribution_source)
			VALUES ($1, $2, $3, 'customer', 'expired', 'USD', $4, 0, 0, 0, 'none', 'none', $4, $5, 'succeeded', $6, $6, 'late-capture')
			RETURNING merchant_id, id, customer_id, currency, total, payment_id
			) INSERT INTO `+table("payments")+`
			(merchant_id, id, customer_id, channel, rail, psp_id, transaction_id, amount, currency, occurred_at, checkout_session_id)
			SELECT merchant_id, payment_id, customer_id, 'rail', 'stripe', $7, 'ch_late_checkout_purge', total, currency, $8, id FROM expired`,
			merchant, checkout, customer, price.UnitAmount, payment, occurred.Add(-time.Hour), psp.ID.UUID(), occurred)
		require.NoError(t, err)
		inserted, err := a.pool.Exec(t.Context(), "INSERT INTO "+table("checkout_session_lines")+`
			(merchant_id, checkout_session_id, "position", price_id, product_id, description, unit_amount, amount, ownership)
			SELECT merchant_id, $2, 0, id, product_id, key, amount, amount, 'consumable'
			FROM `+table("prices")+` WHERE merchant_id = $1 AND public_id = $3`, merchant, checkout, string(price.ID))
		require.NoError(t, err)
		require.EqualValues(t, 1, inserted.RowsAffected())
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+table("actions")+`
			(merchant_id, id, rail, intent_type, payment_id, idempotency_key, status, next_attempt_at, origin, psp_id)
			VALUES ($1, $2, 'stripe', 'refund', $3, 'late-checkout-purge-refund', 'pending', $4, 'system', $5)`,
			merchant, refund, payment, occurred.AddDate(1, 0, 0), psp.ID.UUID())
		require.NoError(t, err)

		enableLifecycleMaintenance(t, a)
		vault := map[string]any{"vault": map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount}}
		purge := func(args ...string) *exec.Cmd {
			return hostCLICommand(t, a.world, vault, append([]string{"merchant", "purge", "--merchant", merchantRef(a.alpha.MerchantID()), "--by", "critical operator"}, args...)...)
		}
		raw, err := purge().Output()
		require.NoError(t, err)
		var inventory billing.MerchantPurgeInventory
		require.NoError(t, json.Unmarshal(raw, &inventory))
		require.Equal(t, 1, inventory.RowCounts["checkout_sessions"])
		require.Zero(t, inventory.RowCounts["checkout_session_lines"])
		raw, err = purge("--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows)).CombinedOutput()
		require.Error(t, err, "%s", raw)
		require.Contains(t, string(raw), "checkout_sessions_payment_id_fkey")

		var merchantLive, checkoutIntact, refundPending bool
		require.NoError(t, a.pool.QueryRow(t.Context(), `
			SELECT m.deleted_at IS NULL,
			       s.status = 'expired' AND s.invoice_id IS NULL AND s.attribution_source = 'late-capture' AND p.amount = s.total,
			       r.status = 'pending' AND EXISTS (SELECT 1 FROM `+table("checkout_session_lines")+` l WHERE l.merchant_id = s.merchant_id AND l.checkout_session_id = s.id)
			FROM `+table("merchants")+` m
			JOIN `+table("checkout_sessions")+` s ON s.merchant_id = m.id
			JOIN `+table("payments")+` p ON p.merchant_id = m.id AND p.checkout_session_id = s.id AND p.id = s.payment_id
			JOIN `+table("actions")+` r ON r.merchant_id = m.id AND r.payment_id = p.id
			WHERE m.id = $1 AND s.id = $2 AND p.id = $3 AND r.id = $4`, merchant, checkout, payment, refund).Scan(&merchantLive, &checkoutIntact, &refundPending))
		require.True(t, merchantLive, "the merchant is not tombstoned")
		require.True(t, checkoutIntact, "the checkout and captured payment survive the rollback")
		require.True(t, refundPending, "the pending refund and frozen line survive the rollback")
	})
	t.Run("OR-J32-S07/a-purge-the-event-store-refused-to-delete-from-is-retried-by-its-job", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		usageMeter(t, a.alpha, 100)
		// An allowance on the meter counts usage in limit_usage to delete.
		_, err := invoke[*billing.Allowance](t.Context(), a.alpha, "SetAllowance", "daily", billing.SetAllowanceParams{
			Meter: "compute", Amount: "1000", UsagePeriod: &catalog.UsagePeriod{Interval: "1 day"},
		})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.New())
		settleUsage(t, a.alpha, newStream(), usageInput(customer, "purged", 2))
		// The rollup job has taken its window into the rollups.
		ageUsage(t, a.world, "1", 10*time.Minute)
		rollUp(t, a.world)
		enableLifecycleMaintenance(t, a)
		overlay := map[string]any{
			"vault":      map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount},
			"clickhouse": map[string]string{"url": "clickhouse://" + os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR") + "/" + a.schema},
		}
		purge := func(out any, args ...string) error {
			stdout, err := hostCLICommand(t, a.world, overlay, append([]string{"merchant", "purge", "--merchant", merchantRef(a.alpha.MerchantID()), "--by", "critical operator"}, args...)...).Output()
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return fmt.Errorf("%w: %s", err, exit.Stderr)
			}
			if err != nil {
				return err
			}
			return json.Unmarshal(stdout, out)
		}
		rows := func(tables ...string) uint64 {
			t.Helper()
			var total uint64
			for _, table := range tables {
				var n uint64
				require.NoError(t, a.deps.ClickHouse.QueryRow(t.Context(), "SELECT count() FROM `"+a.schema+"`."+table+" WHERE merchant_id = toUUID(?)",
					a.alpha.MerchantID().String()).Scan(&n))
				total += n
			}
			return total
		}
		var inventory billing.MerchantPurgeInventory
		require.NoError(t, purge(&inventory))
		// The purge's own ledger posts the usage, which changes the rows
		// counted: it refuses until a fresh inventory counts them (OR-J32-S25).
		var refused billing.MerchantPurge
		require.ErrorContains(t, purge(&refused, "--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows)),
			"Take a fresh purge inventory")
		require.NoError(t, purge(&inventory))
		// The store refuses the deletion from usage_history, the one table
		// the purge's posting does not read (usage_events, usage_periods and
		// limit_usage it does), and keeps it and limit_usage after it.
		store := "`" + a.schema + "`"
		require.NoError(t, a.deps.ClickHouse.Exec(t.Context(), "RENAME TABLE "+store+".usage_history TO "+store+".usage_history_away"))
		var purged billing.MerchantPurge
		require.NoError(t, purge(&purged, "--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows)),
			"the purge commits; the store's deletion is its job's")
		require.NotZero(t, rows("usage_history_away", "limit_usage"), "the store kept the merchant's history and limit usage")
		require.NoError(t, a.deps.ClickHouse.Exec(t.Context(), "RENAME TABLE "+store+".usage_history_away TO "+store+".usage_history"))

		fleet := hostFleet(t, a.world)
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		eventually(t, func() bool {
			return rows("usage_events", "usage_periods", "usage_history", "limit_usage") == 0
		}, 60*time.Second, 200*time.Millisecond, "the job queued with the purge deletes the merchant's usage from the store")
	})
	t.Run("OR-J32-S25/a-purge-posts-an-arrears-customers-usage-on-her-credit-line-and-raises-no-balance-alert", func(t *testing.T) {
		a, alice := vaultUsageBillingAccount(t, behindWall(time.Second, "the host CLI's purge posts usage through its own wall clock"))
		balance := func() *billing.CreditBalance {
			t.Helper()
			b, err := invoke[*billing.CreditBalance](t.Context(), a.alphaRemote, "GetCreditBalance", alice, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			return b
		}
		settleUsage(t, a.alpha, newStream(), usageInput(alice, "purge-arrears", 1))
		require.Equal(t, billing.BillingModeArrears, balance().Receivable.BillingMode, "her default card collects her usage on a credit line")
		require.Empty(t, balanceFacts(t, a.world, alice, "balance.depleted"))

		enableLifecycleMaintenance(t, a)
		overlay := map[string]any{
			"vault":      map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount},
			"clickhouse": map[string]string{"url": "clickhouse://" + os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR") + "/" + a.schema},
		}
		purge := func(args ...string) *exec.Cmd {
			return hostCLICommand(t, a.world, overlay, append([]string{"merchant", "purge", "--merchant", merchantRef(a.alpha.MerchantID()), "--by", "critical operator"}, args...)...)
		}
		out, err := purge().Output()
		require.NoError(t, err)
		var stale billing.MerchantPurgeInventory
		require.NoError(t, json.Unmarshal(out, &stale))
		// A customer key the stale inventory did not count.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" (merchant_id, id, key) VALUES ($1, $2, 'after-inventory')",
			a.alpha.MerchantID().UUID(), uuid.New())
		require.NoError(t, err)
		out, err = purge().Output()
		require.NoError(t, err)
		var inventory billing.MerchantPurgeInventory
		require.NoError(t, json.Unmarshal(out, &inventory))
		require.Equal(t, stale.TotalRows+1, inventory.TotalRows)
		// The stale inventory with the true row count is refused before her
		// usage posts.
		raw, err := purge("--inventory", stale.ID.String(), "--confirm", stale.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows)).CombinedOutput()
		require.Error(t, err, "%s", raw)
		require.Contains(t, string(raw), "the purge inventory does not match")
		require.Empty(t, usageInvoices(t, a.alpha, alice), "a refused purge posts nothing")
		// The purge's own ledger posts her usage and issues its invoice, whose
		// notice changes the rows counted: the purge refuses and her account
		// stays to read.
		raw, err = purge("--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows)).CombinedOutput()
		require.Error(t, err, "%s", raw)
		require.Contains(t, string(raw), "Take a fresh purge inventory")
		require.Equal(t, decUSD(10_000_000), oneUsageInvoice(t, a, alice).Total, "the purge posted her usage and issued it")
		require.Equal(t, billing.BillingModeArrears, balance().Receivable.BillingMode)
		require.Empty(t, balanceFacts(t, a.world, alice, "balance.depleted"), "the purge judged her owed against her credit line, not as a prepaid overdraft")
		require.Empty(t, balanceFacts(t, a.world, alice, "balance.low"))
	})
	t.Run("OR-J32-S28/a-purge-reports-its-queued-event-store-deletion-as-cleanup", func(t *testing.T) {
		w := newWorld(t)
		setControl(t, w, "destructive_armed", true, w.alpha.MerchantID())
		overlay := map[string]any{"clickhouse": map[string]string{"url": "clickhouse://" + os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR") + "/" + w.schema}}
		purge := func(out any, args ...string) {
			t.Helper()
			stdout, err := hostCLICommand(t, w, overlay, append([]string{"merchant", "purge", "--merchant", merchantRef(w.alpha.MerchantID()), "--by", "critical operator"}, args...)...).Output()
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				require.NoError(t, err, "%s", exit.Stderr)
			}
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(stdout, out))
		}
		var inventory billing.MerchantPurgeInventory
		purge(&inventory)
		require.Empty(t, inventory.Documents, "a file holds the merchant's configuration")
		var purged billing.MerchantPurge
		purge(&purged, "--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows))
		require.True(t, purged.CleanupQueued, "the event store's deletion is queued cleanup")
		var queued int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+" WHERE kind = $1 AND args->>'merchant_id' = $2",
			merchants.UsagePurgeArgs{}.Kind(), w.alpha.MerchantID().String()).Scan(&queued))
		require.Equal(t, 1, queued)
	})
	t.Run("OR-J32-S06/purge-removes-the-kept-contacts-and-customer-keys", func(t *testing.T) {
		a, _ := newPSPWorld(t, func(w *world) { w.deps.UserInfo = nil })
		kept := keptCustomer(t, a, "purged-contact")
		linked, unmatched, other := importedCopies(t, a.world, kept.UUID(), "purged-contact@directory.invalid")
		rows := func(table string) int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" WHERE merchant_id = $1", a.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		contacts := func() int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "customer_contacts"}.Sanitize()+
				" WHERE merchant_id = $1", a.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		require.Equal(t, 1, contacts())
		require.NoError(t, a.alpha.Customers().Ensure(t.Context(), []billing.CustomerID{kept}))
		_, err := a.alpha.Customers().Update(t.Context(), kept, billing.UpdateCustomerParams{Key: catalog.Value("purged-contact@example.invalid")})
		require.NoError(t, err)
		keys := func() int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "customers"}.Sanitize()+
				" WHERE merchant_id = $1 AND key IS NOT NULL", a.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		require.Equal(t, 1, keys())
		customers := rows("customers")
		enableLifecycleMaintenance(t, a)
		vault := map[string]any{"vault": map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount}}
		purge := func(out any, args ...string) error {
			stdout, err := hostCLICommand(t, a.world, vault, append([]string{"merchant", "purge", "--merchant", merchantRef(a.alpha.MerchantID()), "--by", "critical operator"}, args...)...).Output()
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return fmt.Errorf("%w: %s", err, exit.Stderr)
			}
			if err != nil {
				return err
			}
			return json.Unmarshal(stdout, out)
		}
		var inventory billing.MerchantPurgeInventory
		require.NoError(t, purge(&inventory))
		require.Equal(t, 1, inventory.RowCounts["customer_contacts"], "the inventory counts the notifier's contacts")
		require.Equal(t, 3, inventory.RowCounts["import_record_contacts"], "and the imported records holding personal data")
		require.Equal(t, 1, inventory.RowCounts["customer_keys"], "and the customers' keys")
		var purged billing.MerchantPurge
		require.NoError(t, purge(&purged, "--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows)))
		require.Zero(t, contacts(), "the merchant's kept contacts go with it")
		require.Zero(t, keys(), "and its customers' keys")
		requireRefsOnly(t, a.world, linked, unmatched)
		facts, data := importedCopy(t, a.world, other)
		require.Equal(t, map[string]any{"subscription_ref": []any{"s2"}}, facts, "every imported record keeps only its refs")
		require.Empty(t, data)
		require.Equal(t, customers, rows("customers"), "the customer identities remain")
	})
	t.Run("OR-J32-S08/cli-create-sets-the-display-name-vault-holds", func(t *testing.T) {
		w := newWorld(t)
		t.Cleanup(func() {
			_, _ = w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema + "_auth"}.Sanitize()+" CASCADE")
		})
		addr, token := os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"), os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN")
		require.NotEmpty(t, addr, "critical configuration cases require real Vault")
		t.Setenv(vaulttest.AddrEnv, addr)
		t.Setenv(vaulttest.TokenEnv, token)
		vault := vaulttest.New(t)
		keys := staffKeys(t)
		overlay := map[string]any{"vault": map[string]any{"address": vault.Addr, "token": vault.Token, "kv_mount": vault.Mount}}
		// run is the operator CLI with merchant configuration in Vault; it
		// answers stderr and decodes stdout into out.
		run := func(out any, args ...string) string {
			t.Helper()
			cmd := staffCLI(t, w, keys, overlay, args...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			require.NoError(t, cmd.Run(), "%v: %s", args, stderr.String())
			require.NoError(t, json.Unmarshal(stdout.Bytes(), out), stdout.String())
			return stderr.String()
		}

		// task dev's seed.
		var created billing.Merchant
		run(&created, "merchants", "create", "sandbox", "--display-name", "Sandbox")
		require.Equal(t, "sandbox", created.Slug)
		require.NotNil(t, created.PairedMerchantID, "cli create auto-pairs a test book")
		require.NotNil(t, created.DisplayName)
		require.Equal(t, "Sandbox", *created.DisplayName)
		var doc struct {
			DisplayName string `json:"display_name"`
		}
		require.NotZero(t, vault.Get(t, "openrails/merchants/"+created.ID.String()+"/merchant", &doc), "the merchant document is Vault's")
		require.Equal(t, "Sandbox", doc.DisplayName)
		var testDoc struct {
			DisplayName string `json:"display_name"`
		}
		require.NotZero(t, vault.Get(t, "openrails/merchants/"+created.PairedMerchantID.String()+"/merchant", &testDoc), "the paired test book receives the display name in Vault")
		require.Equal(t, "Sandbox", testDoc.DisplayName)

		// The seed again, as every task dev start runs it.
		var again billing.Merchant
		require.Contains(t, run(&again, "merchants", "create", "sandbox", "--display-name", "Sandbox"), "sandbox exists; unchanged")
		require.Equal(t, created.ID, again.ID)
		var read billing.Merchant
		run(&read, "merchants", "get", "sandbox")
		require.NotNil(t, read.DisplayName)
		require.Equal(t, "Sandbox", *read.DisplayName)
	})
}

// bootManifest writes manifest to path, boots run-worker on it until its
// worker runs, stops it and answers its log.
func bootManifest(t *testing.T, w *world, keys, path, manifest string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600))
	cmd := staffCLI(t, w, keys, nil, "run-worker", "--merchant-manifest", path)
	log := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = log, log
	require.NoError(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	eventually(t, func() bool {
		return strings.Contains(log.String(), "merchant startup: manifest applied") && strings.Contains(log.String(), "OpenRails background work running")
	}, 90*time.Second, 200*time.Millisecond, "the boot applies its manifest and starts its worker: %s", log)
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, cmd.Wait(), "the worker stops cleanly: %s", log)
	return log.String()
}

// bootLogged are the JSON records of log whose msg is msg.
func bootLogged(log, msg string) []map[string]any {
	var out []map[string]any
	for line := range strings.SplitSeq(log, "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && record["msg"] == msg {
			out = append(out, record)
		}
	}
	return out
}

// manifestApplication is a merchant entry's application under key: issuer
// with one static Ed25519 key.
func manifestApplication(key, issuer, kid, x string) string {
	return fmt.Sprintf("    %s:\n      issuer: %s\n      jwks:\n        keys:\n          - {kty: OKP, crv: Ed25519, kid: %s, x: %s}\n", key, issuer, kid, x)
}

// manifestJWKX is a fresh Ed25519 public key as a JWK's x.
func manifestJWKX(t *testing.T) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(public)
}

// merchantGroup is the permission group of the merchant named slug.
func merchantGroup(t *testing.T, w *world, slug string) string {
	t.Helper()
	var group string
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT permission_group_id::text FROM "+pgx.Identifier{w.schema, "merchants"}.Sanitize()+" WHERE slug = $1 AND environment = 'live'", slug).Scan(&group))
	return group
}

// issuerEnabled reports whether issuer is enabled in group.
func issuerEnabled(t *testing.T, w *world, issuer, group string) bool {
	t.Helper()
	var enabled bool
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT enabled FROM "+pgx.Identifier{w.schema + "_auth", "remote_applications"}.Sanitize()+" WHERE issuer = $1 AND permission_group_id = $2::uuid", issuer, group).Scan(&enabled))
	return enabled
}
