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
	"syscall"
	"testing"
	"time"

	embedded "github.com/open-rails/openrails/internal/engine"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails/billing"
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
		replay := hostProvision(t, w, "host-shop")
		require.False(t, replay.Created)
		require.Equal(t, m.MerchantID, replay.MerchantID)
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
		require.Len(t, page.Items, 1)
		require.Equal(t, m.MerchantID, page.Items[0].ID)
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
		require.EqualValues(t, 10_000_000, before.UnitAmount)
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
		directory := embedded.Graph(a.engine).Runtime.Merchants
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
		access, err := invoke[*billing.ListPage[billing.ProductAccessGrant]](t.Context(), a.alpha, "ListProductAccess", billing.ProductAccessListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}})
		require.NoError(t, err)
		for _, w := range access.Items {
			if w.Status == "active" {
				require.NoError(t, a.alpha.Access().Revoke(t.Context(), w.ID, billing.RevokeProductAccessParams{Reason: "merchant winding down"}))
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
		status, raw := w.request(t, "GET", "/v1/admin/customers", key.Secret, nil)
		require.Contains(t, []int{401, 403}, status, string(raw))
		status, raw = w.request(t, "GET", "/v1/admin/customers", freshKey.Secret, nil)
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
		rows, err := w.pool.Query(t.Context(), "SELECT slug, manifest_bound_at IS NOT NULL FROM "+pgx.Identifier{w.schema, "merchants"}.Sanitize())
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
		require.Len(t, members, 1, "the user owns one merchant")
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
		status, raw := w.request(t, "GET", "/v1/admin/customers", key.Secret, nil)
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
		customer, method, checkout := uuid.New(), uuid.New(), uuid.New()
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "customers"}.Sanitize()+
			" (merchant_id, id) VALUES ($1, $2)", merchant, customer)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+`
			(merchant_id, id, customer_id, rail, psp_id, custodian, custodian_id, charge_via, status, rail_method_ref)
			SELECT $1, $2, $3, 'stripe', c.psp_id, c.kind, c.id, 'pan_proxy', 'active', 'pm_checkout_purge' FROM `+pgx.Identifier{a.schema, "custodians"}.Sanitize()+` c
			WHERE c.merchant_id = $1 AND c.psp_id = $4`,
			merchant, method, customer, psp.ID.UUID())
		require.NoError(t, err)
		checkouts := pgx.Identifier{a.schema, "checkout_sessions"}.Sanitize()
		expiredAt := a.clock.Now().Add(-time.Hour)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+checkouts+`
			(merchant_id, id, customer_id, origin, status, currency, total, payment_method_id, payment_status, expires_at, expired_at)
			VALUES ($1, $2, $3, 'customer', 'expired', 'USD', 1000000, $4, 'requires_payment_method', $5, $5)`,
			merchant, checkout, customer, method, expiredAt)
		require.NoError(t, err)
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
		enableLifecycleMaintenance(t, a)
		vault := map[string]any{"vault": map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount}}
		purge := func(out any, args ...string) error {
			stdout, err := hostCLICommand(t, a.world, vault, append([]string{"merchant", "purge", "--merchant", "alpha", "--by", "critical operator"}, args...)...).Output()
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
		require.Contains(t, inventory.Documents, "psps/stripe")
		require.Equal(t, "purge merchant alpha permanently, no backup exists", inventory.ConfirmPhrase)
		confirm := []string{"--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase}
		require.ErrorContains(t, purge(nil, append(confirm, "--expect-rows", strconv.Itoa(inventory.TotalRows+1))...), "refusing to purge")
		var purged billing.MerchantPurge
		require.NoError(t, purge(&purged, append(confirm, "--expect-rows", strconv.Itoa(inventory.TotalRows))...))
		require.True(t, purged.CleanupQueued)
		require.Equal(t, inventory.TotalRows, purged.Rows)
		require.Equal(t, 1, inventory.RowCounts["payment_methods"])
		var unlinked bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT payment_method_id IS NULL FROM "+checkouts+
			" WHERE merchant_id=$1 AND id=$2", merchant, checkout).Scan(&unlinked))
		require.True(t, unlinked, "the abandoned checkout survives without the purged card")
		var deleted bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT deleted_at IS NOT NULL FROM "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" WHERE id=$1", merchant).Scan(&deleted))
		require.True(t, deleted, "the purge tombstones the merchant")
		require.NotEmpty(t, documents(), "the cleanup waits for a worker")

		fleet := hostFleet(t, a.world)
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		run := func() string {
			var status string
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "maintenance_runs"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2", merchant, purged.RunID.UUID()).Scan(&status))
			return status
		}
		eventually(t, func() bool { return run() == "completed" && len(documents()) == 0 },
			30*time.Second, 100*time.Millisecond, "the job queued with the purge deletes the merchant's Vault configuration")
	})
	t.Run("OR-J32-S07/a-purge-the-event-store-refused-to-delete-from-is-retried-by-its-job", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		usageMeter(t, a.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, a.alpha, customer, "purged-funds", 1000)
		settleUsage(t, a.alpha, newStream(), numbered(1, usageInput(customer, "purged", 2))...)
		enableLifecycleMaintenance(t, a)
		overlay := map[string]any{
			"vault":      map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount},
			"clickhouse": map[string]string{"url": "clickhouse://" + os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR") + "/" + a.schema},
		}
		purge := func(out any, args ...string) error {
			stdout, err := hostCLICommand(t, a.world, overlay, append([]string{"merchant", "purge", "--merchant", "alpha", "--by", "critical operator"}, args...)...).Output()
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
		// The store refuses the deletion from a table it deletes before usage_history,
		// one the purge's posting does not read.
		store := "`" + a.schema + "`"
		require.NoError(t, a.deps.ClickHouse.Exec(t.Context(), "RENAME TABLE "+store+".usage_events TO "+store+".usage_events_away"))
		var purged billing.MerchantPurge
		require.NoError(t, purge(&purged, "--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows)),
			"the purge commits; the store's deletion is its job's")
		require.NotZero(t, rows("usage_history"), "the store kept the merchant's usage")
		require.NoError(t, a.deps.ClickHouse.Exec(t.Context(), "RENAME TABLE "+store+".usage_events_away TO "+store+".usage_events"))

		fleet := hostFleet(t, a.world)
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		eventually(t, func() bool {
			return rows("usage_events", "usage_periods", "usage_history", "limit_usage") == 0
		}, 60*time.Second, 200*time.Millisecond, "the job queued with the purge deletes the merchant's usage from the store")
	})
	t.Run("OR-J32-S06/purge-removes-the-kept-contacts", func(t *testing.T) {
		a, _ := newPSPWorld(t, func(w *world) { w.deps.UserInfo = nil })
		keptCustomer(t, a, "purged-contact")
		rows := func(table string) int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" WHERE merchant_id = $1", a.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		contacts := func() int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "customers"}.Sanitize()+
				" WHERE merchant_id = $1 AND contact_updated_at IS NOT NULL", a.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		require.Equal(t, 1, contacts())
		customers := rows("customers")
		enableLifecycleMaintenance(t, a)
		vault := map[string]any{"vault": map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount}}
		purge := func(out any, args ...string) error {
			stdout, err := hostCLICommand(t, a.world, vault, append([]string{"merchant", "purge", "--merchant", "alpha", "--by", "critical operator"}, args...)...).Output()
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
		require.Equal(t, 1, inventory.RowCounts["customer_contacts"], "the inventory counts the kept contacts")
		var purged billing.MerchantPurge
		require.NoError(t, purge(&purged, "--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", strconv.Itoa(inventory.TotalRows)))
		require.Zero(t, contacts(), "the merchant's kept contacts go with it")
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
		require.NotNil(t, created.DisplayName)
		require.Equal(t, "Sandbox", *created.DisplayName)
		var doc struct {
			DisplayName string `json:"display_name"`
		}
		require.NotZero(t, vault.Get(t, "openrails/merchants/"+created.ID.String()+"/merchant", &doc), "the merchant document is Vault's")
		require.Equal(t, "Sandbox", doc.DisplayName)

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
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT permission_group_id::text FROM "+pgx.Identifier{w.schema, "merchants"}.Sanitize()+" WHERE slug = $1", slug).Scan(&group))
	return group
}

// issuerEnabled reports whether issuer is enabled in group.
func issuerEnabled(t *testing.T, w *world, issuer, group string) bool {
	t.Helper()
	var enabled bool
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT enabled FROM "+pgx.Identifier{w.schema + "_auth", "remote_applications"}.Sanitize()+" WHERE issuer = $1 AND permission_group_id = $2::uuid", issuer, group).Scan(&enabled))
	return enabled
}
