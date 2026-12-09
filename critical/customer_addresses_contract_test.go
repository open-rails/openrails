//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
)

func TestCustomerAddressesContracts(t *testing.T) {
	t.Run("crud-auto-default-set-default-delete-clears-pointer-and-isolation", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		alice := customerOf(a.alice)
		bob := customerOf(a.bob)

		// Initially Alice has no addresses.
		status, raw := a.request(t, http.MethodGet, "/v1/me/addresses", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var list billing.ListPage[billing.CustomerAddress]
		require.NoError(t, json.Unmarshal(raw, &list))
		require.Empty(t, list.Items)
		require.False(t, list.HasMore)
		require.Empty(t, list.Next)

		// Creating Alice's first address automatically sets default_address_id.
		status, raw = a.request(t, http.MethodPost, "/v1/me/addresses", a.aliceToken, billing.CreateCustomerAddressParams{
			Label:         ptr("Home"),
			RecipientName: "Alice Primary",
			Phone:         ptr("+14155551234"),
			Address: billing.PostalAddress{
				Line1:      "100 First St",
				Line2:      "Suite 200",
				City:       "San Francisco",
				State:      "CA",
				PostalCode: "94105",
				Country:    "us",
			},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var first billing.CustomerAddress
		require.NoError(t, json.Unmarshal(raw, &first))
		require.True(t, strings.HasPrefix(first.ID.String(), "adr_"))
		require.Equal(t, alice, first.CustomerID)
		require.NotNil(t, first.Label)
		require.Equal(t, "Home", *first.Label)
		require.Equal(t, "Alice Primary", first.RecipientName)
		require.NotNil(t, first.Phone)
		require.Equal(t, "+14155551234", *first.Phone)
		require.Equal(t, "US", first.Address.Country)
		require.True(t, first.Default, "first saved address auto-sets default")

		// GET /v1/me and GET /v1/customers/{customer_id} both expose default_address_id.
		status, raw = a.request(t, http.MethodGet, "/v1/me", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var me billing.CustomerAccount
		require.NoError(t, json.Unmarshal(raw, &me))
		require.NotNil(t, me.DefaultAddressID)
		require.Equal(t, first.ID, *me.DefaultAddressID)

		cust, err := a.alpha.Customers().Get(ctx, alice)
		require.NoError(t, err)
		require.NotNil(t, cust.DefaultAddressID)
		require.Equal(t, first.ID, *cust.DefaultAddressID)

		// Second address without set_default does NOT change default_address_id.
		second, err := a.alpha.Customers().CreateAddress(ctx, alice, billing.CreateCustomerAddressParams{
			Label:         ptr("Office"),
			RecipientName: "Alice Work",
			Address:       billing.PostalAddress{Line1: "200 Market St", City: "San Francisco", State: "CA", PostalCode: "94103", Country: "US"},
		})
		require.NoError(t, err)
		require.False(t, second.Default)

		// Third address WITH set_default: true promotes it immediately.
		third, err := a.alpha.Customers().CreateAddress(ctx, alice, billing.CreateCustomerAddressParams{
			Label:         ptr("Parents"),
			RecipientName: "Alice Family",
			Address:       billing.PostalAddress{Line1: "300 Pine St", Country: "CA"},
			SetDefault:    true,
		})
		require.NoError(t, err)
		require.True(t, third.Default)

		// List via /v1/me/addresses reports creation order with third.Default == true.
		status, raw = a.request(t, http.MethodGet, "/v1/me/addresses", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &list))
		require.Len(t, list.Items, 3)
		require.False(t, list.HasMore)
		require.Empty(t, list.Next)
		require.Equal(t, first.ID, list.Items[0].ID)
		require.False(t, list.Items[0].Default)
		require.Equal(t, second.ID, list.Items[1].ID)
		require.False(t, list.Items[1].Default)
		require.Equal(t, third.ID, list.Items[2].ID)
		require.True(t, list.Items[2].Default)

		// PATCH /v1/me/addresses/{id} with set_default: true switches default to second.
		status, raw = a.request(t, http.MethodPatch, "/v1/me/addresses/"+second.ID.String(), a.aliceToken, billing.UpdateCustomerAddressParams{
			SetDefault: ptr(true),
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		var promoted billing.CustomerAddress
		require.NoError(t, json.Unmarshal(raw, &promoted))
		require.Equal(t, second.ID, promoted.ID)
		require.True(t, promoted.Default)

		// PATCH updates fields, clears optional label with null, and promotes first via set_default: true.
		status, raw = a.request(t, http.MethodPatch, "/v1/me/addresses/"+first.ID.String(), a.aliceToken, billing.UpdateCustomerAddressParams{
			Label:         catalog.Null[string](),
			RecipientName: ptr("Alice Updated"),
			SetDefault:    ptr(true),
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		var updated billing.CustomerAddress
		require.NoError(t, json.Unmarshal(raw, &updated))
		require.Nil(t, updated.Label)
		require.Equal(t, "Alice Updated", updated.RecipientName)
		require.True(t, updated.Default)

		// Staff SDK GetAddress + UpdateAddress(set_default) + ListAddresses work identically.
		gotStaff, err := a.alpha.Customers().GetAddress(ctx, alice, first.ID)
		require.NoError(t, err)
		require.Equal(t, "Alice Updated", gotStaff.RecipientName)
		require.True(t, gotStaff.Default)

		promotedStaff, err := a.alpha.Customers().UpdateAddress(ctx, alice, third.ID, billing.UpdateCustomerAddressParams{
			SetDefault: ptr(true),
		})
		require.NoError(t, err)
		require.True(t, promotedStaff.Default)

		// Cross-customer isolation: Bob cannot read, update, or delete Alice's address.
		for _, tc := range []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/v1/me/addresses/" + third.ID.String(), nil},
			{http.MethodPatch, "/v1/me/addresses/" + third.ID.String(), billing.UpdateCustomerAddressParams{RecipientName: ptr("Mallory")}},
			{http.MethodPatch, "/v1/me/addresses/" + third.ID.String(), billing.UpdateCustomerAddressParams{SetDefault: ptr(true)}},
			{http.MethodDelete, "/v1/me/addresses/" + third.ID.String(), nil},
		} {
			st, b := a.request(t, tc.method, tc.path, a.bobToken, tc.body)
			require.Equal(t, http.StatusNotFound, st, "%s %s: %s", tc.method, tc.path, string(b))
			require.Contains(t, string(b), `"code":"resource_not_found"`)
		}
		// Staff cross-customer isolation: cannot read Alice's address under Bob's customer_id.
		_, err = a.alpha.Customers().GetAddress(ctx, bob, third.ID)
		require.ErrorIs(t, err, billing.ErrNotFound)

		// Deleting the default address clears default_address_id cleanly via ON DELETE SET NULL.
		status, raw = a.request(t, http.MethodDelete, "/v1/me/addresses/"+third.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var del billing.DeleteResult
		require.NoError(t, json.Unmarshal(raw, &del))
		require.True(t, del.Deleted)
		require.Equal(t, third.ID.String(), del.ID)

		cust, err = a.alpha.Customers().Get(ctx, alice)
		require.NoError(t, err)
		require.Nil(t, cust.DefaultAddressID, "deleting default address clears default_address_id")

		var sdkAddrs []billing.CustomerAddress
		for item, err := range a.alpha.Customers().ListAddresses(ctx, alice) {
			require.NoError(t, err)
			sdkAddrs = append(sdkAddrs, item)
		}
		require.Len(t, sdkAddrs, 2)
		require.False(t, sdkAddrs[0].Default)
		require.False(t, sdkAddrs[1].Default)
	})

	t.Run("gdpr-erasure-deletes-addresses-and-clears-default-pointer", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		customer := billing.CustomerID(uuid.New())

		addr1, err := a.alpha.Customers().CreateAddress(ctx, customer, billing.CreateCustomerAddressParams{
			Label:         ptr("Home"),
			RecipientName: "Erase Me",
			Phone:         ptr("+14155550199"),
			Address:       billing.PostalAddress{Line1: "99 Privacy Rd", City: "Berlin", Country: "DE"},
		})
		require.NoError(t, err)
		_, err = a.alpha.Customers().CreateAddress(ctx, customer, billing.CreateCustomerAddressParams{
			Label:         ptr("Backup"),
			RecipientName: "Erase Me Too",
			Address:       billing.PostalAddress{Line1: "100 Privacy Rd", Country: "DE"},
		})
		require.NoError(t, err)

		cust, err := a.alpha.Customers().Get(ctx, customer)
		require.NoError(t, err)
		require.NotNil(t, cust.DefaultAddressID)
		require.Equal(t, addr1.ID, *cust.DefaultAddressID)

		// Erase customer via DELETE /v1/customers/{customer_id}.
		_, err = a.alpha.Customers().Delete(ctx, customer)
		require.NoError(t, err)

		// All rows in billing.customer_addresses are gone and default_address_id is NULL.
		var remaining int64
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "customer_addresses"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2",
			a.alpha.MerchantID().UUID(), customer.UUID()).Scan(&remaining))
		require.Zero(t, remaining)

		cust, err = a.alpha.Customers().Get(ctx, customer)
		require.NoError(t, err)
		require.Nil(t, cust.DefaultAddressID)
	})

	t.Run("50-address-limit-enforced", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		customer := billing.CustomerID(uuid.New())

		for i := range billing.MaxCustomerAddresses {
			_, err := a.alpha.Customers().CreateAddress(ctx, customer, billing.CreateCustomerAddressParams{
				RecipientName: fmt.Sprintf("Recipient %d", i+1),
				Address:       billing.PostalAddress{Line1: fmt.Sprintf("%d Limit Ave", i+1), Country: "US"},
			})
			require.NoError(t, err)
		}

		// 51st address is refused with 409 address_limit_exceeded.
		_, err := a.alpha.Customers().CreateAddress(ctx, customer, billing.CreateCustomerAddressParams{
			RecipientName: "Overflow",
			Address:       billing.PostalAddress{Line1: "51 Limit Ave", Country: "US"},
		})
		require.Error(t, err)
		require.ErrorIs(t, err, billing.ErrConflict)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeAddressLimitExceeded, code)
	})

	t.Run("mapped-routes-enforce-recent-signin-on-mutations-only", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		customer := billing.CustomerID(uuid.New())
		created, err := a.alpha.Customers().CreateAddress(ctx, customer, billing.CreateCustomerAddressParams{
			RecipientName: "Mapped Customer",
			Address:       billing.PostalAddress{Line1: "1 Mapped Way", Country: "US"},
		})
		require.NoError(t, err)

		selection := embedded.CustomerRoutes{
			Prefix: "/mapped/me",
			Auth:   a.auth.Authenticator(),
			Resolve: func(_ *http.Request, verified auth.Verified) (embedded.CustomerBinding, error) {
				actor, err := a.auth.ResolveTenantActor(ctx, verified)
				if err != nil || actor.AccountID != a.alice.ID {
					return embedded.CustomerBinding{}, billing.ErrNotFound
				}
				return embedded.CustomerBinding{MerchantID: a.alpha.MerchantID(), CustomerID: customer}, nil
			},
		}
		mappedRoutes, err := a.engine.CustomerRoutes(selection)
		require.NoError(t, err)
		mux := http.NewServeMux()
		for _, r := range mappedRoutes {
			mux.Handle(r.Method+" "+r.Path, r.Handler)
		}

		// Stale session (no recent sign-in): reads succeed (200), mutations fail with 401 step_up_required.
		stale := authtest.StaleSession(t, a.auth, a.aliceToken)
		reqGet := httptest.NewRequest(http.MethodGet, "/mapped/me/addresses", nil)
		present(t, a.auth, reqGet, stale)
		recGet := httptest.NewRecorder()
		mux.ServeHTTP(recGet, reqGet)
		require.Equal(t, http.StatusOK, recGet.Code, recGet.Body.String())

		reqGetOne := httptest.NewRequest(http.MethodGet, "/mapped/me/addresses/"+created.ID.String(), nil)
		present(t, a.auth, reqGetOne, stale)
		recGetOne := httptest.NewRecorder()
		mux.ServeHTTP(recGetOne, reqGetOne)
		require.Equal(t, http.StatusOK, recGetOne.Code, recGetOne.Body.String())

		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/mapped/me/addresses", `{"recipient_name":"X","address":{"line1":"1 St","country":"US"}}`},
			{http.MethodPatch, "/mapped/me/addresses/" + created.ID.String(), `{"recipient_name":"Y"}`},
			{http.MethodDelete, "/mapped/me/addresses/" + created.ID.String(), ""},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			present(t, a.auth, req, stale)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s should require recent sign-in: %s", tc.method, tc.path, rec.Body.String())
			require.Contains(t, rec.Body.String(), "step_up_required")
		}

		// Fresh sign-in succeeds on mapped mutation.
		fresh := signIn(t, a.auth, a.alice).AccessToken
		reqPost := httptest.NewRequest(http.MethodPost, "/mapped/me/addresses", strings.NewReader(`{"recipient_name":"Fresh","address":{"line1":"2 Fresh St","country":"US"}}`))
		reqPost.Header.Set("Content-Type", "application/json")
		present(t, a.auth, reqPost, fresh)
		recPost := httptest.NewRecorder()
		mux.ServeHTTP(recPost, reqPost)
		require.Equal(t, http.StatusCreated, recPost.Code, recPost.Body.String())
	})
}
