//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

func readCardRemoval(t *testing.T, raw []byte) billing.PaymentMethodRemoval {
	t.Helper()
	var response struct {
		Error struct {
			Code     billing.ErrorCode `json:"code"`
			Metadata struct {
				Removal billing.PaymentMethodRemoval `json:"removal"`
			} `json:"metadata"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &response), "the reference is the operation's pin_ id: %s", raw)
	require.Equal(t, billing.CodeServiceUnavailable, response.Error.Code, string(raw))
	require.False(t, response.Error.Metadata.Removal.Reference.IsZero(), string(raw))
	return response.Error.Metadata.Removal
}

func TestMerchantCardRemoval(t *testing.T) {
	t.Run("OR-J12-S76/a-removal-openrails-cannot-carry-out-is-refused-up-front", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		budgetRows := func(table string) int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" WHERE merchant_id = $1", a.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		admitted := budgetRows("destructive_actions")
		var deletes atomic.Int32
		journal.core.Intercept(func(r *http.Request) bool { return r.Method == http.MethodDelete }, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
			deletes.Add(1)
			return next(), nil
		})
		for _, shape := range []string{"multiple-entries", "multiple-entries-missing-billing-id", "stale-billing-id"} {
			t.Run(shape, func(t *testing.T) {
				vaultID := journal.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
				billingID := journal.core.Vault(vaultID).BillingID
				switch shape {
				case "multiple-entries":
					journal.core.AddCard(vaultID, nmimock.Card{Brand: "visa", Last4: "1111", Exp: "1235"})
				case "multiple-entries-missing-billing-id":
					journal.core.AddCard(vaultID, nmimock.Card{Brand: "visa", Last4: "1111", Exp: "1235"})
					billingID = ""
				case "stale-billing-id":
					billingID = "stale-billing-id"
				}
				before := journal.core.Vault(vaultID)
				imported, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: a.clock.Now(), DefaultPSP: billing.PSPRef{Key: "nmi"},
					Customers:      []billing.DeclaredCustomer{{Customer: customer}},
					PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-" + vaultID, Customer: customer, Rail: "nmi", RailCustomerRef: vaultID, RailMethodRef: billingID}}})
				require.NoError(t, err)
				require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
				var methodID uuid.UUID
				methods := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+methods+" WHERE merchant_id = $1 AND rail_customer_ref = $2", a.alpha.MerchantID().UUID(), vaultID).Scan(&methodID))
				id := billing.PaymentMethodID(methodID)
				customerPath := "/v1/me/payment-methods/" + id.String()
				adminPath := "/v1/customers/" + customer.String() + "/payment-methods/" + id.String()
				for _, request := range []struct{ path, token string }{{customerPath, a.aliceToken}, {customerPath, a.aliceToken}, {adminPath, a.alphaKey.Secret}} {
					status, raw := a.request(t, http.MethodDelete, request.path, request.token, nil)
					require.Equal(t, http.StatusBadRequest, status, string(raw))
					require.Contains(t, string(raw), `"code":"payment_method_delete_unsupported"`)
					require.Contains(t, string(raw), "Contact support")
					require.NotContains(t, string(raw), "try again")
				}
				var intents int
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND intent_type = 'method_delete' AND payload->>'payment_method_id' = $2", a.alpha.MerchantID().UUID(), methodID.String()).Scan(&intents))
				require.Zero(t, intents)
				var cardStatus string
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+methods+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), methodID).Scan(&cardStatus))
				require.Equal(t, "active", cardStatus, "a refused removal leaves the card as it was")
				same(t, before, journal.core.Vault(vaultID), "the provider keeps the vault exactly as it was")
				status, raw := a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				var listed billing.ListPage[billing.PaymentMethod]
				require.NoError(t, json.Unmarshal(raw, &listed))
				var kept *billing.PaymentMethod
				for i := range listed.Items {
					if listed.Items[i].ID == id {
						kept = &listed.Items[i]
					}
				}
				require.NotNil(t, kept)
				require.Equal(t, billing.PaymentMethodActive, kept.Status)
				require.True(t, kept.Health.Active)
			})
		}
		require.Zero(t, deletes.Load(), "refused removals send no provider delete")
		require.Equal(t, admitted, budgetRows("destructive_actions"), "a refused removal admits no destructive action")

		// Single-entry NMI vault without rail_method_ref and with no local aliases
		// now qualifies for whole-vault deletion.
		t.Run("single-entry-missing-billing-id-erases-whole-vault", func(t *testing.T) {
			vaultID := journal.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
			imported, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: a.clock.Now(), DefaultPSP: billing.PSPRef{Key: "nmi"},
				Customers:      []billing.DeclaredCustomer{{Customer: customer}},
				PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-nobilling-" + vaultID, Customer: customer, Rail: "nmi", RailCustomerRef: vaultID, RailMethodRef: ""}}})
			require.NoError(t, err)
			require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
			var methodID uuid.UUID
			methods := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+methods+" WHERE merchant_id = $1 AND rail_customer_ref = $2", a.alpha.MerchantID().UUID(), vaultID).Scan(&methodID))
			id := billing.PaymentMethodID(methodID)
			status, raw := a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+id.String(), a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Nil(t, journal.core.Vault(vaultID), "whole vault is erased when single-entry read matches")
		})
	})

	t.Run("OR-J12-S07/merchant-card-removal-keeps-customer-scope", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		// NMI's v5 refusals, as its sandbox answers them: a request it finds
		// invalid is the provider's refusal, a card it will not take is the
		// customer's decline. Neither shows NMI's own code or text.
		for _, refusal := range []struct {
			envelope string
			code     billing.ErrorCode
			recorded string
			status   int
		}{
			{`{"type":"validationError","error_code":"E_INVALID_SUBMISSION","message":"The provided data is invalid."}`, billing.CodePaymentProviderRejected, "e_invalid_submission", http.StatusBadGateway},
			{`{"type":"generalError","error_code":"E_GENERIC_ERROR","message":"Bad Request. Please use a valid test card or test ACH account from the documentation."}`, billing.CodeCardDeclined, "e_generic_error", http.StatusPaymentRequired},
		} {
			journal.core.Intercept(func(r *http.Request) bool {
				return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/v5/customers")
			},
				func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
					return answer(r, http.StatusBadRequest, refusal.envelope), nil
				})
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
			journal.core.ClearIntercepts()
			require.Equal(t, refusal.status, status, string(raw))
			require.Contains(t, string(raw), refusal.code)
			require.NotContains(t, strings.ToLower(string(raw)), refusal.recorded)
			require.NotContains(t, string(raw), "test card")
			tried, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{ResponseCode: []string{refusal.recorded}})
			require.NoError(t, err)
			require.Len(t, tried.Items, 1, "the attempt records NMI's error code")
		}
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
		require.Equal(t, 201, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		reader, err := a.auth.APIKeys().Create(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewAPIKey{Name: "card-reader", Role: a.reader})
		require.NoError(t, err)
		path := "/v1/customers/" + method.CustomerID.String() + "/payment-methods/" + method.ID.String()
		for _, check := range []struct {
			token  string
			status int
		}{{"", 401}, {a.bobToken, 403}, {reader.Secret, 403}, {a.betaKey.Secret, 404}} {
			status, raw = a.request(t, http.MethodDelete, path, check.token, nil)
			require.Equal(t, check.status, status, string(raw))
		}
		status, raw = a.request(t, http.MethodDelete, "/v1/customers/"+billing.CustomerID(uuid.MustParse(a.bob.ID)).String()+"/payment-methods/"+method.ID.String(), a.alphaKey.Secret, nil)
		require.Equal(t, 404, status, string(raw))
		kept, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", method.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, kept.Items, 1)
		setWritePosture(t, a.world, "readonly", a.alpha.MerchantID())
		require.Error(t, invokeErr(t.Context(), a.alpha, "DeletePaymentMethod", method.CustomerID, method.ID), "an explicit host request never bypasses the merchant's readonly write posture")
		require.Len(t, journal.core.Vaults(), 1, "read-only removal sends no provider mutation")
		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		status, raw = a.request(t, http.MethodDelete, path, a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, invokeErr(t.Context(), a.alphaRemote, "DeletePaymentMethod", method.CustomerID, method.ID))
		require.NoError(t, invokeErr(t.Context(), a.alpha, "DeletePaymentMethod", method.CustomerID, method.ID), "embedded host uses the same confirmed-operation replay")
		status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var customerAfter billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &customerAfter))
		require.Empty(t, customerAfter.Items, "erased cards leave the customer list")
		after, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", method.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, after.Items, 1, "admin view retains erased cards with erasure metadata")
		require.Equal(t, billing.PaymentMethodRemoved, after.Items[0].Status)
		require.False(t, after.Items[0].Health.Active)
		require.NotNil(t, after.Items[0].ErasedAt)
		require.NotNil(t, after.Items[0].ErasedBy)
		require.Equal(t, billing.PaymentMethodErasedByStaff, *after.Items[0].ErasedBy)
		require.NotNil(t, after.Items[0].ErasureReason)
		require.Equal(t, billing.PaymentMethodErasureReasonOwnerRequest, *after.Items[0].ErasureReason)
		require.Empty(t, journal.core.Vaults(), "the external holder confirmed removal")
		journal.money(t, 0, 0)
	})

	t.Run("OR-J12-S71/nmi-erasure-requires-confirmed-absence", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)

		for _, tc := range []struct{ preflightReply, deleteReply string }{
			{preflightReply: "route not found"},
			{preflightReply: `{"error_code":"E_NOT_FOUND"}`},
			{},                               // the DELETE's answer is lost
			{deleteReply: "route not found"}, // a bare 404, not NMI's own, answers the DELETE
		} {
			preflightReply := tc.preflightReply
			failReadBeforeDelete := preflightReply != ""
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
				PSPID:          psps.Items[0].ID,
				Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}),
				BillingDetails: billedTo("US", "10001"),
			})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var method billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &method))
			vaults := journal.core.Vaults()
			require.Len(t, vaults, 1)
			recordPath := "/v5/customers/" + vaults[0].ID
			matchesVault := func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, recordPath) }
			var deletes atomic.Int32
			journal.core.Intercept(matchesVault, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					if !failReadBeforeDelete {
						response := next()
						_ = response.Body.Close()
						if tc.deleteReply != "" {
							return answer(r, http.StatusNotFound, tc.deleteReply), nil
						}
						return nil, io.ErrUnexpectedEOF
					}
				}
				if r.Method == http.MethodGet && failReadBeforeDelete {
					return answer(r, http.StatusNotFound, preflightReply), nil
				}
				if r.Method == http.MethodGet && deletes.Load() > 0 {
					return answer(r, http.StatusNotFound, "route not found"), nil
				}
				return next(), nil
			})

			path := "/v1/customers/" + method.CustomerID.String() + "/payment-methods/" + method.ID.String()
			status, raw = a.request(t, http.MethodDelete, path, a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			removal := readCardRemoval(t, raw)
			var operationStatus, cardStatus string
			var operation uuid.UUID
			intents := pgx.Identifier{a.schema, "actions"}.Sanitize()
			methods := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
			err = a.pool.QueryRow(t.Context(), `SELECT i.id, i.status, m.status FROM `+intents+` i JOIN `+methods+` m ON i.idempotency_key = 'payment_method_delete:' || m.id::text AND m.merchant_id = i.merchant_id WHERE i.intent_type = 'method_delete' AND m.id = $1`, method.ID.UUID()).Scan(&operation, &operationStatus, &cardStatus)
			require.NoError(t, err)
			require.Equal(t, "removed", cardStatus, "an admitted removal ends the card while its erasure is unresolved")
			require.Equal(t, removal.Reference.UUID(), operation, "the card finds its removal by its key")
			if failReadBeforeDelete {
				require.Equal(t, "failed_retryable", operationStatus)
				require.Zero(t, deletes.Load(), "a missing preflight does not send a delete")
				require.Len(t, journal.core.Vaults(), 1, "the original account still holds the card")
				if preflightReply == `{"error_code":"E_NOT_FOUND"}` {
					require.Equal(t, billing.PaymentMethodRemovalNeedsSupport, removal.Status)
				} else {
					require.Equal(t, billing.PaymentMethodRemovalPending, removal.Status)
				}
			} else {
				require.Equal(t, billing.PaymentMethodRemovalPending, removal.Status)
				require.Equal(t, "unknown_needs_verify", operationStatus)
				require.Empty(t, journal.core.Vaults(), "the ambiguous response followed an actual provider deletion")
				require.EqualValues(t, 1, deletes.Load())
			}
			status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var cards billing.ListPage[billing.PaymentMethod]
			require.NoError(t, json.Unmarshal(raw, &cards))
			require.Len(t, cards.Items, 1)
			require.False(t, cards.Items[0].Health.Active)

			journal.core.ClearIntercepts()
			if !failReadBeforeDelete {
				journal.core.Intercept(matchesVault, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
					if r.Method == http.MethodGet {
						return answer(r, http.StatusNotFound, `{"error_code":"E_NOT_FOUND"}`), nil
					}
					deletes.Add(1)
					return next(), nil
				})
			}
			a.clock.Advance(time.Hour)
			status, raw = a.request(t, http.MethodDelete, path, a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			journal.core.ClearIntercepts()
			err = a.pool.QueryRow(t.Context(), `SELECT status FROM `+intents+` WHERE intent_type = 'method_delete' AND payload->>'payment_method_id' = $1`, method.ID.UUID().String()).Scan(&operationStatus)
			require.NoError(t, err)
			require.Equal(t, "succeeded", operationStatus)
			require.Empty(t, journal.core.Vaults())
			if !failReadBeforeDelete {
				require.EqualValues(t, 1, deletes.Load(), "verified absence completes without sending another delete")
			}
		}
		t.Run("concurrent-clicks-reuse-the-active-removal", func(t *testing.T) {
			a, journal := newNMIWorld(t)
			psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
			require.NoError(t, err)
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
				PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}),
				BillingDetails: billedTo("US", "10001"),
			})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var method billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &method))
			vaults := journal.core.Vaults()
			require.Len(t, vaults, 1)
			started, unblock := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(unblock) })
			defer release()
			var deletes atomic.Int32
			journal.core.Intercept(func(r *http.Request) bool {
				return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/v5/customers/"+vaults[0].ID)
			}, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
				if deletes.Add(1) == 1 {
					close(started)
					select {
					case <-unblock:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return next(), nil
			})
			type result struct {
				status int
				raw    []byte
				err    error
			}
			first := make(chan result, 1)
			path := "/v1/me/payment-methods/" + method.ID.String()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			go func() {
				status, raw, err := a.do(ctx, http.MethodDelete, path, a.aliceToken, nil)
				first <- result{status, raw, err}
			}()
			select {
			case <-started:
			case result := <-first:
				t.Fatalf("first removal returned before reaching NMI: %d %s %v", result.status, result.raw, result.err)
			case <-ctx.Done():
				t.Fatal("first removal failed to reach NMI")
			}
			status, raw = a.request(t, http.MethodDelete, path, a.aliceToken, nil)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			removal := readCardRemoval(t, raw)
			require.Equal(t, billing.PaymentMethodRemovalPending, removal.Status)
			require.EqualValues(t, 1, deletes.Load(), "a concurrent request cannot send another provider delete")
			release()
			finished := <-first
			require.NoError(t, finished.err)
			require.Equal(t, http.StatusOK, finished.status, string(finished.raw))
			status, raw = a.request(t, http.MethodDelete, path, a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.EqualValues(t, 1, deletes.Load(), "retry after an already completed removal only reads its receipt")
			intents := pgx.Identifier{a.schema, "actions"}.Sanitize()
			var ids []string
			require.NoError(t, a.pool.QueryRow(t.Context(), `SELECT array_agg(id::text) FROM `+intents+` WHERE intent_type = 'method_delete' AND payload->>'payment_method_id' = $1`, method.ID.UUID().String()).Scan(&ids))
			require.Equal(t, []string{removal.Reference.UUID().String()}, ids)
			require.Empty(t, journal.core.Vaults())
		})
		t.Run("changed-credential-cannot-confirm-an-uncertain-delete", func(t *testing.T) {
			t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
			t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
			vault := vaulttest.New(t)
			a, journal := newNMIWorld(t, func(w *world) {
				w.cfg.Vault = vault.Config()
				w.deps.Vault = vault.Client()
				for i := range w.cfg.Merchants {
					w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
				}
			})
			const originalKey, otherAccountKey = "critical-nmi-key", "critical-other-nmi-key"
			psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", billing.CreatePSPParams{
				Key: "nmi", Rail: billing.RailNMI, Environment: "test", PSPAccount: billing.PSPAccount{GatewayID: "critical-gateway"},
				TokenizationKey: "critical-collect-key", Credentials: map[string]string{"security_key": originalKey, "webhook_signing_secret": "critical-nmi-webhook"},
			})
			require.NoError(t, err)
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
				PSPID: psp.ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001"),
			})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var method billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &method))
			vaults := journal.core.Vaults()
			require.Len(t, vaults, 1)
			var deletes, otherAccountReads atomic.Int32
			journal.core.Intercept(func(r *http.Request) bool {
				return strings.HasSuffix(r.URL.Path, "/v5/customers/"+vaults[0].ID)
			}, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
				if r.Method == http.MethodGet && r.Header.Get("Authorization") == otherAccountKey {
					otherAccountReads.Add(1)
					return answer(r, http.StatusNotFound, `{"error_code":"E_NOT_FOUND"}`), nil
				}
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					return answer(r, http.StatusNotFound, `{"error_code":"E_NOT_FOUND"}`), nil
				}
				if deletes.Load() > 0 {
					return answer(r, http.StatusNotFound, "route not found"), nil
				}
				return next(), nil
			})
			path := "/v1/me/payment-methods/" + method.ID.String()
			status, raw = a.request(t, http.MethodDelete, path, a.aliceToken, nil)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			pending := readCardRemoval(t, raw)
			require.Equal(t, billing.PaymentMethodRemovalPending, pending.Status)
			require.EqualValues(t, 1, deletes.Load())
			_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Credentials: map[string]string{"security_key": otherAccountKey}})
			require.NoError(t, err)
			a.clock.Advance(time.Hour)
			status, raw = a.request(t, http.MethodDelete, path, a.aliceToken, nil)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			support := readCardRemoval(t, raw)
			require.Equal(t, pending.Reference, support.Reference)
			require.Equal(t, billing.PaymentMethodRemovalNeedsSupport, support.Status)
			require.Positive(t, otherAccountReads.Load(), "verification used the changed key")
			require.EqualValues(t, 1, deletes.Load())
			require.Len(t, journal.core.Vaults(), 1)
			methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", method.CustomerID, billing.PaymentMethodListParams{})
			require.NoError(t, err)
			require.Len(t, methods.Items, 1, "the unconfirmed removal keeps the local card")

			_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Credentials: map[string]string{"security_key": originalKey}})
			require.NoError(t, err)
			journal.core.ClearIntercepts()
			a.clock.Advance(time.Hour)
			staffPath := "/v1/customers/" + method.CustomerID.String() + "/payment-methods/" + method.ID.String()
			status, raw = a.request(t, http.MethodDelete, staffPath, a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Empty(t, journal.core.Vaults(), "the original key can still remove the card")
		})
		t.Run("support-resolves-a-removal-nmi-cannot-confirm", func(t *testing.T) {
			t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
			t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
			vault := vaulttest.New(t)
			a, journal := newNMIWorld(t, func(w *world) {
				w.cfg.Vault = vault.Config()
				w.deps.Vault = vault.Client()
				for i := range w.cfg.Merchants {
					w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
				}
			})
			psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", billing.CreatePSPParams{
				Key: "nmi", Rail: billing.RailNMI, Environment: "test", PSPAccount: billing.PSPAccount{GatewayID: "critical-gateway"},
				TokenizationKey: "critical-collect-key", Credentials: map[string]string{"security_key": "critical-nmi-key", "webhook_signing_secret": "critical-nmi-webhook"},
			})
			require.NoError(t, err)
			operations := pgx.Identifier{a.schema, "actions"}.Sanitize()
			saveCard := func(token string) (billing.PaymentMethod, string) {
				t.Helper()
				status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", token, billing.CreatePaymentMethodParams{
					PSPID: psp.ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001"),
				})
				require.Equal(t, http.StatusCreated, status, string(raw))
				var method billing.PaymentMethod
				require.NoError(t, json.Unmarshal(raw, &method))
				var vaultID string
				require.NoError(t, a.pool.QueryRow(t.Context(), `SELECT rail_customer_ref FROM `+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
					a.alpha.MerchantID().UUID(), method.ID.UUID()).Scan(&vaultID))
				return method, vaultID
			}
			rt := internalengine.Graph(a.engine).Runtime
			resolve := func(reference billing.ProviderOperationID, resolution intents.Resolution) error {
				resolution.Actor, resolution.Reason = "support", "NMI's dashboard shows the card deleted under the merchant's current key"
				return rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					_, err := rt.IntentRunner().Resolve(ctx, reference.UUID(), resolution)
					return err
				})
			}
			removed := func(reference billing.ProviderOperationID, token string) {
				t.Helper()
				var state, actor string
				var attested bool
				require.NoError(t, a.pool.QueryRow(t.Context(), `SELECT status, (result_evidence->>'operator_attested_absent')::boolean, result_evidence->'operator_resolution'->>'actor' FROM `+operations+` WHERE id = $1`,
					reference.UUID()).Scan(&state, &attested, &actor))
				require.Equal(t, "succeeded", state)
				require.True(t, attested)
				require.Equal(t, "support", actor)
				status, raw := a.request(t, http.MethodGet, "/v1/me/payment-methods", token, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				var cards billing.ListPage[billing.PaymentMethod]
				require.NoError(t, json.Unmarshal(raw, &cards))
				require.Empty(t, cards.Items, "the resolved removal takes the card off the customer's list")
			}
			var deletes atomic.Int32
			countDeletes := func() {
				journal.core.Intercept(func(r *http.Request) bool {
					return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/v5/customers/")
				}, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
					deletes.Add(1)
					return next(), nil
				})
			}

			// The card is gone at NMI before any delete: every retry reads it missing.
			card, vaultID := saveCard(a.aliceToken)
			gone := *journal.core.Vault(vaultID)
			journal.core.RemoveVault(vaultID)
			countDeletes()
			status, raw := a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+card.ID.String(), a.aliceToken, nil)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			removal := readCardRemoval(t, raw)
			require.Equal(t, billing.PaymentMethodRemovalNeedsSupport, removal.Status)
			require.ErrorIs(t, resolve(removal.Reference, intents.Resolution{ProviderReference: "vault-of-another-card"}), intents.ErrResolutionRejected)
			require.ErrorIs(t, resolve(removal.Reference, intents.Resolution{NotExecuted: true}), intents.ErrResolutionInvalid)
			journal.core.PutVault(gone)
			err = resolve(removal.Reference, intents.Resolution{ProviderReference: vaultID})
			require.ErrorIs(t, err, intents.ErrResolutionRejected, "a vault the current key still reads is not attested away")
			require.ErrorContains(t, err, "still holds the card")
			journal.core.RemoveVault(vaultID)
			require.NoError(t, resolve(removal.Reference, intents.Resolution{ProviderReference: vaultID}))
			removed(removal.Reference, a.aliceToken)
			status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+card.ID.String(), a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Zero(t, deletes.Load(), "an attested absence sends nothing to NMI")
			journal.core.ClearIntercepts()

			// The key rotates within the account while a sent removal awaits verification.
			card, vaultID = saveCard(a.bobToken)
			deletes.Store(0)
			journal.core.Intercept(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/v5/customers/"+vaultID) },
				func(r *http.Request, next func() *http.Response) (*http.Response, error) {
					if r.Method == http.MethodDelete {
						deletes.Add(1)
						response := next()
						_ = response.Body.Close()
						return nil, io.ErrUnexpectedEOF
					}
					if deletes.Load() > 0 {
						return answer(r, http.StatusNotFound, "route not found"), nil
					}
					return next(), nil
				})
			path := "/v1/me/payment-methods/" + card.ID.String()
			status, raw = a.request(t, http.MethodDelete, path, a.bobToken, nil)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			require.Equal(t, billing.PaymentMethodRemovalPending, readCardRemoval(t, raw).Status)
			require.Nil(t, journal.core.Vault(vaultID), "the delete landed; only its answer was lost")
			journal.core.ClearIntercepts()
			countDeletes()
			_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Credentials: map[string]string{"security_key": "critical-rotated-nmi-key"}})
			require.NoError(t, err)
			a.clock.Advance(time.Hour)
			status, raw = a.request(t, http.MethodDelete, path, a.bobToken, nil)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			removal = readCardRemoval(t, raw)
			require.Equal(t, billing.PaymentMethodRemovalNeedsSupport, removal.Status, "the rotated key cannot prove the original removal")
			require.NoError(t, resolve(removal.Reference, intents.Resolution{ProviderReference: vaultID}))
			removed(removal.Reference, a.bobToken)
			require.EqualValues(t, 1, deletes.Load(), "neither verification nor resolution sends another delete")
			journal.core.ClearIntercepts()
		})
	})
	t.Run("OR-J12-S82/a-stuck-removal-nmi-cannot-confirm-names-the-command-that-finishes-it", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		fleet := quietFleet(t, a.world)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
			PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001"),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		vaults := journal.core.Vaults()
		require.Len(t, vaults, 1)
		vault := vaults[0].ID
		// The card is gone at NMI before any delete: no retry can confirm it.
		journal.core.RemoveVault(vault)
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+method.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		removal := readCardRemoval(t, raw)
		require.Equal(t, billing.PaymentMethodRemovalNeedsSupport, removal.Status)

		// The removal's age is the database's: a day past it, it is stuck.
		a.clock.Advance(time.Since(a.clock.Now()) + 25*time.Hour)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		stuck := incidentsOf(t, a.alpha, incidents.OperationUnsettled, incidents.OperationStuck, "")
		require.Len(t, stuck, 1)
		require.True(t, stuck[0].NeedsPerson)
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", stuck[0].ID, billing.IncidentItemListParams{})
		require.NoError(t, err)
		i := slices.IndexFunc(items.Items, func(r billing.IncidentItem) bool { return r.Key == removal.Reference.UUID().String() })
		require.GreaterOrEqual(t, i, 0, "the removal is an item of the stuck incident")
		require.NotNil(t, stuck[0].Action)
		require.Contains(t, *stuck[0].Action, "openrails intents resolve --merchant id:"+a.alpha.MerchantID().String()+" --intent "+removal.Reference.String()+" --receipt "+vault,
			"the incident names the operator command that finishes the removal")
		local, _ := items.Items[i].Body["local"].(map[string]any)
		require.Equal(t, method.ID.String(), local["payment_method_id"], "and the card")
	})
	t.Run("OR-J12-S72/a-removed-card-stays-a-removed-row-with-its-agreements-ended", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		status, raw = a.request(t, http.MethodDelete, "/v1/customers/"+method.CustomerID.String()+"/payment-methods/"+method.ID.String(), a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var live int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "mandates"}.Sanitize()+" WHERE merchant_id = $1 AND payment_method_id = $2 AND status NOT IN ('revoked', 'ended')",
			a.alpha.MerchantID().UUID(), method.ID.UUID()).Scan(&live))
		require.Zero(t, live, "removal ends the card's mandates")
		var kept string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), method.ID.UUID()).Scan(&kept))
		require.Equal(t, "removed", kept, "the card stays as a removed row")
	})

	t.Run("OR-J12-S73/a-card-an-unverified-membership-bills-is-kept", func(t *testing.T) {
		a, journal, sub := nmiMembership(t)
		// NMI cannot be read when the renewal falls due: its PSP is stale and
		// the renewal is held, still on its card.
		journal.core.QueryUnavailable(true)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(25 * time.Hour))
		fleet := quietFleet(t, a.world)
		nmiStale(t, a, fleet)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		held, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, held.Status, "a stale PSP's renewal keeps its last known state")
		require.Equal(t, "verified", subscriptionReadState(t, a.world, held.ID), "a stale PSP's renewal keeps its last known state")
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"), "a stale PSP keeps access")
		// NMI answers again: once the catch-up has read the gap, the due pass
		// resumes and the unpaid renewal stays unverified on its card.
		journal.core.QueryUnavailable(false)
		nmiCaughtUp(t, a, fleet)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionSyncState(t, a, sub.ID, "unconfirmed")
		methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", sub.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, methods.Items, 1)
		status, raw := a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+methods.Items[0].ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), "add a new card first", "the customer is told what to do")
		require.Len(t, journal.core.Vaults(), 1, "the schedule's vault stays")
	})

	importScheduledCard := func(t *testing.T, c *claimWorld) claimed {
		t.Helper()
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		m.customer = customerOf(c.a.alice)
		c.p.core.AddScheduleSale(m.schedule, start)
		res := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: m.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "vault-" + m.vault, Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: c.p.core.Vault(m.vault).BillingID}},
			Subscriptions:  []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		return m
	}
	importedCardID := func(t *testing.T, c *claimWorld, vault string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		methods := pgx.Identifier{c.a.schema, "payment_methods"}.Sanitize()
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT id FROM "+methods+" WHERE merchant_id = $1 AND rail_customer_ref = $2", c.a.alpha.MerchantID().UUID(), vault).Scan(&id))
		return id
	}

	t.Run("OR-J12-S231/an-imported-card-an-unread-nmi-schedule-may-bill-is-kept", func(t *testing.T) {
		c := newClaimWorld(t)
		m := importScheduledCard(t, c)
		id := importedCardID(t, c, m.vault)
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND payment_method_id IS NULL AND provider_read_at IS NULL", m.schedule))
		for _, request := range []struct{ path, token string }{
			{"/v1/me/payment-methods/" + billing.PaymentMethodID(id).String(), c.a.aliceToken},
			{"/v1/customers/" + m.customer.String() + "/payment-methods/" + billing.PaymentMethodID(id).String(), c.a.alphaKey.Secret},
		} {
			status, raw := c.a.request(t, http.MethodDelete, request.path, request.token, nil)
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Contains(t, string(raw), "add a new card first")
		}
		require.NotNil(t, c.p.core.Vault(m.vault))
		require.True(t, c.p.core.ScheduleLive(m.schedule))
		require.Empty(t, c.p.core.CallsTo(http.MethodDelete, "/customers/", nil))
		require.Equal(t, 1, c.count(t, "payment_methods", "id = $2 AND status = 'active'", id))
	})

	t.Run("OR-J12-S232/after-its-first-read-the-schedules-card-is-kept-as-its-subscriptions", func(t *testing.T) {
		c := newClaimWorld(t)
		m := importScheduledCard(t, c)
		c.readAll(t, m)
		id := importedCardID(t, c, m.vault)
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND payment_method_id = $3", m.schedule, id))
		status, raw := c.a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+billing.PaymentMethodID(id).String(), c.a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), "add a new card first")
		require.NotNil(t, c.p.core.Vault(m.vault))
	})

	t.Run("OR-J12-S233/an-imported-card-with-no-schedule-is-removed", func(t *testing.T) {
		c := newClaimWorld(t)
		customer := customerOf(c.a.alice)
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		res := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "vault-" + vault, Customer: customer, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: c.p.core.Vault(vault).BillingID}},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := importedCardID(t, c, vault)
		status, raw := c.a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+billing.PaymentMethodID(id).String(), c.a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Nil(t, c.p.core.Vault(vault))
	})

	// refusedKeepingVault: removing the card is refused and its NMI vault
	// stays, the schedule on it live.
	refusedKeepingVault := func(t *testing.T, c *claimWorld, id uuid.UUID, m claimed) {
		t.Helper()
		status, raw := c.a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+billing.PaymentMethodID(id).String(), c.a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), "add a new card first")
		require.NotNil(t, c.p.core.Vault(m.vault))
		require.True(t, c.p.core.ScheduleLive(m.schedule))
		require.Empty(t, c.p.core.CallsTo(http.MethodDelete, "/customers/", nil))
	}

	t.Run("OR-J12-S234/a-card-a-streamed-imports-read-left-unlinked-is-kept", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		var book billing.DeclaredBilling
		var ms []claimed
		for i := range 120 {
			m := c.schedule(t, start, c.now.Add(2*claimDay))
			c.p.core.AddScheduleSale(m.schedule, start)
			if i == 0 {
				m.customer = customerOf(c.a.alice)
			}
			ms = append(ms, m)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{SourceID: "vault-" + m.vault, Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: c.p.core.Vault(m.vault).BillingID})
			book.Subscriptions = append(book.Subscriptions, c.subscription(m, "legacy-"+m.schedule, nil))
		}
		// Alice changed cards once: a second vault, as legacy books keep.
		older := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{SourceID: "vault-" + older, Customer: ms[0].customer, Rail: "nmi", RailCustomerRef: older, RailMethodRef: c.p.core.Vault(older).BillingID})
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		c.readAll(t, ms...)

		alice := ms[0]
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND status = 'active' AND payment_method_id IS NULL AND provider_read_at IS NOT NULL", alice.schedule),
			"the streamed read settles the schedule without reading its card")
		require.Equal(t, 1, c.count(t, "provider_schedules", "rail_subscription_id = $2 AND remote_customer_ref = $3", alice.schedule, alice.vault), "the roster records the vault it bills")
		refusedKeepingVault(t, c, importedCardID(t, c, alice.vault), alice)
	})

	// importScheduleOn imports alice's card on vault and, for customer, a
	// live schedule billing it, then reads the schedule.
	importScheduleOn := func(t *testing.T, c *claimWorld, vault string, customer billing.CustomerID) claimed {
		t.Helper()
		start := c.now.Add(-20 * claimDay)
		id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: start, NextBilling: c.now.Add(2 * claimDay), Order: "legacy-" + vault})
		c.p.core.AddScheduleSale(id, start)
		m := claimed{customer: customer, schedule: id, vault: vault, start: start, end: start.Add(7 * claimDay)}
		alice := customerOf(c.a.alice)
		res := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: alice}, {Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "vault-" + vault, Customer: alice, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: c.p.core.Vault(vault).BillingID}},
			Subscriptions:  []billing.DeclaredSubscription{c.subscription(m, "legacy-"+id, nil)},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		c.readAll(t, m)
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND status = 'active' AND payment_method_id IS NULL", id), "the read links no card")
		require.Equal(t, 1, c.count(t, "provider_schedules", "rail_subscription_id = $2 AND remote_customer_ref = $3", id, vault), "the read records the vault it bills")
		return m
	}

	t.Run("OR-J12-S235/a-card-whose-schedules-read-found-no-complete-card-is-kept", func(t *testing.T) {
		c := newClaimWorld(t)
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "--"})
		m := importScheduleOn(t, c, vault, customerOf(c.a.alice))
		refusedKeepingVault(t, c, importedCardID(t, c, vault), m)
	})

	t.Run("OR-J12-S236/a-card-another-members-schedule-bills-is-kept", func(t *testing.T) {
		c := newClaimWorld(t)
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		m := importScheduleOn(t, c, vault, billing.CustomerID(uuid.New()))
		refusedKeepingVault(t, c, importedCardID(t, c, vault), m)
	})

	t.Run("OR-J12-S250/the-billed-nmi-vault-stays-protected-when-the-linked-card-moves", func(t *testing.T) {
		c := newClaimWorld(t)
		m := importScheduledCard(t, c)
		settleBookReadJobs(t, c.readAll(t, m))
		linked := importedCardID(t, c, m.vault)
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND payment_method_id = $3", m.schedule, linked))
		require.Equal(t, 1, c.count(t, "provider_schedules", "rail_subscription_id = $2 AND remote_customer_ref = $3", m.schedule, m.vault))

		newVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1111", Exp: "1235"})
		spare := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "2222", Exp: "1235"})
		bob := customerOf(c.a.bob)
		book := c.post(t, billing.DeclaredBilling{
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "vault-" + m.vault, Customer: m.customer, Rail: billing.RailNMI, RailCustomerRef: newVault, RailMethodRef: c.p.core.Vault(newVault).BillingID},
				{SourceID: "old-vault", Customer: bob, Rail: billing.RailNMI, RailCustomerRef: m.vault, RailMethodRef: c.p.core.Vault(m.vault).BillingID},
				{SourceID: "spare", Customer: bob, Rail: billing.RailNMI, RailCustomerRef: spare, RailMethodRef: c.p.core.Vault(spare).BillingID},
			},
		})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		require.Equal(t, linked, importedCardID(t, c, newVault))
		require.Equal(t, m.vault, c.p.core.Schedule(m.schedule).Vault)
		old := importedCardID(t, c, m.vault)
		other := importedCardID(t, c, spare)
		ownerPath := func(id uuid.UUID) string { return "/v1/me/payment-methods/" + billing.PaymentMethodID(id).String() }

		for _, request := range []struct{ path, token string }{
			{ownerPath(old), c.a.bobToken},
			{"/v1/customers/" + bob.String() + "/payment-methods/" + billing.PaymentMethodID(old).String(), c.a.alphaKey.Secret},
		} {
			status, raw := c.a.request(t, http.MethodDelete, request.path, request.token, nil)
			require.Equal(t, http.StatusConflict, status, string(raw))
		}
		require.Empty(t, c.p.core.CallsTo(http.MethodDelete, "/customers/", nil))

		rt := internalengine.Graph(c.a.engine).Runtime
		mid := c.a.alpha.MerchantID()
		armRetentionMerchant(t, c.a, ops.ProviderWritesFull, true)
		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "close-billed-card", func(ctx context.Context) error {
			return rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := payments.ApplyCardLifecycle(ctx, rt.DB.NewWithPgxTx(tx).Gen(ctx), payments.CardEvent{
					MerchantID: mid.UUID(), PaymentMethodID: old, Source: payments.SourceNMIACU, Advice: payments.AdviceClosed, At: c.a.clock.Now(),
				})
				return err
			})
		}))
		c.a.clock.Advance(46 * claimDay)
		preview, err := payments.PreviewCardRetention(t.Context(), rt.DB, mid, c.a.clock.Now())
		require.NoError(t, err)
		require.Equal(t, 1, preview.TotalBlocked)
		require.Zero(t, preview.TotalDue)
		stats, err := rt.CardRetentionWorker(c.a.clock).Pass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, stats.Blocked)
		require.Zero(t, stats.AdmissionRefusals)
		require.Empty(t, c.p.core.CallsTo(http.MethodDelete, "/customers/", nil))
		require.NotNil(t, c.p.core.Vault(m.vault))

		// An unused vault is eligible. If NMI starts billing it after
		// admission, dispatch must observe the new dependency.
		armRetentionMerchant(t, c.a, ops.ProviderWritesReadOnly, false)
		status, raw := c.a.request(t, http.MethodDelete, ownerPath(other), c.a.bobToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		removal := readCardRemoval(t, raw)
		c.p.core.EditSchedule(m.schedule, func(s *nmimock.Schedule) { s.Vault, s.Paused = spare, true })
		psp := pspIDOf(t, c.a.alpha, "nmi").UUID()
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			return reconcile.MirrorProviderSchedule(ctx, rt.DB.Gen(ctx), mid.UUID(), psp, reconcile.ProviderNMI, reconcile.RemoteSubscription{
				RailSubscriptionID: m.schedule, CustomerID: spare, Status: reconcile.SubscriptionStatusActive, Paused: true,
			}, c.a.clock.Now(), reconcile.ObservationSourceProbe, nil)
		}))
		armRetentionMerchant(t, c.a, ops.ProviderWritesFull, true)
		runToEnd(t, c.a.world, removal.Reference.UUID(), intents.StatusSuperseded)
		require.Empty(t, c.p.core.CallsTo(http.MethodDelete, "/customers/", nil))
		require.NotNil(t, c.p.core.Vault(spare))
	})

	t.Run("OR-J12-S237/a-card-no-schedule-bills-is-removed-beside-one-on-another-vault", func(t *testing.T) {
		c := newClaimWorld(t)
		billed := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "--"})
		importScheduleOn(t, c, billed, customerOf(c.a.alice))
		spare := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		res := c.post(t, billing.DeclaredBilling{PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "vault-" + spare, Customer: customerOf(c.a.alice), Rail: "nmi", RailCustomerRef: spare, RailMethodRef: c.p.core.Vault(spare).BillingID}}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		status, raw := c.a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+billing.PaymentMethodID(importedCardID(t, c, spare)).String(), c.a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Nil(t, c.p.core.Vault(spare))
		require.NotNil(t, c.p.core.Vault(billed))
	})

	t.Run("OR-J12-S238/a-card-whose-schedule-ended-is-removed", func(t *testing.T) {
		c := newClaimWorld(t)
		m := importScheduledCard(t, c)
		c.p.core.DeleteSchedule(m.schedule)
		c.readAll(t, m)
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND status = 'ended'", m.schedule))
		status, raw := c.a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+billing.PaymentMethodID(importedCardID(t, c, m.vault)).String(), c.a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Nil(t, c.p.core.Vault(m.vault))
	})

	t.Run("OR-J12-S248/only-a-current-exact-schedule-absence-releases-the-unread-card-hold", func(t *testing.T) {
		c := newClaimWorld(t)
		alice := customerOf(c.a.alice)
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		m := claimed{customer: alice, schedule: "absent-legacy-schedule", vault: vault}
		source := "legacy-" + m.schedule
		book := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: alice}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "vault-" + vault, Customer: alice, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: c.p.core.Vault(vault).BillingID}},
			Subscriptions:  []billing.DeclaredSubscription{c.subscription(m, source, nil)},
		})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		id := importedCardID(t, c, vault)
		sub := onlySubscription(t, c.a.alpha, alice).ID.UUID()
		mid := c.a.alpha.MerchantID()
		psp := pspIDOf(t, c.a.alpha, "nmi").UUID()
		rt := internalengine.Graph(c.a.engine).Runtime
		ctx := merchant.WithID(t.Context(), mid)
		v := worldVerifier(c.a.world)

		checkHold := func(at time.Time, held bool) {
			t.Helper()
			require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				q := rt.DB.Gen(ctx)
				err := intents.CheckDeletionMethodUnused(ctx, q, mid.UUID(), id, 0, false, at)
				if held {
					require.ErrorIs(t, err, payments.ErrPaymentMethodInUse)
				} else {
					require.NoError(t, err)
				}
				facts, err := payments.LoadCardRetentionFacts(ctx, q, mid.UUID(), []uuid.UUID{id}, at)
				require.NoError(t, err)
				require.Len(t, facts, 1)
				require.Equal(t, held, facts[0].HasNMIScheduleDependency)
				return nil
			}))
		}
		readAgain := func(reason string) {
			t.Helper()
			c.a.clock.Advance(time.Minute)
			require.NoError(t, rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return reconcile.QueuePSPReads(ctx, rt.DB.NewWithPgxTx(tx), mid.UUID(), reason, []uuid.UUID{sub}, c.a.clock.Now())
			}))
			_, err := v.ReadQueued(ctx, mid, psp)
			require.NoError(t, err)
		}

		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			return reconcile.MarkProviderScheduleAbsent(ctx, rt.DB.Gen(ctx), mid.UUID(), psp, models.RailNMI, m.schedule, c.now, reconcile.ObservationSourceRoster)
		}))
		checkHold(c.now, true)
		readAgain(reconcile.PSPReadImport)
		checkHold(c.a.clock.Now().Add(25*time.Hour), true)

		c.p.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/subscriptions/"+m.schedule)
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusNotFound, `{"type":"notFound","error_code":"E_ROUTE_NOT_FOUND","message":"route not found"}`), nil
		})
		readAgain(reconcile.PSPReadImport)
		checkHold(c.a.clock.Now(), true)
		c.p.core.ClearIntercepts()
		readAgain(reconcile.PSPReadImport)
		require.Nil(t, c.stored(t, m).Read, "card removal evidence leaves the import unread")
		require.Equal(t, "unresolved", c.scheduleRecord(t, m.schedule).State)
		checkHold(c.a.clock.Now(), false)

		readAgain("unverified")
		require.NotNil(t, c.stored(t, m).Read, "a decision read can stamp the absence")
		checkHold(c.a.clock.Now().Add(25*time.Hour), true)

		status, raw := c.a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+billing.PaymentMethodID(id).String(), c.a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Nil(t, c.p.core.Vault(vault))
	})

	t.Run("OR-J12-S268/a-read-whose-schedule-mirror-fails-waits-on-the-queue-and-keeps-the-card-held", func(t *testing.T) {
		c := newClaimWorld(t)
		alice := customerOf(c.a.alice)
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		m := claimed{customer: alice, schedule: "absent-legacy-schedule", vault: vault}
		book := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: alice}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "vault-" + vault, Customer: alice, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: c.p.core.Vault(vault).BillingID}},
			Subscriptions:  []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)},
		})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		id := importedCardID(t, c, vault)
		sub := onlySubscription(t, c.a.alpha, alice).ID.UUID()
		mid := c.a.alpha.MerchantID()
		psp := pspIDOf(t, c.a.alpha, "nmi").UUID()
		rt := internalengine.Graph(c.a.engine).Runtime
		ctx := merchant.WithID(t.Context(), mid)
		v := worldVerifier(c.a.world)
		held := func() bool {
			t.Helper()
			var facts []payments.CardRetentionFacts
			require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				var err error
				facts, err = payments.LoadCardRetentionFacts(ctx, rt.DB.Gen(ctx), mid.UUID(), []uuid.UUID{id}, c.a.clock.Now())
				return err
			}))
			require.Len(t, facts, 1)
			return facts[0].HasNMIScheduleDependency
		}
		readAgain := func(reason string) {
			t.Helper()
			c.a.clock.Advance(time.Minute)
			require.NoError(t, rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return reconcile.QueuePSPReads(ctx, rt.DB.NewWithPgxTx(tx), mid.UUID(), reason, []uuid.UUID{sub}, c.a.clock.Now())
			}))
			_, err := v.ReadQueued(ctx, mid, psp)
			require.NoError(t, err)
		}
		// The import's read found the schedule absent; a day on, that absence
		// no longer releases the card.
		readAgain(reconcile.PSPReadImport)
		c.a.clock.Advance(25 * time.Hour)
		require.True(t, held(), "an unread schedule holds its card")

		schedules := pgx.Identifier{c.a.schema, "provider_schedules"}.Sanitize()
		fn := pgx.Identifier{c.a.schema, "refuse_schedule_mirror"}.Sanitize()
		_, err := c.a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'critical mirror failure'; END $$; "+
			"CREATE TRIGGER refuse_schedule_mirror BEFORE INSERT OR UPDATE ON "+schedules+" FOR EACH ROW EXECUTE FUNCTION "+fn+"()")
		require.NoError(t, err)
		readAgain("unverified")
		require.True(t, held(), "the card stays held")
		require.Nil(t, c.stored(t, m).Read, "a read whose mirror failed is not marked read")
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND last_error LIKE '%critical mirror failure%'", sub), "it waits on the queue with its error")

		_, err = c.a.pool.Exec(t.Context(), "DROP TRIGGER refuse_schedule_mirror ON "+schedules)
		require.NoError(t, err)
		readAgain("unverified")
		require.NotNil(t, c.stored(t, m).Read, "the retry mirrors the absence and marks the read")
		require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2 AND last_error IS NOT NULL", sub))
	})

	t.Run("OR-J12-S240/a-dead-card-an-unlinked-nmi-schedule-bills-is-held-by-retention-not-refused", func(t *testing.T) {
		c := newClaimWorld(t)
		vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "--"})
		m := importScheduleOn(t, c, vault, customerOf(c.a.alice))
		id := importedCardID(t, c, vault)
		armRetentionMerchant(t, c.a, ops.ProviderWritesFull, true)

		rt := internalengine.Graph(c.a.engine).Runtime
		mid := c.a.alpha.MerchantID()
		require.NoError(t, rt.DB.RunInMerchantScope(t.Context(), mid, "close-unlinked-schedule-card", func(ctx context.Context) error {
			q := rt.DB.Gen(ctx)
			_, err := payments.ApplyCardLifecycle(ctx, q, payments.CardEvent{
				MerchantID: mid.UUID(), PaymentMethodID: id, Source: payments.SourceNMIACU, Advice: payments.AdviceClosed, At: c.a.clock.Now().UTC(),
			})
			require.NoError(t, err)
			return nil
		}))

		c.a.clock.Advance(46 * 24 * time.Hour)
		passAt := c.a.clock.Now().UTC()
		preview, err := payments.PreviewCardRetention(t.Context(), rt.DB, mid, c.a.clock.Now())
		require.NoError(t, err)
		require.Equal(t, 1, preview.BlockedByReason["nmi_schedule_dependency"])
		require.Zero(t, preview.TotalDue)

		st, err := rt.CardRetentionWorker(c.a.clock).Pass(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, st.Blocked)
		require.Zero(t, st.AdmissionRefusals)
		require.Zero(t, st.ErasedCards)

		erasedAt, _, _, dueAt, _ := readErasureRow(t, c.a, id)
		require.Nil(t, erasedAt)
		require.NotNil(t, dueAt)
		sameInstant(t, passAt.Add(retention.CardRetentionBlockedRecheck), *dueAt)
		require.NotNil(t, c.p.core.Vault(m.vault))
		require.True(t, c.p.core.ScheduleLive(m.schedule))
	})

	t.Run("OR-J12-S245/a-read-during-a-cards-pending-removal-neither-links-nor-recreates-it", func(t *testing.T) {
		c := newClaimWorld(t)
		alice := customerOf(c.a.alice)
		linkedVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
		bareVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1111", Exp: "1235"})
		res := c.post(t, billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{{Customer: alice}},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "vault-" + linkedVault, Customer: alice, Rail: "nmi", RailCustomerRef: linkedVault, RailMethodRef: c.p.core.Vault(linkedVault).BillingID},
				{SourceID: "vault-" + bareVault, Customer: alice, Rail: "nmi", RailCustomerRef: bareVault},
			},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		linkedID := importedCardID(t, c, linkedVault)
		bareID := importedCardID(t, c, bareVault)

		armRetentionMerchant(t, c.a, ops.ProviderWritesReadOnly, false)

		fences := make(map[uuid.UUID]uuid.UUID, 2)
		methods := pgx.Identifier{c.a.schema, "payment_methods"}.Sanitize()
		for _, id := range []uuid.UUID{linkedID, bareID} {
			status, raw := c.a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+billing.PaymentMethodID(id).String(), c.a.aliceToken, nil)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			removal := readCardRemoval(t, raw)
			require.Equal(t, billing.PaymentMethodRemovalPending, removal.Status)
			var cardStatus string
			var fence *uuid.UUID
			require.NoError(t, c.a.pool.QueryRow(t.Context(),
				"SELECT status, erasure_operation_id FROM "+methods+" WHERE merchant_id = $1 AND id = $2",
				c.a.alpha.MerchantID().UUID(), id).Scan(&cardStatus, &fence))
			require.Equal(t, "removed", cardStatus)
			require.NotNil(t, fence)
			require.Equal(t, removal.Reference.UUID(), *fence)
			fences[id] = *fence
		}

		start := c.now.Add(-20 * claimDay)
		var ms []claimed
		var subs []billing.DeclaredSubscription
		for _, vault := range []string{linkedVault, bareVault} {
			sched := c.p.core.AddSchedule(nmimock.Schedule{
				Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7,
				Created: start, NextBilling: c.now.Add(2 * claimDay), Order: "legacy-" + vault,
			})
			c.p.core.AddScheduleSale(sched, start)
			m := claimed{customer: alice, schedule: sched, vault: vault, start: start, end: start.Add(7 * claimDay)}
			ms = append(ms, m)
			subs = append(subs, c.subscription(m, "legacy-"+sched, nil))
		}
		res = c.post(t, billing.DeclaredBilling{
			Customers:     []billing.DeclaredCustomer{{Customer: alice}},
			Subscriptions: subs,
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		c.readAll(t, ms...)

		verifier := worldVerifier(c.a.world)
		mid := c.a.alpha.MerchantID()
		psp := pspIDOf(t, c.a.alpha, "nmi")
		cursor := ""
		for {
			hydrated, wait, err := verifier.StepVaultHydration(t.Context(), mid, psp.UUID(), cursor, false)
			require.NoError(t, err)
			require.Zero(t, wait)
			require.Zero(t, hydrated.SubscriptionsLinked)
			if !hydrated.HasMore {
				break
			}
			require.NotEqual(t, cursor, hydrated.NextCursor)
			cursor = hydrated.NextCursor
		}

		for _, m := range ms {
			require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND payment_method_id IS NULL", m.schedule),
				"read must not link subscription %s onto a card whose removal is pending", m.schedule)
			require.Equal(t, 1, c.count(t, "payment_methods", "rail_customer_ref = $2", m.vault),
				"read must not recreate a card row on vault %s while its removal is pending", m.vault)
		}
		for _, id := range []uuid.UUID{linkedID, bareID} {
			var cardStatus string
			var fence *uuid.UUID
			var erasedAt *time.Time
			require.NoError(t, c.a.pool.QueryRow(t.Context(),
				"SELECT status, erasure_operation_id, erased_at FROM "+methods+" WHERE merchant_id = $1 AND id = $2",
				c.a.alpha.MerchantID().UUID(), id).Scan(&cardStatus, &fence, &erasedAt))
			require.Equal(t, "removed", cardStatus)
			require.NotNil(t, fence)
			require.Equal(t, fences[id], *fence)
			require.Nil(t, erasedAt)
		}

		armRetentionMerchant(t, c.a, ops.ProviderWritesFull, true)
		for _, id := range []uuid.UUID{linkedID, bareID} {
			runToEnd(t, c.a.world, fences[id], intents.StatusSuperseded)
		}
		for _, m := range ms {
			require.NotNil(t, c.p.core.Vault(m.vault), "the later removal still sees the schedule billing this vault")
		}
	})

	t.Run("OR-J12-S222/owner-delete-stamps-erasure-columns-and-reconcile-skips-erased-cards", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)

		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
			PSPID:          psps.Items[0].ID,
			Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}),
			BillingDetails: billedTo("US", "10001"),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var card billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &card))

		// Owner DELETE runs synchronously and stamps erased_at, erased_by=customer, erasure_reason=owner_request.
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+card.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Empty(t, journal.core.Vaults())

		var erasedAt *time.Time
		var erasedBy, erasureReason *string
		var fence *uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT erased_at, erased_by, erasure_reason, erasure_operation_id FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&erasedAt, &erasedBy, &erasureReason, &fence))
		require.NotNil(t, erasedAt)
		require.NotNil(t, erasedBy)
		require.Equal(t, "customer", *erasedBy)
		require.NotNil(t, erasureReason)
		require.Equal(t, "owner_request", *erasureReason)
		require.Nil(t, fence, "completed erasure clears the in-flight fence")

		// Customer list hides erased cards; admin list shows them with erasure metadata.
		status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var customerPage billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &customerPage))
		require.Empty(t, customerPage.Items)

		adminPage, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", card.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, adminPage.Items, 1)
		require.NotNil(t, adminPage.Items[0].ErasedAt)
		require.Equal(t, billing.PaymentMethodErasedByCustomer, *adminPage.Items[0].ErasedBy)
		require.Equal(t, billing.PaymentMethodErasureReasonOwnerRequest, *adminPage.Items[0].ErasureReason)

		// Reconcile local-state loader skips erased rows so absent_from_vault is never raised.
		rt := internalengine.Graph(a.engine).Runtime
		loader := &reconcile.PGLocalStateLoader{DB: rt.DB}
		err = rt.DB.RunInMerchantScope(t.Context(), a.alpha.MerchantID(), "reconcile-load", func(ctx context.Context) error {
			local, lerr := loader.Load(ctx, reconcile.ProviderNMI, psps.Items[0].ID.UUID())
			if lerr != nil {
				return lerr
			}
			require.Empty(t, local.PaymentMethods, "reconcile must skip erased cards")
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("OR-J12-S223/ambiguous-card-erasure-is-finished-and-verified-by-worker-runner", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)

		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
			PSPID:          psps.Items[0].ID,
			Token:          journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}),
			BillingDetails: billedTo("US", "10001"),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var card billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &card))
		vaults := journal.core.Vaults()
		require.Len(t, vaults, 1)
		recordPath := "/v5/customers/" + vaults[0].ID
		var deletes atomic.Int32
		journal.core.Intercept(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, recordPath) },
			func(r *http.Request, next func() *http.Response) (*http.Response, error) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					resp := next()
					_ = resp.Body.Close()
					return nil, io.ErrUnexpectedEOF
				}
				if r.Method == http.MethodGet && deletes.Load() > 0 {
					return answer(r, http.StatusNotFound, "route not found"), nil
				}
				return next(), nil
			})

		// First inline DELETE leaves the operation unknown_needs_verify and fenced.
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+card.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		removal := readCardRemoval(t, raw)
		require.Equal(t, billing.PaymentMethodRemovalPending, removal.Status)

		var fence *uuid.UUID
		var erasedAt *time.Time
		methodsTable := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT erasure_operation_id, erased_at FROM "+methodsTable+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&fence, &erasedAt))
		require.NotNil(t, fence)
		require.Equal(t, removal.Reference.UUID(), *fence)
		require.Nil(t, erasedAt)

		// Clear transient error and let the background runner verify the operation (no manual HTTP retry).
		journal.core.ClearIntercepts()
		a.clock.Advance(2 * time.Minute)
		runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		verified, err := runner.VerifyByID(ctx, removal.Reference.UUID())
		require.NoError(t, err)
		require.Equal(t, intents.StatusSucceeded, verified.Status)
		require.EqualValues(t, 1, deletes.Load(), "worker verifier confirmed absence without sending a second delete")

		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT erasure_operation_id, erased_at FROM "+methodsTable+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), card.ID.UUID()).Scan(&fence, &erasedAt))
		require.Nil(t, fence)
		require.NotNil(t, erasedAt)
	})

	t.Run("OR-J12-S224/shared-vault-erases-only-its-entry-and-environment-mismatch-is-refused", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))

		// 1. Shared NMI vault: two local cards share one vault with distinct billing IDs.
		sharedVault := journal.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"})
		billingA := journal.core.Vault(sharedVault).BillingID
		billingB := journal.core.AddCard(sharedVault, nmimock.Card{Brand: "mastercard", Last4: "1111", Exp: "1236"})
		imported, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:       a.clock.Now(),
			DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:  []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "shared-a", Customer: customer, Rail: "nmi", RailCustomerRef: sharedVault, RailMethodRef: billingA},
				{SourceID: "shared-b", Customer: customer, Rail: "nmi", RailCustomerRef: sharedVault, RailMethodRef: billingB},
			},
		})
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
		methodsTable := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
		var idA, idB uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+methodsTable+" WHERE merchant_id = $1 AND rail_customer_ref = $2 AND rail_method_ref = $3", a.alpha.MerchantID().UUID(), sharedVault, billingA).Scan(&idA))
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+methodsTable+" WHERE merchant_id = $1 AND rail_customer_ref = $2 AND rail_method_ref = $3", a.alpha.MerchantID().UUID(), sharedVault, billingB).Scan(&idB))

		status, raw := a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+billing.PaymentMethodID(idA).String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		remaining := journal.core.Vault(sharedVault)
		require.NotNil(t, remaining, "shared vault must survive deletion of one billing entry")
		require.Equal(t, billingB, remaining.BillingID, "sibling billing entry remains intact")
		require.Empty(t, remaining.Extra)

		// 2. Environment mismatch: a card stamped vault_environment='live' on a 'test' PSP is refused before any NMI call.
		envVault := journal.core.AddVault(nmimock.Card{Brand: "visa", Last4: "9999", Exp: "1235"})
		envBilling := journal.core.Vault(envVault).BillingID
		imported, err = a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{
			AsOf:       a.clock.Now(),
			DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:  []billing.DeclaredCustomer{{Customer: customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "env-mismatch", Customer: customer, Rail: "nmi", RailCustomerRef: envVault, RailMethodRef: envBilling},
			},
		})
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
		var envCardID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+methodsTable+" WHERE merchant_id = $1 AND rail_customer_ref = $2", a.alpha.MerchantID().UUID(), envVault).Scan(&envCardID))
		// Mark card as originally vaulted in live while the active PSP is test, and remove vault from test fake to prove "absent" never counts as erased.
		_, err = a.pool.Exec(t.Context(), "UPDATE "+methodsTable+" SET vault_environment = 'live' WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), envCardID)
		require.NoError(t, err)
		journal.core.RemoveVault(envVault)

		var envCalls atomic.Int32
		journal.core.Intercept(func(r *http.Request) bool { return strings.Contains(r.URL.Path, envVault) },
			func(r *http.Request, next func() *http.Response) (*http.Response, error) {
				envCalls.Add(1)
				return next(), nil
			})
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+billing.PaymentMethodID(envCardID).String(), a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Zero(t, envCalls.Load(), "environment mismatch must refuse before calling NMI")
		var erasedAt *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT erased_at FROM "+methodsTable+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), envCardID).Scan(&erasedAt))
		require.Nil(t, erasedAt, "environment mismatch must never mark card erased")
	})
}
