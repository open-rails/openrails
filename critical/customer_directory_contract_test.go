//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

const hostDirectoryPath = "/directory/scim/v2"
const hostSCIMUserSchema = "urn:ietf:params:scim:schemas:core:2.0:User"

func TestCustomerDirectory(t *testing.T) {
	t.Run("OR-J07-S01/provision-patch-replace-delete-preserves-issuer-subject", func(t *testing.T) {
		w := newStandaloneWorld(t)
		key := w.Merchants["alpha"].DirectoryKey
		id := uuid.NewString()
		input := map[string]any{"schemas": []string{hostSCIMUserSchema}, "externalId": id, "userName": "directory-alice", "displayName": "Directory Alice", "emails": []any{map[string]any{"value": "alice@directory.invalid", "primary": true}}, "active": true}
		status, raw := w.request(t, "POST", hostDirectoryPath+"/Users", key, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var created map[string]any
		require.NoError(t, json.Unmarshal(raw, &created))
		remoteID := created["id"].(string)
		require.NotEmpty(t, remoteID)
		require.Equal(t, id, created["externalId"])
		var token billing.CustomerToken
		w.command(t, map[string]any{"Op": "external-user-token", "Merchant": "alpha", "ID": id}, &token)
		require.NotEmpty(t, token.AccessToken)
		status, raw = w.request(t, "GET", "/v1/me", token.AccessToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		customer, err := w.alpha.Customers().Get(t.Context(), billing.CustomerID(uuid.MustParse(id)))
		require.NoError(t, err)
		require.NotNil(t, customer.Contact)
		require.Equal(t, "Directory Alice", *customer.Contact.Name)
		require.Equal(t, "alice@directory.invalid", *customer.Contact.Email)
		patch := map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"}, "Operations": []any{map[string]any{"op": "replace", "path": "displayName", "value": "Alice Renamed"}, map[string]any{"op": "replace", "path": "emails", "value": []any{map[string]any{"value": "renamed@directory.invalid", "primary": true}}}}}
		status, raw = w.request(t, "PATCH", hostDirectoryPath+"/Users/"+remoteID, key, patch)
		require.Equal(t, http.StatusOK, status, string(raw))
		customer, err = w.alpha.Customers().Get(t.Context(), billing.CustomerID(uuid.MustParse(id)))
		require.NoError(t, err)
		require.Equal(t, id, customer.ID.String())
		require.Equal(t, "Alice Renamed", *customer.Contact.Name)
		require.Equal(t, "renamed@directory.invalid", *customer.Contact.Email)
		status, raw = w.request(t, "GET", hostDirectoryPath+"/Users?filter="+url.QueryEscape(`externalId eq "`+id+`"`), key, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), `"totalResults":1`)
		require.Contains(t, string(raw), remoteID)
		// A failed multi-operation patch is atomic; an earlier valid change cannot leak.
		bad := map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"}, "Operations": []any{map[string]any{"op": "replace", "path": "displayName", "value": "Must Roll Back"}, map[string]any{"op": "replace", "path": "id", "value": "new-owner"}}}
		status, raw = w.request(t, "PATCH", hostDirectoryPath+"/Users/"+remoteID, key, bad)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		status, raw = w.request(t, "GET", hostDirectoryPath+"/Users/"+remoteID, key, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), "Alice Renamed")
		require.NotContains(t, string(raw), "Must Roll Back")
		// Another merchant, even with a provisioner, cannot read the source resource.
		status, raw = w.request(t, "GET", hostDirectoryPath+"/Users/"+remoteID, w.Merchants["beta"].DirectoryKey, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		input["displayName"] = "Replacement"
		delete(input, "emails")
		status, raw = w.request(t, "PUT", hostDirectoryPath+"/Users/"+remoteID, key, input)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NotContains(t, string(raw), "renamed@directory.invalid")
		status, raw = w.request(t, "DELETE", hostDirectoryPath+"/Users/"+remoteID, key, nil)
		require.Equal(t, http.StatusNoContent, status, string(raw))
		status, raw = w.request(t, "GET", hostDirectoryPath+"/Users/"+remoteID, key, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		customer, err = w.alpha.Customers().Get(t.Context(), billing.CustomerID(uuid.MustParse(id)))
		require.NoError(t, err)
		require.Equal(t, id, customer.ID.String())
		require.Nil(t, customer.Contact)
	})
	t.Run("OR-J07-S02/replay-and-other-issuer-stay-distinct", func(t *testing.T) {
		w := newStandaloneWorld(t)
		alpha := w.Merchants["alpha"]
		var other iam.APIKeyCreated
		w.command(t, map[string]any{"Op": "new-directory", "Merchant": alpha.ID.String(), "ID": "https://second-issuer.critical.invalid"}, &other)
		id := uuid.NewString()
		input := map[string]any{"schemas": []string{hostSCIMUserSchema}, "externalId": id, "userName": "same-name", "displayName": "First Issuer", "emails": []any{map[string]any{"value": "same@directory.invalid"}}}
		status, raw := w.request(t, "POST", hostDirectoryPath+"/Users", alpha.DirectoryKey, input)
		require.Equal(t, 201, status, string(raw))
		var first map[string]any
		require.NoError(t, json.Unmarshal(raw, &first))
		status, raw = w.request(t, "POST", hostDirectoryPath+"/Users", alpha.DirectoryKey, input)
		require.Equal(t, 409, status, string(raw))
		require.Contains(t, string(raw), "uniqueness")
		input["displayName"] = "Second Issuer"
		status, raw = w.request(t, "POST", hostDirectoryPath+"/Users", other.Secret, input)
		require.Equal(t, 201, status, string(raw))
		var second map[string]any
		require.NoError(t, json.Unmarshal(raw, &second))
		require.NotEqual(t, first["id"], second["id"])
		status, raw = w.request(t, "GET", hostDirectoryPath+"/Users/"+first["id"].(string), other.Secret, nil)
		require.Equal(t, 404, status, string(raw))
		for _, row := range []struct{ key, name string }{{alpha.DirectoryKey, "First Issuer"}, {other.Secret, "Second Issuer"}} {
			status, raw = w.request(t, "GET", hostDirectoryPath+"/Users?filter="+url.QueryEscape(`externalId eq "`+id+`"`), row.key, nil)
			require.Equal(t, 200, status, string(raw))
			require.Contains(t, string(raw), `"totalResults":1`)
			require.Contains(t, string(raw), row.name)
		}
		// Bulk reports each item's result instead of turning a duplicate into success.
		bulk := map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:BulkRequest"}, "Operations": []any{map[string]any{"method": "POST", "path": "/Users", "bulkId": "duplicate", "data": input}, map[string]any{"method": "POST", "path": "/Users", "bulkId": "new", "data": map[string]any{"schemas": []string{hostSCIMUserSchema}, "externalId": uuid.NewString(), "userName": "another"}}}}
		status, raw = w.request(t, "POST", hostDirectoryPath+"/Bulk", alpha.DirectoryKey, bulk)
		require.Equal(t, 200, status, string(raw))
		require.Contains(t, string(raw), `"status":"409"`)
		require.Contains(t, string(raw), `"status":"201"`)
	})
	t.Run("OR-J07-S03/revocation-and-wrong-authority-stop-directory-writes", func(t *testing.T) {
		w := newStandaloneWorld(t)
		alpha := w.Merchants["alpha"]
		id := uuid.NewString()
		input := map[string]any{"schemas": []string{hostSCIMUserSchema}, "externalId": id, "userName": "revocation-sentinel", "displayName": "Preserved"}
		status, raw := w.request(t, "POST", hostDirectoryPath+"/Users", alpha.DirectoryKey, input)
		require.Equal(t, 201, status, string(raw))
		var user map[string]any
		require.NoError(t, json.Unmarshal(raw, &user))
		for _, key := range []string{alpha.Key, w.AliceToken, ""} {
			status, raw = w.request(t, "PUT", hostDirectoryPath+"/Users/"+user["id"].(string), key, map[string]any{"externalId": id, "userName": "overwritten"})
			require.Contains(t, []int{401, 403}, status, string(raw))
		}
		var revoked bool
		w.command(t, map[string]any{"Op": "revoke-directory-key", "Merchant": alpha.ID.String(), "ID": alpha.DirectoryKeyID}, &revoked)
		require.True(t, revoked)
		status, raw = w.request(t, "DELETE", hostDirectoryPath+"/Users/"+user["id"].(string), alpha.DirectoryKey, nil)
		require.Equal(t, 401, status, string(raw))
		// A replacement issuer-bound key sees the same resource after denied mutations.
		var token billing.CustomerToken
		w.command(t, map[string]any{"Op": "external-user-token", "Merchant": "alpha", "ID": id}, &token)
		require.NotEmpty(t, token.AccessToken)
		status, raw = w.request(t, "GET", "/v1/me", token.AccessToken, nil)
		require.Equal(t, 200, status, string(raw))
		customer, err := w.alpha.Customers().Get(t.Context(), billing.CustomerID(uuid.MustParse(id)))
		require.NoError(t, err)
		require.NotNil(t, customer.Contact)
		require.Equal(t, "Preserved", *customer.Contact.Name)
	})
	t.Run("OR-J07-S10/a-search-finds-the-merchants-customers-past-people-who-are-not", func(t *testing.T) {
		a := newAuthorityWorld(t)
		prefix := "lookalike" + uuid.NewString()[:8]
		user := func(name string) iam.User {
			t.Helper()
			u, err := a.auth.Users().Create(t.Context(), iam.NewUser{Email: name + "@example.com", Username: name, Password: authtest.Password, EmailVerified: true})
			require.NoError(t, err)
			return u
		}
		// The directory answers in creation order: a dozen people who are no
		// customer of alpha match first.
		for i := range 12 {
			user(fmt.Sprintf("%sp%02d", prefix, i))
		}
		buyer := billing.CustomerID(uuid.MustParse(user(prefix + "buyer").ID))
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: buyer, Currency: walletUnit, Amount: decCredits(1000), Source: "host", SourceID: "searched-customer"}})
		require.NoError(t, err)
		for _, client := range []*openrails.Client{a.alpha, a.alphaRemote} {
			found, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), client, "ListCustomers", billing.CustomerListParams{Search: prefix, PageRequest: billing.PageRequest{Limit: 10}})
			require.NoError(t, err)
			require.Len(t, found.Items, 1, "the one customer among the directory's matches")
			require.Equal(t, buyer, found.Items[0].ID)
			require.NotNil(t, found.Items[0].Contact)
			require.Equal(t, prefix+"buyer", *found.Items[0].Contact.Username)
		}
	})
	t.Run("OR-J07-S11/a-kept-search-lists-the-exact-match-first-then-the-newest", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) { w.deps.UserInfo = nil })
		named := map[billing.CustomerID]string{}
		for _, name := range []string{"joanne", "ann", "annabel", "hannah"} {
			named[keptCustomer(t, a, name)] = name
		}
		for limit, want := range map[int][]string{10: {"ann", "hannah", "annabel", "joanne"}, 2: {"ann", "hannah"}} {
			found, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), a.alpha, "ListCustomers", billing.CustomerListParams{Search: "ann", PageRequest: billing.PageRequest{Limit: limit}})
			require.NoError(t, err)
			var got []string
			for _, c := range found.Items {
				got = append(got, named[c.ID])
			}
			require.Equal(t, want, got, "the username it is first, then the newest")
		}

		member := keptCustomer(t, a, "first-directory-needle")
		nonmember := keptCustomer(t, a, "second-directory-needle")
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "directory-member", DisplayName: "Directory member", Entitlements: []string{"directory:member"},
		})
		require.NoError(t, err)
		_, err = a.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{
			{CustomerID: member, ProductID: product.ID, Hours: ptr(24), Reason: billing.GrantReasonComp},
		}, openrails.WithIdempotencyKey("directory-member"))
		require.NoError(t, err)
		for _, client := range []*openrails.Client{a.alpha, a.alphaRemote} {
			for _, tt := range []struct {
				search  string
				members bool
				want    billing.CustomerID
			}{
				{members: true, want: member},
				{search: "directory-needle", want: nonmember},
				{search: "directory-needle", members: true, want: member},
			} {
				var got []billing.CustomerID
				for customer, err := range client.Customers().List(t.Context(), billing.CustomerListParams{
					Search: tt.search, Members: tt.members, PageRequest: billing.PageRequest{Limit: 1},
				}) {
					require.NoError(t, err)
					got = append(got, customer.ID)
				}
				require.Equal(t, []billing.CustomerID{tt.want}, got, "search %q, members %t", tt.search, tt.members)
			}
		}

		customers := pgx.Identifier{a.schema, "customers"}.Sanitize()
		contacts := pgx.Identifier{a.schema, "customer_contacts"}.Sanitize()
		_, err = a.pool.Exec(t.Context(), "WITH crowd AS (INSERT INTO "+customers+
			" (merchant_id) SELECT $1::uuid FROM generate_series(1, 5001) RETURNING merchant_id, id) "+
			"INSERT INTO "+contacts+" (merchant_id, customer_id, email) SELECT merchant_id, id, 'crowd@directory.invalid' FROM crowd",
			a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		_, err = invoke[*billing.ListPage[billing.Customer]](t.Context(), a.alphaRemote, "ListCustomers", billing.CustomerListParams{
			Search: "crowd@directory.invalid", Members: true, PageRequest: billing.PageRequest{Limit: 1},
		})
		refused := requireCode(t, err, billing.CodeInvalidParam)
		require.Equal(t, "search", deref(refused.Param))
		require.Contains(t, refused.Message, "narrow the search")
	})
	t.Run("OR-J07-S35/list-cursors-keep-the-emitted-rank-after-contact-loss", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) { w.deps.UserInfo = nil })
		second := keptCustomer(t, a, "next-page")
		first := keptCustomer(t, a, "first-page")
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "directory-paging", DisplayName: "Directory paging", Entitlements: []string{"directory:paging"},
		})
		require.NoError(t, err)
		_, err = a.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{
			{CustomerID: first, ProductID: product.ID, Hours: ptr(24), Reason: billing.GrantReasonComp},
			{CustomerID: second, ProductID: product.ID, Hours: ptr(24), Reason: billing.GrantReasonComp},
		}, openrails.WithIdempotencyKey("directory-paging"))
		require.NoError(t, err)

		cursors := make(map[bool]string)
		for _, members := range []bool{false, true} {
			page, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), a.alphaRemote, "ListCustomers", billing.CustomerListParams{
				Members: members, PageRequest: billing.PageRequest{Limit: 1},
			})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, first, page.Items[0].ID)
			require.NotEmpty(t, page.Next)
			cursors[members] = page.Next
		}

		contacts := pgx.Identifier{a.schema, "customer_contacts"}.Sanitize()
		_, err = a.pool.Exec(t.Context(), "UPDATE "+contacts+" SET email = NULL, user_name = NULL, display_name = NULL WHERE merchant_id = $1 AND customer_id = $2",
			a.alpha.MerchantID().UUID(), first.UUID())
		require.NoError(t, err)
		for _, members := range []bool{false, true} {
			page, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), a.alphaRemote, "ListCustomers", billing.CustomerListParams{
				Members: members, PageRequest: billing.PageRequest{Limit: 1, Cursor: cursors[members]},
			})
			require.NoError(t, err)
			require.Len(t, page.Items, 1, "members %t", members)
			require.Equal(t, second, page.Items[0].ID, "members %t", members)
		}
	})
	t.Run("OR-J07-S36/large-search-matches-the-authoritative-contact", func(t *testing.T) {
		w := newStandaloneWorld(t)
		alice := billing.CustomerID(uuid.MustParse(w.AliceID))
		const query = "asserted-contact@directory.invalid"
		var asserted billing.CustomerToken
		w.command(t, map[string]string{"Op": "customer-token", "Merchant": "alpha", "ID": w.AliceID, "Email": query}, &asserted)
		status, raw := w.request(t, http.MethodGet, "/v1/me", asserted.AccessToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		search := func() []billing.Customer {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), w.alpha, "ListCustomers", billing.CustomerListParams{
				Search: query, PageRequest: billing.PageRequest{Limit: 1},
			})
			require.NoError(t, err)
			return page.Items
		}
		found := search()
		require.Len(t, found, 1)
		require.Equal(t, alice, found[0].ID)

		var native struct{ Value string }
		w.command(t, map[string]string{"Op": "native-customer-token", "Merchant": "alpha", "Account": "alice"}, &native)
		status, raw = w.request(t, http.MethodGet, "/v1/me", native.Value, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Empty(t, search(), "small directory search")

		customers := pgx.Identifier{w.schema, "customers"}.Sanitize()
		_, err := w.pool.Exec(t.Context(), "INSERT INTO "+customers+" (merchant_id) SELECT $1::uuid FROM generate_series(1, 5001)", w.alpha.MerchantID().UUID())
		require.NoError(t, err)
		require.Empty(t, search(), "large directory search")
	})
	t.Run("OR-J07-S12/a-customer-tokens-verified-email-is-its-kept-contact-and-its-receipts-address", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail), func(w *world) {
			w.deps.UserInfo = nil
		})
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		status, raw := a.request(t, http.MethodGet, "/v1/me", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		customer, err := a.alpha.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.NotNil(t, customer.Contact, "the token's claims are the customer's contact")
		require.Equal(t, a.alice.Email, deref(customer.Contact.Email))
		require.Equal(t, a.alice.Username, deref(customer.Contact.Username))
		paidExternally(t, a, alice, messageSale(t, a), "claimed-receipt")
		startFleet(t, a.world)
		receipt := sentAbout(t, a, mail, receiptEvent, "Your receipt from Alpha")
		require.Equal(t, alice.String(), receipt.To.UserID)
		require.Equal(t, a.alice.Email, receipt.To.Email)
	})
	t.Run("OR-J07-S24/an-erasure-tombstones-a-contact-never-kept-and-clears-the-customers-billing-details", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		merchant := a.alpha.MerchantID().UUID()
		customer, method := uuid.New(), uuid.New()
		table := func(name string) string { return pgx.Identifier{a.schema, name}.Sanitize() }
		// OpenRails never kept this customer's contact; the merchant invoices
		// its accounts payable, and its card carries the holder's details.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+table("customers")+`
			(merchant_id, id, invoice_collection_method, invoice_net_terms_days, invoice_billing_contacts)
			VALUES ($1, $2, 'send_invoice', 30, '[{"name":"Accounts payable","email":"ap@customer.invalid"}]')`, merchant, customer)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+table("payment_methods")+`
			(merchant_id, id, customer_id, rail, psp_id, custodian, card_vault_id, charge_via, status, rail_method_ref, billing_details)
			SELECT $1, $2, $3, 'stripe', c.psp_id, c.kind, c.id, 'pan_proxy', 'active', 'pm_erased_holder', '{"name":"Card Holder","email":"holder@customer.invalid"}'
			FROM `+table("card_vaults")+` c WHERE c.merchant_id = $1 AND c.psp_id = $4`, merchant, method, customer, psp.ID.UUID())
		require.NoError(t, err)

		{
			_, err := a.alpha.Customers().Delete(t.Context(), billing.CustomerID(customer))
			require.NoError(t, err)
		}
		var contacts, details bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT c.invoice_billing_contacts IS NULL, m.billing_details IS NULL FROM "+table("customers")+" c JOIN "+
			table("payment_methods")+" m ON m.merchant_id = c.merchant_id AND m.customer_id = c.id WHERE c.merchant_id = $1 AND c.id = $2",
			merchant, customer).Scan(&contacts, &details))
		require.True(t, contacts, "the invoice profile's contacts are erased")
		require.True(t, details, "the card's billing details are erased")
		// A book reporting a contact afterwards restores nothing.
		declareContact(t, a.alpha, billing.CustomerID(customer), "late-report", "late@directory.invalid")
		read, err := a.alpha.Customers().Get(t.Context(), billing.CustomerID(customer))
		require.NoError(t, err)
		require.True(t, read.Contact == nil || read.Contact.Email == nil && read.Contact.Username == nil, "an erased customer keeps no contact: %+v", read.Contact)

		// Imports keep only their refs: a record linked to the customer, and
		// one still unmatched that names its kept email in another case.
		imported := billing.CustomerID(uuid.New())
		declareContact(t, a.alpha, imported, "imported", "Imported@Directory.invalid")
		linked, unmatched, other := importedCopies(t, a.world, imported.UUID(), "imported@directory.invalid")
		{
			_, err := a.alpha.Customers().Delete(t.Context(), imported)
			require.NoError(t, err)
		}
		requireRefsOnly(t, a.world, linked, unmatched)
		facts, data := importedCopy(t, a.world, other)
		require.Contains(t, facts, "name", "another person's record keeps its facts")
		require.Contains(t, data, "evidence")
	})
	t.Run("OR-J07-S13/token-claims-never-undo-an-imports-report-or-an-erasure", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail), func(w *world) {
			w.deps.UserInfo = nil
		})
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		signedIn := func(token string) *billing.CustomerContact {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/me", token, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			customer, err := a.alpha.Customers().Get(t.Context(), alice)
			require.NoError(t, err)
			return customer.Contact
		}
		unverified := a.signedToken(t, func(_ map[string]any, claims map[string]any) {
			claims["email"], claims["email_verified"], claims["username"] = "unverified@claims.invalid", false, "alice-claimed"
		})
		contact := signedIn(unverified)
		require.NotNil(t, contact)
		require.Nil(t, contact.Email, "an unverified email is never kept")
		require.Equal(t, "alice-claimed", deref(contact.Username))
		contact = signedIn(a.aliceToken)
		require.Equal(t, a.alice.Email, deref(contact.Email), "undated claims replace undated claims")
		require.Equal(t, a.alice.Username, deref(contact.Username))
		declareContact(t, a.alpha, alice, "alice-directory", "alice@directory.invalid")
		contact = signedIn(a.aliceToken)
		require.Equal(t, "alice@directory.invalid", deref(contact.Email), "undated claims never replace an import's dated report")
		require.Equal(t, "alice-directory", deref(contact.Username))
		{
			_, err := a.alpha.Customers().Delete(t.Context(), alice)
			require.NoError(t, err)
		}
		contact = signedIn(a.aliceToken)
		require.True(t, contact == nil || contact.Email == nil && contact.Username == nil, "claims restore no erased contact: %+v", contact)
		declareContact(t, a.alpha, alice, "alice-again", "alice@again.invalid")
		contact = signedIn(a.aliceToken)
		require.True(t, contact == nil || contact.Email == nil && contact.Username == nil, "nor does a later import: %+v", contact)
		paidExternally(t, a, alice, messageSale(t, a), "erased-claims-receipt")
		startFleet(t, a.world)
		messageJobsSettled(t, a.world, -1)
		require.Empty(t, mail.all(), "an erased contact receives nothing")
	})
	t.Run("OR-J07-S14/an-asserted-customers-verified-email-is-its-contact-on-a-standalone-server", func(t *testing.T) {
		w := newStandaloneWorld(t)
		alpha := w.Merchants["alpha"]
		status, raw := w.request(t, http.MethodGet, "/v1/me", alpha.CustomerToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		customer, err := w.alpha.Customers().Get(t.Context(), alpha.CustomerID)
		require.NoError(t, err)
		require.NotNil(t, customer.Contact, "the merchant's own customer, whose claims AuthKit keeps under the asserting application")
		require.Equal(t, "alpha@critical.invalid", deref(customer.Contact.Email))
		found, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), w.alpha, "ListCustomers", billing.CustomerListParams{Search: "alpha@critical.invalid"})
		require.NoError(t, err)
		require.Len(t, found.Items, 1)
		require.Equal(t, alpha.CustomerID, found.Items[0].ID)
	})
	t.Run("OR-J07-S15/a-servers-account-names-a-merchants-customer-only-once-it-signed-in-there", func(t *testing.T) {
		w := newStandaloneWorld(t)
		alice := billing.CustomerID(uuid.MustParse(w.AliceID))
		bob := billing.CustomerID(uuid.MustParse(w.BobID))
		signIn := func(merchant, account string) {
			t.Helper()
			var native struct {
				Value string `json:"value"`
			}
			w.command(t, map[string]string{"Op": "native-customer-token", "Merchant": merchant, "Account": account}, &native)
			status, raw := w.request(t, http.MethodGet, "/v1/me", native.Value, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		// Beta's staff make a customer of Alice, who never signed in there.
		settings := billing.UpdateCustomerParams{Reason: "credit line", CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: decUSD(5_000_000)}}}
		_, err := w.beta.Customers().Update(t.Context(), alice, settings)
		require.NoError(t, err)
		made, err := w.beta.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.Nil(t, made.Contact, "a customer a merchant made names no account")
		require.Equal(t, settings.CreditLimits, made.Settings.CreditLimits, "its settings stand")
		// Alice signs in at alpha herself: alpha reads her account.
		signIn("alpha", "alice")
		own, err := w.alpha.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.NotNil(t, own.Contact, "a customer who signed in here is named by its account")
		username, email := deref(own.Contact.Username), deref(own.Contact.Email)
		require.NotEmpty(t, username)
		require.NotEmpty(t, email)
		for _, query := range []string{username, email} {
			found, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), w.beta, "ListCustomers", billing.CustomerListParams{Search: query})
			require.NoError(t, err)
			require.Empty(t, found.Items, "beta's search finds no account that never signed in there")
		}
		made, err = w.beta.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.Nil(t, made.Contact, "a sign-in elsewhere names her to no other merchant")
		// Alpha's backend asserts the id of Bob, who signed in at beta: alpha's
		// own customer, never his account.
		signIn("beta", "bob")
		his, err := w.beta.Customers().Get(t.Context(), bob)
		require.NoError(t, err)
		require.NotNil(t, his.Contact)
		var asserted billing.CustomerToken
		w.command(t, map[string]any{"Op": "customer-token", "Merchant": "alpha", "ID": w.BobID}, &asserted)
		status, raw := w.request(t, http.MethodGet, "/v1/me", asserted.AccessToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		named, err := w.alpha.Customers().Get(t.Context(), bob)
		require.NoError(t, err)
		if named.Contact != nil {
			require.NotEqual(t, deref(his.Contact.Username), deref(named.Contact.Username), "an assertion is not the account's own sign-in")
			require.NotEqual(t, deref(his.Contact.Email), deref(named.Contact.Email), "an assertion is not the account's own sign-in")
		}
		// Alice signs in at beta herself: the customer beta made is now hers to name.
		signIn("beta", "alice")
		made, err = w.beta.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.NotNil(t, made.Contact)
		require.Equal(t, username, deref(made.Contact.Username))
		require.Equal(t, email, deref(made.Contact.Email))
		require.Equal(t, settings.CreditLimits, made.Settings.CreditLimits)
		found, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), w.beta, "ListCustomers", billing.CustomerListParams{Search: username})
		require.NoError(t, err)
		require.Len(t, found.Items, 1)
		require.Equal(t, alice, found.Items[0].ID)
	})
	t.Run("OR-J07-S23/the-hosted-portal-lists-only-merchants-where-the-account-signed-in", func(t *testing.T) {
		w := newStandaloneWorld(t)
		alice := billing.CustomerID(uuid.MustParse(w.AliceID))
		portal := func(subject string) []string {
			t.Helper()
			var refs []billing.MerchantRef
			w.command(t, map[string]any{"Op": "host-merchants-for-subject", "ID": subject}, &refs)
			slugs := []string{}
			for _, ref := range refs {
				slugs = append(slugs, ref.Slug)
			}
			return slugs
		}
		signIn := func(merchant, account string) {
			t.Helper()
			var native struct {
				Value string `json:"value"`
			}
			w.command(t, map[string]string{"Op": "native-customer-token", "Merchant": merchant, "Account": account}, &native)
			status, raw := w.request(t, http.MethodGet, "/v1/me", native.Value, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		// Beta's staff make a customer under Alice's id; alpha's backend
		// asserts Bob's.
		_, err := w.beta.Customers().Update(t.Context(), alice, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		var asserted billing.CustomerToken
		w.command(t, map[string]any{"Op": "customer-token", "Merchant": "alpha", "ID": w.BobID}, &asserted)
		status, raw := w.request(t, http.MethodGet, "/v1/me", asserted.AccessToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Empty(t, portal(w.AliceID), "a merchant puts itself in no one's portal")
		require.Empty(t, portal(w.BobID), "an assertion is not the account's own sign-in")
		signIn("alpha", "alice")
		require.Equal(t, []string{"alpha"}, portal(w.AliceID))
		signIn("beta", "alice")
		require.Equal(t, []string{"alpha", "beta"}, portal(w.AliceID), "once she signs in there, beta is hers")
	})
	t.Run("OR-J07-S16/a-live-directory-names-the-customers-it-holds-and-the-merchants-copy-the-rest", func(t *testing.T) {
		a := newAuthorityWorld(t)
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		carol := billing.CustomerID(uuid.New()) // the merchant's customer, in no directory
		tag := uuid.NewString()[:8]
		for _, id := range []billing.CustomerID{carol, alice} {
			_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: id, Currency: walletUnit, Amount: decCredits(1000), Source: "host", SourceID: "declared-" + id.String()}})
			require.NoError(t, err)
		}
		declareContact(t, a.alpha, carol, "carol-"+tag, "carol-"+tag+"@declared.invalid")
		declareContact(t, a.alpha, alice, "stale-"+tag, "stale-"+tag+"@declared.invalid")
		declareContact(t, a.beta, billing.CustomerID(uuid.New()), "foreign-"+tag, "foreign-"+tag+"@declared.invalid")
		for _, client := range []*openrails.Client{a.alpha, a.alphaRemote} {
			named, err := client.Customers().Get(t.Context(), carol)
			require.NoError(t, err)
			require.NotNil(t, named.Contact, "no directory holds her: the merchant's copy names her")
			require.Equal(t, "carol-"+tag, deref(named.Contact.Username))
			require.Equal(t, "carol-"+tag+"@declared.invalid", deref(named.Contact.Email))
			live, err := client.Customers().Get(t.Context(), alice)
			require.NoError(t, err)
			require.NotNil(t, live.Contact)
			require.Equal(t, a.alice.Username, deref(live.Contact.Username), "the host's directory wins over the copy")
			list, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), client, "ListCustomers", billing.CustomerListParams{IDs: []billing.CustomerID{alice, carol}})
			require.NoError(t, err)
			require.Len(t, list.Items, 2)
			for _, c := range list.Items {
				require.NotNil(t, c.Contact, "every list row is named")
			}
			for query, want := range map[string][]billing.CustomerID{"carol-" + tag: {carol}, "carol-" + tag + "@declared.invalid": {carol}, "stale-" + tag: nil, a.alice.Username: {alice}} {
				found, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), client, "ListCustomers", billing.CustomerListParams{Search: query})
				require.NoError(t, err)
				var got []billing.CustomerID
				for _, c := range found.Items {
					got = append(got, c.ID)
				}
				require.Equal(t, want, got, "search %q", query)
			}
			found, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), client, "ListCustomers", billing.CustomerListParams{
				Search: tag + "@declared.invalid", PageRequest: billing.PageRequest{Limit: 1},
			})
			require.NoError(t, err)
			require.Len(t, found.Items, 1, "the stale contact cannot displace an older authoritative match")
			require.Equal(t, carol, found.Items[0].ID)
		}
	})
	t.Run("OR-J07-S17/a-servers-copy-names-only-the-merchants-own-declared-customer", func(t *testing.T) {
		w := newStandaloneWorld(t)
		alice := billing.CustomerID(uuid.MustParse(w.AliceID))
		signIn := func(merchant, account string) {
			t.Helper()
			var native struct {
				Value string `json:"value"`
			}
			w.command(t, map[string]string{"Op": "native-customer-token", "Merchant": merchant, "Account": account}, &native)
			status, raw := w.request(t, http.MethodGet, "/v1/me", native.Value, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		search := func(client *openrails.Client, query string) []billing.Customer {
			t.Helper()
			found, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), client, "ListCustomers", billing.CustomerListParams{Search: query})
			require.NoError(t, err)
			return found.Items
		}
		// Both merchants make a customer of Alice, who signed in at neither;
		// beta declares her contact, in words her account's hold none of.
		record := "beta-own-record-" + uuid.NewString()[:8]
		settings := billing.UpdateCustomerParams{Reason: "credit line", CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: decUSD(5_000_000)}}}
		for _, client := range []*openrails.Client{w.alpha, w.beta} {
			_, err := client.Customers().Update(t.Context(), alice, settings)
			require.NoError(t, err)
		}
		declareContact(t, w.beta, alice, record, record+"@beta.invalid")
		declared, err := w.beta.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.NotNil(t, declared.Contact, "beta's own declaration names its customer")
		require.Equal(t, record, deref(declared.Contact.Username))
		require.Len(t, search(w.beta, record), 1)
		other, err := w.alpha.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.Nil(t, other.Contact, "beta's declaration names her to no other merchant")
		require.Empty(t, search(w.alpha, record))
		// Her sign-in at alpha names her account there, and still not at beta.
		signIn("alpha", "alice")
		own, err := w.alpha.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.NotNil(t, own.Contact)
		username, email := deref(own.Contact.Username), deref(own.Contact.Email)
		require.NotEmpty(t, username)
		require.NotEmpty(t, email)
		declared, err = w.beta.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.Equal(t, record, deref(declared.Contact.Username), "the copy never stands in with her account")
		for _, query := range []string{username, email} {
			require.Empty(t, search(w.beta, query), "beta finds no account that never signed in there")
		}
		// Her own sign-in at beta: her account wins over the declared copy.
		signIn("beta", "alice")
		hers, err := w.beta.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.Equal(t, username, deref(hers.Contact.Username))
		require.Equal(t, email, deref(hers.Contact.Email))
		require.Empty(t, search(w.beta, record), "a copy her account replaced finds her no more")
	})
	t.Run("OR-J07-S25/the-notifier-reads-the-live-directories-and-keeps-only-its-own-contacts", func(t *testing.T) {
		t.Run("embedded", func(t *testing.T) {
			// Alice is the host directory's; Bob only a book declares.
			mail := &alertMailbox{}
			a, _ := newPaymentWorld(t, withDirectEmail(t, mail))
			alice, bob := customerOf(a.alice), keptCustomer(t, a, "kept-bob")
			lines := messageSale(t, a)
			paidExternally(t, a, alice, lines, "notifier-alice")
			paidExternally(t, a, bob, lines, "notifier-bob")
			startFleet(t, a.world)
			messageJobsSettled(t, a.world, 2)
			eventually(t, func() bool {
				return len(mail.to(a.alice.Email)) == 1 && len(mail.to("kept-bob@directory.invalid")) == 1
			}, 20*time.Second, 20*time.Millisecond, "the notifier sends to both the host directory and kept contacts")
			require.Len(t, mail.to(a.alice.Email), 1, "the notifier sends to the address the host's directory holds")
			require.Len(t, mail.to("kept-bob@directory.invalid"), 1, "and to the one its own contacts keep")
			require.Equal(t, []uuid.UUID{bob.UUID()}, notifierContacts(t, a.pool, a.schema, a.alpha.MerchantID()), "it keeps only what no live directory names")
			var columns int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM information_schema.columns WHERE table_schema = $1 AND table_name = 'customers' AND column_name LIKE 'contact%'",
				a.schema).Scan(&columns))
			require.Zero(t, columns, "the customer row holds no contact")
		})
		t.Run("standalone", func(t *testing.T) {
			// A merchant's system pushes its user over SCIM to the server's
			// directory: the notifier reads it there and copies nothing.
			w := newStandaloneWorld(t)
			id := uuid.NewString()
			input := map[string]any{"schemas": []string{hostSCIMUserSchema}, "externalId": id, "userName": "scim-carol", "displayName": "Carol",
				"emails": []any{map[string]any{"value": "carol@directory.invalid", "primary": true}}, "active": true}
			status, raw := w.request(t, "POST", hostDirectoryPath+"/Users", w.Merchants["alpha"].DirectoryKey, input)
			require.Equal(t, http.StatusCreated, status, string(raw))
			var token billing.CustomerToken
			w.command(t, map[string]any{"Op": "external-user-token", "Merchant": "alpha", "ID": id}, &token)
			status, raw = w.request(t, "GET", "/v1/me", token.AccessToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			customer, err := w.alpha.Customers().Get(t.Context(), billing.CustomerID(uuid.MustParse(id)))
			require.NoError(t, err)
			require.NotNil(t, customer.Contact)
			require.Equal(t, "carol@directory.invalid", deref(customer.Contact.Email))
			require.Empty(t, notifierContacts(t, w.pool, w.schema, w.Merchants["alpha"].ID), "the pushed contact stays the directory's")
		})
	})
	t.Run("OR-J07-S26/a-customer-a-publishing-destination-tells-keeps-no-contact-and-a-merchant-that-starts-publishing-forgets-its-own", func(t *testing.T) {
		const one = "https://one.example"
		// The first issuer's customers are told at its endpoint; the host's
		// own, with no directory, are emailed direct.
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			issuerEndpoint(t, w, one)
		})
		published := issuedCustomer(t, a, "published-erin", one)
		bob := keptCustomer(t, a, "direct-bob")
		status, raw := a.request(t, http.MethodGet, "/v1/me", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		erased := keptCustomer(t, a, "erased-carol")
		{
			_, err := a.alpha.Customers().Delete(t.Context(), erased)
			require.NoError(t, err)
		}
		alice := customerOf(a.alice)
		require.ElementsMatch(t, []uuid.UUID{alice.UUID(), bob.UUID(), erased.UUID()}, notifierContacts(t, a.pool, a.schema, a.alpha.MerchantID()),
			"the direct customers' claims and declared contacts are kept, the published one's import is not, and the erasure is marked")
		read, err := a.alpha.Customers().Get(t.Context(), published)
		require.NoError(t, err)
		require.Nil(t, read.Contact, "OpenRails holds no contact of a customer its endpoint tells")

		// The merchant moves every customer to an endpoint. A process loading
		// that configuration forgets nothing (another may still serve the old
		// one and email from the copy): the change, recorded, queues the
		// forget an hour later.
		set := newReplicaSet(t, a.world, 2, func(_ int, cfg *embedded.Config, _ *embedded.Deps) {
			endpoint := httptest.NewServer(http.NotFoundHandler())
			t.Cleanup(endpoint.Close)
			m := cfgMerchant(*cfg, "alpha")
			m.Notifications = &billing.NotificationsConfig{URL: endpoint.URL + "/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: webhook.NewSecret()}}
			setCfgMerchant(cfg, "alpha", m)
		})
		var forget []*rivertype.JobRow
		eventually(t, func() bool {
			forget = jobsOfKind(t, a.world, "openrails.notifier_contacts_forget")
			return len(forget) == 1
		}, 20*time.Second, 20*time.Millisecond, "the recorded change queues one forget")
		require.Greater(t, forget[0].ScheduledAt.Sub(a.clock.Now()), 55*time.Minute, "an hour after the change")
		require.ElementsMatch(t, []uuid.UUID{alice.UUID(), bob.UUID(), erased.UUID()}, notifierContacts(t, a.pool, a.schema, a.alpha.MerchantID()),
			"a load forgets nothing")

		// An hour on, it runs where the change is served, reading it fresh:
		// the contacts go; the erasure's mark stays, so an import cannot
		// restore what was erased.
		second := set.replicas[1]
		second.river = engineRiver(t, second.engine, billingWorkers(2))
		second.river.PeriodicJobs().Clear()
		require.NoError(t, second.engine.Start(t.Context()))
		_, err = second.river.JobRetry(t.Context(), forget[0].ID)
		require.NoError(t, err)
		eventually(t, func() bool {
			kept := notifierContacts(t, a.pool, a.schema, a.alpha.MerchantID())
			return len(kept) == 1 && kept[0] == erased.UUID()
		}, 20*time.Second, 20*time.Millisecond, "only the erasure's mark is kept")
		var values int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "customer_contacts"}.Sanitize()+
			" WHERE merchant_id = $1 AND num_nonnulls(email, display_name, user_name) > 0", a.alpha.MerchantID().UUID()).Scan(&values))
		require.Zero(t, values, "no contact is kept")
	})
	t.Run("OR-J07-S04/an-embedded-host-serves-no-scim-of-its-own", func(t *testing.T) {
		// With or without the host's directory, a customer's contact comes
		// from Deps.UserInfo or the kept copy, never a push to OpenRails.
		for _, profile := range []func(*world){nil, func(w *world) { w.deps.UserInfo = nil }} {
			var a *authorityWorld
			if profile == nil {
				a = newAuthorityWorld(t)
			} else {
				a = newAuthorityWorld(t, profile)
			}
			for _, path := range []string{"/v1/scim/v2/Users", "/v1/provisioning-tokens"} {
				status, raw := a.request(t, "POST", path, a.alphaKey.Secret, map[string]any{"externalId": uuid.NewString(), "userName": "pushed"})
				require.Equal(t, http.StatusNotFound, status, path+": "+string(raw))
			}
		}
	})

}

// importedCopies seeds, under alpha's one book import (landed now unless it
// has one), what a PSP import keeps of a customer: its vault's record, linked
// to customer, and a schedule's still unmatched that names email, each with
// personal facts beside its refs, the provider's copy with a contact and raw
// record, and evidence; and one record of another person.
func importedCopies(t *testing.T, w *world, customer uuid.UUID, email string) (linked, unmatched, other uuid.UUID) {
	t.Helper()
	merchant := w.alpha.MerchantID().UUID()
	table := func(name string) string { return pgx.Identifier{w.schema, name}.Sanitize() }
	var run uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "INSERT INTO "+table("imports")+
		" (merchant_id, kind, status, as_of, imported, updated, skipped, blocked) VALUES ($1, 'book', 'landed', now(), 0, 0, 0, 0)"+
		" ON CONFLICT (merchant_id) WHERE kind = 'book' DO UPDATE SET as_of = imports.as_of RETURNING id", merchant).Scan(&run))
	record := func(kind string, customer *uuid.UUID, state, facts, data string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, w.pool.QueryRow(t.Context(), "INSERT INTO "+table("import_records")+
			" (merchant_id, import_id, kind, source_id, customer_id, state, facts, data) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id",
			merchant, run, kind, "critical-"+uuid.NewString(), customer, state, facts, data).Scan(&id))
		return id
	}
	linked = record("customer", &customer, "linked",
		`{"customer_ref": ["v1"], "billing_id": ["b1"], "email": ["`+email+`"], "name": ["Erased Person"], "mdf.affiliate": ["erased-person"]}`,
		`{"cards": [{"method_ref": "b1", "last4": "4242"}], "remote": [{"customer_vault_id": "v1", "billing_id": "b1", "email": "`+email+`", "raw": {"first_name": "Erased"}}]}`)
	unmatched = record("subscription", nil, "unmatched",
		`{"subscription_ref": ["s1"], "customer_ref": ["v9"], "plan": ["gold"], "email": ["`+email+`"], "name": ["Erased Person"], "metadata.note": ["erased"]}`,
		`{"plan": "gold", "evidence": {"source": "nmi_psp_import", "recurring": {"email": "`+email+`", "first_name": "Erased"}}, "remote": {"rail_subscription_id": "s1", "status": "active", "email": "`+email+`", "username": "erased", "raw": {"x": 1}}}`)
	other = record("subscription", nil, "unmatched",
		`{"subscription_ref": ["s2"], "email": ["someone@else.invalid"], "name": ["Someone Else"]}`,
		`{"evidence": {"recurring": {"email": "someone@else.invalid"}}}`)
	return linked, unmatched, other
}

// importedCopy is an import record's facts and data.
func importedCopy(t *testing.T, w *world, id uuid.UUID) (facts, data map[string]any) {
	t.Helper()
	var rawFacts, rawData []byte
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT facts, data FROM "+pgx.Identifier{w.schema, "import_records"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
		w.alpha.MerchantID().UUID(), id).Scan(&rawFacts, &rawData))
	require.NoError(t, json.Unmarshal(rawFacts, &facts))
	require.NoError(t, json.Unmarshal(rawData, &data))
	return facts, data
}

// requireRefsOnly checks importedCopies' records of an erased customer keep
// only their refs.
func requireRefsOnly(t *testing.T, w *world, linked, unmatched uuid.UUID) {
	t.Helper()
	facts, data := importedCopy(t, w, linked)
	require.Equal(t, map[string]any{"customer_ref": []any{"v1"}, "billing_id": []any{"b1"}}, facts, "no name, email or merchant field")
	require.Equal(t, map[string]any{"cards": []any{map[string]any{"method_ref": "b1", "last4": "4242"}},
		"remote": []any{map[string]any{"customer_vault_id": "v1", "billing_id": "b1"}}}, data, "the vault's copy keeps no contact or raw record")
	requireUnmatchedRefsOnly(t, w, unmatched)
}

func requireUnmatchedRefsOnly(t *testing.T, w *world, unmatched uuid.UUID) {
	t.Helper()
	facts, data := importedCopy(t, w, unmatched)
	require.Equal(t, map[string]any{"subscription_ref": []any{"s1"}, "customer_ref": []any{"v9"}, "plan": []any{"gold"}}, facts)
	require.Equal(t, map[string]any{"plan": "gold", "remote": map[string]any{"rail_subscription_id": "s1", "status": "active"}}, data,
		"no evidence, and the schedule's copy keeps no contact or raw record")
}

// declareContact lands the contact a book declares for customer
// (ImportBilling, DeclaredCustomer.Contact), ensuring the customer; an empty
// value keeps the kept one.
func declareContact(t *testing.T, client *openrails.Client, customer billing.CustomerID, username, email string) {
	t.Helper()
	res, err := client.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: time.Now().UTC(),
		Customers: []billing.DeclaredCustomer{{Customer: customer, Contact: &billing.DeclaredContact{Username: username, Email: email}}}})
	require.NoError(t, err)
	require.Empty(t, res.Reasons, "the book lands the contact")
}

// jobsOfKind lists the world's River jobs of kind.
func jobsOfKind(t *testing.T, w *world, kind string) []*rivertype.JobRow {
	t.Helper()
	client, err := river.NewClient(riverpgxv5.New(w.pool), &river.Config{Schema: w.schema + "_river"})
	require.NoError(t, err)
	jobs, err := client.JobList(t.Context(), river.NewJobListParams().Kinds(kind).First(200))
	require.NoError(t, err)
	return jobs.Jobs
}

// notifierContacts are the customers merchant's notifier keeps a contact for.
func notifierContacts(t *testing.T, pool *pgxpool.Pool, schema string, merchant billing.MerchantID) []uuid.UUID {
	t.Helper()
	rows, err := pool.Query(t.Context(), "SELECT customer_id FROM "+pgx.Identifier{schema, "customer_contacts"}.Sanitize()+" WHERE merchant_id = $1 ORDER BY customer_id", merchant.UUID())
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	return ids
}
