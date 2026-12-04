//go:build integration

package critical_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/stripemock"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	openrailshttp "github.com/open-rails/openrails/adapters/http"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/archivewire"
	"github.com/open-rails/openrails/internal/cardguard"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantarchive"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/solanafake"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
	"github.com/stretchr/testify/require"
)

// archiveTarget is a deployment the source's archive is restored into: its
// clock is the source's, or the wall's if that has passed it, never earlier.
func archiveTarget(t *testing.T, source *world, configure ...func(*world)) (*world, *openrails.Client) {
	t.Helper()
	configure = append([]func(*world){func(w *world) {
		if at := source.clock.Now(); at.After(w.clock.Now()) {
			w.clock.advanceTo(at)
		}
		w.posture = "full"
		w.deps.StripeTransport = source.deps.StripeTransport
	}}, configure...)
	target := newWorld(t, configure...)
	id := source.alpha.MerchantID()
	hostCLI(t, target, "billing", "prepare-target", "--merchant", id.String(), "--slug", "restored-source", "--unbound-merchants")
	catalogsFromDashboard(t, target.pool, target.schema)
	client, err := target.engine.Merchant(id)
	require.NoError(t, err)
	return target, client
}
func archiveBytes(t *testing.T, client *openrails.Client) []byte {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, exportArchive(t.Context(), client, &out))
	require.NotEmpty(t, out.Bytes())
	return out.Bytes()
}

// restoreSolanaBook imports a Solana merchant's archive where the clock,
// chain and crankers are the source's, declares the merchant there with the
// same treasury, and closes the source.
func restoreSolanaBook(t *testing.T, s *solanaWorld, archive []byte) (*world, *openrails.Client) {
	t.Helper()
	target, client := archiveTarget(t, s.world, func(w *world) {
		w.deps.ProviderEndpoints = openrails.ProviderEndpoints{SolanaRPCURL: s.wire.server.URL}
		w.cfg.Solana = billing.SolanaConfig{Crankers: []billing.SolanaCrankerConfig{{Mode: "local_keypair", PrivateKey: s.cranker.PrivateKey.String()}}}
	})
	s.node.SetClock(target.clock.Now)
	_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
	require.NoError(t, err)
	// The merchant's configuration names the same treasury.
	require.NoError(t, target.engine.Close(t.Context()))
	cfg := target.cfg
	cfg.Merchants = slices.Clone(target.cfg.Merchants)
	// The restored merchant keeps its issuer: its return URLs' origin.
	setCfgMerchant(&cfg, "restored-source", billing.MerchantDeclaration{Issuer: alphaSite, MerchantDocument: billing.MerchantDocument{DisplayName: "Restored", PSPs: billing.PSPs{"solana": openrails.SolanaPSP{Environment: billing.EnvironmentDevnet, Treasury: s.treasury.PublicKey().String(), RPCURL: s.wire.server.URL}.PSPConfig()}}})
	target.engine, err = openrails.New(t.Context(), cfg, target.deps)
	require.NoError(t, err)
	client, err = target.engine.Merchant(s.alpha.MerchantID())
	require.NoError(t, err)
	require.NoError(t, s.engine.Close(context.Background()))
	return target, client
}

// archivedRow is one of the merchant's rows as the archive carries it: every
// column except those merchantarchive omits.
func archivedRow(t *testing.T, w *world, merchant billing.MerchantID, table, where string, args ...any) map[string]any {
	t.Helper()
	var row map[string]any
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT to_jsonb(t) FROM "+pgx.Identifier{w.schema, table}.Sanitize()+" t WHERE merchant_id = $1 AND "+where,
		append([]any{merchant.UUID()}, args...)...).Scan(&row), table)
	for _, col := range merchantarchive.OmittedColumns(table) {
		delete(row, col)
	}
	return row
}

func TestBillingArchive(t *testing.T) {
	t.Run("OR-J31-S22/an-archive-import-that-keeps-sending-is-read-past-the-listeners-read-timeout", func(t *testing.T) {
		source := newAuthorityWorld(t, fullWrites)
		customer := billing.CustomerID(uuid.New())
		grants, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 12345, Source: "critical", SourceID: "steady-upload"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source.world)
		mux := http.NewServeMux()
		require.NoError(t, openrailshttp.Mount(mux, target.engine, openrails.Routes{Auth: source.auth.Authenticator(), RouteGroups: openrails.RouteGroups{MerchantConfig: true}}))
		server := httptest.NewUnstartedServer(mux)
		server.Config.ReadTimeout = time.Second
		server.Start()
		defer server.Close()

		for _, steady := range []bool{false, true} {
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(8*time.Second)))
			_, err = fmt.Fprintf(conn, "POST /v1/merchant/billing-archive HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/x-ndjson\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", server.Listener.Addr(), source.alphaKey.Secret, len(archive))
			require.NoError(t, err)
			started := time.Now()
			chunk := (len(archive) + 11) / 12
			for offset := 0; offset < len(archive); offset += chunk {
				if steady {
					time.Sleep(250 * time.Millisecond)
				}
				_, err = conn.Write(archive[offset:min(offset+chunk, len(archive))])
				require.NoError(t, err)
				if !steady {
					break
				}
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			raw, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.NoError(t, conn.Close())
			if !steady {
				require.Equal(t, http.StatusBadRequest, response.StatusCode, string(raw))
				require.GreaterOrEqual(t, time.Since(started), 750*time.Millisecond)
				require.Less(t, time.Since(started), 2500*time.Millisecond, "a silent peer is cut by the listener's read timeout")
				restored, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
				require.NoError(t, err)
				require.Empty(t, restored.Items)
				continue
			}
			require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
			require.Greater(t, time.Since(started), 2*server.Config.ReadTimeout)
			var receipt billing.BillingArchiveImport
			require.NoError(t, json.Unmarshal(raw, &receipt))
			require.Equal(t, client.MerchantID(), receipt.MerchantID)
			require.Positive(t, receipt.Rows)
			restored, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
			require.NoError(t, err)
			same(t, grants, restored.Items)
			balance(t, client, customer, 12345, 0, 12345)
		}
	})
	t.Run("OR-J31-S23/an-archive-upload-holds-no-merchant-lock-until-the-whole-archive-has-arrived", func(t *testing.T) {
		source := newAuthorityWorld(t, fullWrites)
		customer := billing.CustomerID(uuid.New())
		grants, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 6789, Source: "critical", SourceID: "slow-upload"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source.world)
		mux := http.NewServeMux()
		require.NoError(t, openrailshttp.Mount(mux, target.engine, openrails.Routes{Auth: source.auth.Authenticator(), RouteGroups: openrails.RouteGroups{MerchantConfig: true}}))
		server := httptest.NewUnstartedServer(mux)
		server.Config.ReadTimeout = 10 * time.Second
		server.Start()
		defer server.Close()

		conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
		_, err = fmt.Fprintf(conn, "POST /v1/merchant/billing-archive HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/x-ndjson\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", server.Listener.Addr(), source.alphaKey.Secret, len(archive))
		require.NoError(t, err)
		half := len(archive) / 2
		require.Greater(t, half, bytes.IndexByte(archive, '\n'), "the first half carries the archive's header")
		_, err = conn.Write(archive[:half])
		require.NoError(t, err)
		merchants := pgx.Identifier{target.schema, "merchants"}.Sanitize()
		locked := func() bool {
			tx, err := target.pool.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.Background()) }()
			_, err = tx.Exec(t.Context(), "SELECT 1 FROM "+merchants+" WHERE id = $1 FOR UPDATE NOWAIT", client.MerchantID().UUID())
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
				return true
			}
			require.NoError(t, err)
			return false
		}
		for until := time.Now().Add(2 * time.Second); time.Now().Before(until); time.Sleep(100 * time.Millisecond) {
			require.False(t, locked(), "the merchant row is free while its archive is still arriving")
		}
		_, err = conn.Write(archive[half:])
		require.NoError(t, err)
		response, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
		restored, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		same(t, grants, restored.Items, "the spooled archive restores")
	})
	t.Run("restore-resumes-credit-expiry-and-running-depletion", func(t *testing.T) {
		source := newWorld(t, futureNoon)
		start := source.clock.Now()
		running, _ := fundedCustomer(t, source)
		_, err := source.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "restored-running", CustomerID: running, Currency: "USD", RatePerHour: 100})
		require.NoError(t, err)
		lapse := start.Add(time.Hour)
		expiring, lot := fundForBalance(t, source, 1200, &lapse)
		artifact := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source, func(w *world) { w.clock.advanceTo(start) })
		_, err = importArchive(t.Context(), client, bytes.NewReader(artifact))
		require.NoError(t, err)
		fleet := quietFleet(t, target)

		cutoff := start.Add(10 * time.Hour)
		eventually(t, func() bool {
			charge, chargeErr := findBalanceDeadline(t, fleet, running, cutoff)
			credit, creditErr := findBalanceDeadline(t, fleet, expiring, lapse)
			return chargeErr == nil && creditErr == nil && charge != nil && credit != nil
		}, 10*time.Second, 20*time.Millisecond, "the restored active charge and credit lot schedule their deadlines")
		target.clock.advanceTo(lapse)
		runBalanceDeadline(t, fleet, balanceDeadline(t, fleet, expiring, lapse))
		require.EqualValues(t, 1200, lotExpired(t, client, lot))
		requireDepletedNotice(t, target, expiring, "expired")
		target.clock.advanceTo(cutoff)
		runBalanceDeadline(t, fleet, balanceDeadline(t, fleet, running, cutoff))
		requireDepletedNotice(t, target, running, "")
	})
	t.Run("OR-J31-S16/a-restored-psp-is-stale-from-the-restore-until-the-destination-reads-it", func(t *testing.T) {
		a, p := newNMIWorld(t, unconnectedNMI)
		importNMIBook(t, a, p, 3*24*time.Hour)
		fleet := quietFleet(t, a.world)
		catchUpsSettled(t, fleet)
		archive := archiveBytes(t, a.alpha)
		_, client := archiveTarget(t, a.world, func(w *world) { w.deps.NMITransport = a.deps.NMITransport })
		before := time.Now()
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		f := pspFreshness(t, client, "nmi")
		require.True(t, f.HasData)
		require.False(t, f.Current, "the destination has read none of it")
		require.NotNil(t, f.StaleSince)
		require.False(t, f.StaleSince.Before(before.Truncate(time.Microsecond)), "stale from the restore, not %s", f.StaleSince)
		require.Nil(t, f.KnownThrough, "nothing the destination read dates it")
		require.Equal(t, billing.KnownThroughNone, f.Source)
		require.Nil(t, f.LastReadAt, "the source's reads stay behind")
		require.Nil(t, f.FailingSince)
	})
	t.Run("OR-J31-S15/canceled-renewal-retains-revocation-evidence-through-restore", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		p.core.LoseSales(1)
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		a.clock.Advance(8 * 24 * time.Hour)
		status, raw := a.request(t, http.MethodPost, "/v1/admin/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Cut access immediately", "revoke_access": true})
		require.Equal(t, http.StatusOK, status, string(raw))
		rt := embedded.Graph(a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			var err error
			row, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Checked empty renewal order"})
			return err
		}))
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		require.Equal(t, a.clock.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano), intents.EvidenceString(row, "cancel_revoked_access_at"))
		require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
		archive := archiveBytes(t, a.alpha)
		target, client := archiveTarget(t, a.world, func(w *world) { w.deps.NMITransport = a.deps.NMITransport })
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		var evidence []byte
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT result_evidence FROM "+pgx.Identifier{target.schema, "provider_intents"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), row.ID).Scan(&evidence))
		require.JSONEq(t, string(row.ResultEvidence), string(evidence))
		row.ResultEvidence = evidence
		require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
	})
	t.Run("OR-J31-S01/empty-target-restore-preserves-ledger-and-resets-destination-stream", func(t *testing.T) {
		actor, provider := newPaymentWorld(t)
		source := actor.world
		sourceSequence := pgx.Identifier{source.schema, "invoice_number_seq"}.Sanitize()
		_, err := source.pool.Exec(t.Context(), "ALTER SEQUENCE "+sourceSequence+" RESTART WITH 1002")
		require.NoError(t, err)
		status, raw := actor.request(t, "POST", "/v1/me/checkout-sessions", actor.aliceToken, saleInput(t, actor, provider), map[string]string{"Idempotency-Key": "archive-settled"})
		require.Equal(t, 201, status, string(raw))
		require.Len(t, provider.effects(t), 1)
		customer := billing.CustomerID(uuid.New())
		grants, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 12345, Source: "critical", SourceID: "archive-credit"}})
		require.NoError(t, err)
		lines := []billing.LowBalanceLine{{Currency: "EUR", Amount: ptr(int64(15))}, {Currency: "USD", Amount: ptr(int64(0))}}
		_, err = source.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{LowBalanceLines: lines})
		require.NoError(t, err)
		price := hostProduct(t, source.alpha, "archive-item")
		product, err := invoke[*billing.Product](t.Context(), source.alpha, "CreateProduct", billing.CreateProductParams{Key: "archive-comp", DisplayName: "Archive comp", Entitlements: []string{"archive:comp"}})
		require.NoError(t, err)
		start := source.clock.Now().Add(-2 * time.Hour).UTC().Truncate(time.Microsecond)
		book := billing.DeclaredBilling{AsOf: start, AdminGrants: []billing.DeclaredAdminGrant{{Customer: customer, Product: product.ID, SourceID: "archive-import", StartsAt: start, EndsAt: ptr(start.Add(time.Hour))}},
			Customers: []billing.DeclaredCustomer{{Customer: customer, Contact: &billing.DeclaredContact{Username: "archive-contact", Email: "archive-contact@directory.invalid"}}}}
		_, err = source.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		book.AsOf = start.Add(time.Hour)
		book.AdminGrants[0].EndsAt = ptr(start.Add(24 * time.Hour))
		_, err = source.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		importedHistory := func(w *world) string {
			t.Helper()
			var state string
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT jsonb_agg(g ORDER BY id)::text FROM "+pgx.Identifier{w.schema, "product_access"}.Sanitize()+" g WHERE merchant_id=$1 AND customer_id=$2 AND product_id=$3",
				source.alpha.MerchantID().UUID(), customer.UUID(), product.ID.UUID()).Scan(&state))
			return state
		}
		before, err := invoke[*billing.EventPage](t.Context(), source.alpha, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		require.NotEmpty(t, before.Events)
		archive := archiveBytes(t, source.alpha)
		require.NotContains(t, string(archive), "archive-contact@directory.invalid")
		var inbox *notifypg.Store
		targetWorld, target := archiveTarget(t, source, accountInbox(t, &inbox))
		// A destination backend has reserved numbers while serving its
		// existing merchants. Keep that backend open through the restore.
		warmed, err := targetWorld.pool.Acquire(t.Context())
		require.NoError(t, err)
		defer warmed.Release()
		targetSequence := pgx.Identifier{targetWorld.schema, "invoice_number_seq"}.Sanitize()
		var allocated int64
		require.NoError(t, warmed.QueryRow(t.Context(), "SELECT nextval($1::regclass)", targetSequence).Scan(&allocated))
		require.EqualValues(t, 1001, allocated)
		receipt, err := importArchive(t.Context(), target, bytes.NewReader(archive))
		require.NoError(t, err)
		var restoredNumber int64
		targetInvoices := pgx.Identifier{targetWorld.schema, "invoices"}.Sanitize()
		require.NoError(t, warmed.QueryRow(t.Context(), "SELECT max(number) FROM "+targetInvoices+" WHERE merchant_id = $1", target.MerchantID().UUID()).Scan(&restoredNumber))
		require.EqualValues(t, 1002, restoredNumber)
		require.NoError(t, warmed.QueryRow(t.Context(), "SELECT nextval($1::regclass)", targetSequence).Scan(&allocated))
		require.Greater(t, allocated, restoredNumber, "a prewarmed connection must never reuse a restored invoice number")
		require.Equal(t, source.alpha.MerchantID(), receipt.MerchantID)
		require.NotEmpty(t, receipt.Digest)
		require.Positive(t, receipt.Rows)
		require.False(t, receipt.AlreadyImported)
		require.Equal(t, importedHistory(source), importedHistory(targetWorld), "an imported grant's window, its end corrected, restores exactly")
		access, err := target.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"archive:comp"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["archive:comp"])
		require.Empty(t, customerNoticeJobs(t, targetWorld), "a financial restore queues no notice")
		require.Empty(t, accountNotices(t, inbox, actor.alice.ID), "a financial restore must not replay old inbox messages")
		balance(t, target, customer, 12345, 0, 12345)
		restored, err := target.Customers().Get(t.Context(), customer)
		require.NoError(t, err)
		require.Equal(t, lines, restored.Settings.LowBalanceLines)
		require.Nil(t, restored.Contact, "the destination directory provisions its own copy")
		require.Len(t, restored.Balances, 1, "the EUR alert preference opens no EUR account")
		after, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), target, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, after.Items, 1)
		require.Equal(t, grants[0].ID, after.Items[0].ID)
		gotPrice, err := invoke[*billing.Price](t.Context(), target, "GetPrice", price.ID)
		require.NoError(t, err)
		require.EqualValues(t, 10_000_000, gotPrice.UnitAmount)
		events, err := invoke[*billing.EventPage](t.Context(), target, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		require.Empty(t, events.Events, "deployment event-log rows are not portable billing records")
		_, err = invoke[*billing.EventPage](t.Context(), target, "ListEvents", billing.EventListParams{After: before.NextCursor, Limit: 100})
		var expired *billing.StatusError
		require.ErrorAs(t, err, &expired)
		require.Equal(t, billing.CodeEventCursorExpired, expired.Code)
		sourceEvents, err := invoke[*billing.EventPage](t.Context(), source.alpha, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		same(t, before.Events, sourceEvents.Events)
		replay, err := importArchive(t.Context(), target, bytes.NewReader(archive))
		require.NoError(t, err)
		require.True(t, replay.AlreadyImported)
		require.Equal(t, receipt.Digest, replay.Digest)
		balance(t, target, customer, 12345, 0, 12345)
	})
	t.Run("OR-J31-S02/wrong-merchant-corrupt-and-occupied-target-refuse-atomically", func(t *testing.T) {
		source := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "archive-source"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source)
		_, err = importArchive(t.Context(), target.beta, bytes.NewReader(archive))
		require.Error(t, err)
		for _, invalid := range [][]byte{archive[:len(archive)/2], bytes.Replace(archive, []byte("archive-source"), []byte("archive-forged"), 1)} {
			require.NotEqual(t, archive, invalid)
			_, err = importArchive(t.Context(), client, bytes.NewReader(invalid))
			require.Error(t, err)
			items, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
			require.NoError(t, err)
			require.Empty(t, items.Items)
		}
		_, err = client.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 700, Source: "critical", SourceID: "already-here"}})
		require.NoError(t, err)
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.Error(t, err)
		balance(t, client, customer, 700, 0, 700)
		grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, grants.Items, 1)
		require.Equal(t, ptr("already-here"), grants.Items[0].SourceID)
	})
	t.Run("OR-J31-S17/a-destination-holding-any-merchant-table-is-not-empty", func(t *testing.T) {
		source := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "archive-source"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source)
		merchant := client.MerchantID().UUID()
		// A landed book the destination imported, and nothing else of it.
		imports := pgx.Identifier{target.schema, "imports"}.Sanitize()
		_, err = target.pool.Exec(t.Context(), "INSERT INTO "+imports+" (merchant_id,kind,status,as_of,imported,updated,skipped,blocked) VALUES ($1,'book','landed',now(),0,0,0,0)", merchant)
		require.NoError(t, err)
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodeBillingArchiveNotEmpty, refused.Code)
		require.Equal(t, "imports", refused.Metadata["table"], "a restore refuses a destination holding any merchant table, a table added later included")
		items, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, items.Items)
		_, err = target.pool.Exec(t.Context(), "DELETE FROM "+imports+" WHERE merchant_id=$1", merchant)
		require.NoError(t, err)
		merchants := pgx.Identifier{target.schema, "merchants"}.Sanitize()
		var writes string
		var rebillsHeld, destructiveArmed bool
		readControls := func() error {
			return target.pool.QueryRow(t.Context(), "SELECT writes, rebills_held, destructive_armed FROM "+merchants+" WHERE id=$1", merchant).
				Scan(&writes, &rebillsHeld, &destructiveArmed)
		}
		require.NoError(t, readControls())
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err, "the same destination emptied takes the restore")
		require.NoError(t, readControls())
		require.Equal(t, "readonly", writes)
		require.True(t, rebillsHeld)
		require.False(t, destructiveArmed)
	})
	t.Run("OR-J31-S18/an-incidents-approved-refund-moves-with-the-book-and-the-incident-stays", func(t *testing.T) {
		// A refund a person approved on an incident: the refund, why, which
		// incident asked and who approved it are the book's records.
		a, p, incident, payment := refundIncident(t)
		res, err := invoke[*billing.IncidentActionResult](t.Context(), a.alpha, "ActOnIncident", incident, incidents.ActionRefundCharge,
			billing.IncidentActionParams{Reason: "charged after the cancel"})
		require.NoError(t, err)
		require.Len(t, res.Done, 1)
		if res.Done[0].Outcome == billing.IncidentActionQueued {
			refundsRun(t, a, p, 1000)
		}
		type approved struct{ intent, actor, key, reason string }
		read := func(w *world, mid billing.MerchantID) approved {
			t.Helper()
			var out approved
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT o.id::text, coalesce(o.actor, ''), r.metadata->>'admin_refund_idempotency_key', r.metadata->>'admin_refund_reason' FROM "+
				pgx.Identifier{w.schema, "provider_intents"}.Sanitize()+" o JOIN "+pgx.Identifier{w.schema, "payments"}.Sanitize()+
				" r ON r.merchant_id = o.merchant_id AND r.refunded_payment_id = o.payment_id WHERE o.merchant_id = $1 AND o.intent_type = 'nmi_refund' AND o.payment_id = $2",
				mid.UUID(), payment.ID.UUID()).Scan(&out.intent, &out.actor, &out.key, &out.reason))
			return out
		}
		source := read(a.world, a.alpha.MerchantID())
		require.NotEmpty(t, source.actor, "the refund names who approved it")
		require.Contains(t, source.key, incident.UUID().String(), "the refund names the incident that asked")
		require.Equal(t, "charged after the cancel", source.reason)

		// The book moves with the refund and its operation; the incident is
		// the source's observation and stays: the destination's own reads
		// raise what still holds there.
		archive := archiveBytes(t, a.alpha)
		target, client := archiveTarget(t, a.world)
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		require.Equal(t, source, read(target, client.MerchantID()), "the approved refund is restored as it was")
		for _, table := range []string{"incidents", "incident_items"} {
			var n int
			require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{target.schema, table}.Sanitize()+" WHERE merchant_id = $1",
				client.MerchantID().UUID()).Scan(&n))
			require.Zero(t, n, "%s are not the book's", table)
		}
	})
	t.Run("OR-J31-S19/a-late-checkout-payment-held-for-refund-moves-with-its-session", func(t *testing.T) {
		// A stalled hosted page completes after the customer bought the book
		// on another device: its money is held on the expired session, which
		// no invoice pays, and refunded.
		a, p := ownershipWorld(t)
		_, book := soleProduct(t, a, "held-book", 5_000_000, nil, nil)
		stalled := newCheckout(t, a, "phone", book)
		page := startHosted(t, a, stalled, "phone-pay")
		a.clock.Advance(16 * time.Minute)
		buyNow(t, a, p, "laptop", 5_000_000, book)
		_, err := p.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		held, err := a.alpha.Checkouts().Get(t.Context(), stalled.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, held.Status)
		require.Nil(t, held.InvoiceID)
		require.NotNil(t, held.Payment.PaymentID)
		awaitStripeRefunds(t, p, 500)
		table := func(name string) string { return pgx.Identifier{a.schema, name}.Sanitize() }
		inFlight := "SELECT (SELECT count(*) FROM " + table("provider_intents") + " WHERE status NOT IN ('succeeded','failed_terminal','expired','superseded'))" +
			" + (SELECT count(*) FROM " + table("payments") + " WHERE status = 'pending')" +
			" + (SELECT count(*) FROM " + table("webhook_events") + " WHERE completed_at IS NULL)" +
			" + (SELECT count(*) FROM " + table("destructive_actions") + " WHERE state IN ('reserved','started','uncertain'))"
		eventually(t, func() bool {
			var n int64
			return a.pool.QueryRow(t.Context(), inFlight).Scan(&n) == nil && n == 0
		}, 20*time.Second, 50*time.Millisecond, "the refund and its operation finish")
		payment, err := a.alpha.Payments().Get(t.Context(), *held.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, &stalled.ID, payment.CheckoutSessionID)
		require.Nil(t, payment.InvoiceID)
		require.Equal(t, billing.PaymentRefunded, payment.Status)
		require.Len(t, payment.Refunds, 1)

		// The book exports and restores with the held payment, its refund
		// and the session they name.
		archive := archiveBytes(t, a.alpha)
		_, client := archiveTarget(t, a.world)
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		restored, err := client.Checkouts().Get(t.Context(), stalled.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, restored.Status)
		require.Nil(t, restored.InvoiceID)
		require.Equal(t, held.Payment.PaymentID, restored.Payment.PaymentID)
		require.Equal(t, held.Lines, restored.Lines)
		kept, err := client.Payments().Get(t.Context(), payment.ID)
		require.NoError(t, err)
		require.Equal(t, &stalled.ID, kept.CheckoutSessionID)
		require.Nil(t, kept.InvoiceID)
		require.Equal(t, payment.Amount, kept.Amount)
		require.Equal(t, payment.Status, kept.Status)
		require.Equal(t, payment.AmountRefunded, kept.AmountRefunded)
		require.Len(t, kept.Refunds, 1)
		require.Equal(t, payment.Refunds[0].ID, kept.Refunds[0].ID)
		require.Equal(t, &stalled.ID, kept.Refunds[0].CheckoutSessionID)
	})
	t.Run("OR-J31-S20/a-ccbill-flexform-sale-moves-with-the-book-and-its-attempt", func(t *testing.T) {
		// A buyer pays a membership on a CCBill FlexForm, and CCBill reports
		// the sale. The page's signature, a SHA-256 digest of the username,
		// holds a Luhn-valid 13-digit run: an identifier, not a card.
		a := ccbillWebhookWorld(t, func(w *world) { w.posture = "full" })
		u, err := a.auth.CreateUser(t.Context(), iam.NewUser{Email: "flexformbuyer411@example.com", Username: "flexformbuyer411", Password: authtest.Password, EmailVerified: true})
		require.NoError(t, err)
		buyer := authtest.User{User: u, Email: "flexformbuyer411@example.com", Password: authtest.Password}
		price := ccbillMemberPrice(t, a.alpha)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", signIn(t, a.auth, buyer).AccessToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}},
			ExpectedTotal: ptr(int64(10_000_000)), Payment: &billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "archived-ccbill"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.NotNil(t, session.Payment.NextAction)
		page, err := url.Parse(*session.Payment.NextAction.URL)
		require.NoError(t, err)
		require.True(t, cardguard.ContainsPAN(page.Query().Get("signature")), "the signature holds a card-like run")
		sale := ccbillLateSale(a, ccbillReservation(t, raw), "0778899001122334491", "0812233445566778861")
		sale["username"] = buyer.Username
		status, body := ccbillNotice(t, a, "NewSaleSuccess", sale)
		require.Equal(t, http.StatusOK, status, body)
		complete, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionComplete, complete.Status)
		require.NotNil(t, complete.InvoiceID)
		member := onlySubscription(t, a.alpha, customerOf(buyer))
		require.Equal(t, billing.RailCCBill, member.Rail)

		// The collection holds the FlexForm it opened and what it sold.
		attempt := func(w *world) map[string]any {
			t.Helper()
			return archivedRow(t, w, a.alpha.MerchantID(), "provider_intents", "checkout_session_id = $2", session.ID.UUID())
		}
		paid := attempt(a.world)
		require.Equal(t, "succeeded", paid["status"])
		require.Equal(t, "ccbill_flexform", paid["intent_type"])
		state, ok := paid["rail_state"].(map[string]any)
		require.True(t, ok, "%v", paid)
		require.Equal(t, "critical-flex", state["flex_id"])
		require.Equal(t, buyer.Username, state["username"])
		require.Equal(t, "720", state["interval_hours"])
		require.Contains(t, state, "recurring_billing_option_id")
		require.Contains(t, state, "price_id")

		// The book exports and restores with the collection as it stood.
		archive := archiveBytes(t, a.alpha)
		target, client := archiveTarget(t, a.world)
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		require.Equal(t, paid, attempt(target))
		restored, err := client.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionComplete, restored.Status)
		require.Equal(t, complete.InvoiceID, restored.InvoiceID)
		require.Equal(t, complete.Payment.PaymentID, restored.Payment.PaymentID)
		kept := onlySubscription(t, client, customerOf(buyer))
		require.Equal(t, member.ID, kept.ID)
		require.Equal(t, billing.RailCCBill, kept.Rail)
	})
	t.Run("OR-J31-S03/restored-custody-cannot-charge-before-explicit-arm", func(t *testing.T) {
		source, provider := newPaymentWorld(t)
		input := saleInput(t, source, provider)
		status, raw := source.request(t, "POST", "/v1/me/checkout-sessions", source.aliceToken, input, map[string]string{"Idempotency-Key": "source-settled"})
		require.Equal(t, 201, status, string(raw))
		require.Len(t, provider.effects(t), 1)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source.world)
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), client, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		require.Equal(t, "acct_e2e", psps.Items[0].AccountID)
		require.False(t, psps.Items[0].Credentials["secret_key"].Configured, "credentials are never copied with the billing archive")
		// File-owned deployments change credentials through their declaration.
		require.NoError(t, target.engine.Close(t.Context()))
		cfg := target.cfg
		cfg.Merchants = slices.Clone(target.cfg.Merchants)
		// The restored merchant keeps its issuer: its return URLs' origin.
		setCfgMerchant(&cfg, "restored-source", billing.MerchantDeclaration{Issuer: alphaSite, MerchantDocument: billing.MerchantDocument{DisplayName: "Restored", PSPs: billing.PSPs{"stripe": openrails.StripePSP{AccountID: "acct_e2e", Environment: billing.EnvironmentTest, SecretKey: "sk_test_critical", WebhookSigningSecret: "whsec_critical_fixture", PublishableKey: "pk_test_critical"}.PSPConfig()}}})
		deps := target.deps
		page := declareCheckoutPage(t, &cfg, &deps)
		target.engine, err = openrails.New(t.Context(), cfg, deps)
		require.NoError(t, err)
		client, err = target.engine.Merchant(source.alpha.MerchantID())
		require.NoError(t, err)
		serveCheckoutPage(t, page, target.engine)
		customer := billing.CustomerID(uuid.MustParse(source.alice.ID))
		request := billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: input.Lines, PayURL: &billing.CheckoutPayURLParams{SuccessURL: alphaSite + "/done"}}
		_, err = client.Checkouts().Create(t.Context(), "destination-checkout", request)
		var held *billing.StatusError
		require.ErrorAs(t, err, &held)
		require.Equal(t, billing.CodeProviderWritesDisabled, held.Code)
		require.Len(t, provider.effects(t), 1)
		// Final source writers really stop before the operator authorizes the copy.
		require.NoError(t, source.engine.Close(context.Background()))
		hostCLI(t, target, "merchant", "writes", "full", "--merchant", "id:"+client.MerchantID().String(), "--by", "critical verified operator", "--reason", "the source is stopped")
		session, err := client.Checkouts().Create(t.Context(), "destination-after-arm", request)
		require.NoError(t, err)
		require.NotNil(t, session.PayURL)
		address, err := url.Parse(*session.PayURL)
		require.NoError(t, err)
		payment := billing.PayParams{ExpectedTotal: 30_000_000, Payment: billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, _, raw = hostPageRequest(t, page, "POST", "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", address.Fragment, payment, map[string]string{"Idempotency-Key": "after-arm"})
		require.Equal(t, 200, status, string(raw))
		completed := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, completed.Status)
		require.NotNil(t, completed.InvoiceID)
		require.Len(t, provider.effects(t), 2)
		require.EqualValues(t, 3000, provider.effects(t)[1].Amount)
	})
	t.Run("OR-J31-S04/unresolved-operation-refuses-export-without-changing-custody", func(t *testing.T) {
		source, provider := newPaymentWorld(t)
		customer := billing.CustomerID(uuid.MustParse(source.alice.ID))
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "held-work"}})
		require.NoError(t, err)
		// A live gate holds usage for an open request.
		stream := newStream()
		syncUsage(t, source.alpha, billing.SyncUsageParams{StreamID: stream, Holds: []billing.UsageHold{{CustomerID: customer, Limit: "quota", Unit: "units", Amount: 600}}})
		var partial bytes.Buffer
		err = exportArchive(t.Context(), source.alpha, &partial)
		require.Error(t, err)
		require.Empty(t, partial.Bytes())
		balance(t, source.alpha, customer, 1000, 0, 1000)
		status, raw := source.request(t, "POST", "/v1/me/checkout-sessions", source.aliceToken, saleInput(t, source, provider), map[string]string{"Idempotency-Key": "after-failed-export"})
		require.Equal(t, 201, status, string(raw))
		require.Len(t, provider.effects(t), 1)
		syncUsage(t, source.alpha, billing.SyncUsageParams{StreamID: stream, Close: true})
		balance(t, source.alpha, customer, 1000, 0, 1000)
		require.NotEmpty(t, archiveBytes(t, source.alpha))
	})
	t.Run("OR-J31-S25/a-stream-lapsed-on-the-business-clock-holds-no-export", func(t *testing.T) {
		// The business clock leads the database's: a stream lives by the
		// business clock alone.
		source, _ := newPaymentWorld(t)
		source.clock.Advance(24 * time.Hour)
		customer := billing.CustomerID(uuid.MustParse(source.alice.ID))
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "held-work"}})
		require.NoError(t, err)
		stream := newStream()
		syncUsage(t, source.alpha, billing.SyncUsageParams{StreamID: stream, Holds: []billing.UsageHold{{CustomerID: customer, Limit: "quota", Unit: "units", Amount: 600}}})
		var refused *billing.StatusError
		require.ErrorAs(t, exportArchive(t.Context(), source.alpha, io.Discard), &refused, "a live gate's holds keep the merchant")
		require.Equal(t, billing.CodeBillingArchiveUnsupportedState, refused.Code)
		require.Equal(t, "usage_streams", refused.Metadata["table"])
		// The gate stops syncing: past its lifetime the stream holds nothing.
		source.clock.Advance(limits.StreamLifetime + time.Second)
		require.NotEmpty(t, archiveBytes(t, source.alpha))
	})
	t.Run("OR-J31-S06/nmi-receipts-naming-their-card-move-with-the-book", func(t *testing.T) {
		source, provider, customer := usageBillingWorld(t, false)
		// A sale and a usage collection, each holding the receipt that names the card NMI reported.
		product, err := invoke[*billing.Product](t.Context(), source.alpha, "CreateProduct", billing.CreateProductParams{Key: "archived-download", DisplayName: "Download", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"download:owned"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), source.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "archived-download", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 9_990_000}})
		require.NoError(t, err)
		sale := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(9_990_000)), Reusable: ptr(false),
			Payment: &billing.PaymentParams{Token: provider.core.Tokenize(nmimock.Card{Brand: "mastercard", Last4: "5454", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
		status, raw := source.request(t, http.MethodPost, "/v1/me/checkout-sessions", source.aliceToken, sale, map[string]string{"Idempotency-Key": "archived-nmi-sale"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		paid := paidCheckoutInvoice(t, source, raw)
		require.Equal(t, billing.InvoicePaid, paid.Status, string(raw))
		stream := oneUsage(t, source.alpha, usageInput(customer, "archived-work", 3))
		source.clock.Advance(time.Second)
		runUsageDue(t, startFleet(t, source.world))
		eventually(t, func() bool {
			rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), source.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			return err == nil && len(rows.Items) == 2 && rows.Items[0].Status == billing.InvoicePaid && rows.Items[1].Status == billing.InvoicePaid
		}, 15*time.Second, 20*time.Millisecond)
		cards := func(w *world) map[string]string {
			rows, err := w.pool.Query(t.Context(), "SELECT intent_type, result_evidence#>>'{qualified_receipt,nmi,card_brand}', result_evidence#>>'{qualified_receipt,nmi,card_last4}' FROM "+pgx.Identifier{w.schema, "provider_intents"}.Sanitize()+" WHERE status = 'succeeded' AND result_evidence ? 'qualified_receipt'")
			require.NoError(t, err)
			defer rows.Close()
			out := map[string]string{}
			for rows.Next() {
				var kind, brand, last4 string
				require.NoError(t, rows.Scan(&kind, &brand, &last4))
				out[kind] = brand + " " + last4
			}
			require.NoError(t, rows.Err())
			return out
		}
		held := map[string]string{"nmi_sale": "mastercard 5454", "invoice_collection": "visa 4242"}
		require.Equal(t, held, cards(source.world))
		// The reporter is done: its stream holds nothing the archive drops.
		syncUsage(t, source.alpha, billing.SyncUsageParams{StreamID: stream, Close: true})
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source.world, func(w *world) { w.deps.NMITransport = source.deps.NMITransport })
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		require.Equal(t, held, cards(target))
		payment, err := client.Payments().Get(t.Context(), *paid.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, "5454", *payment.Card.Last4)
	})
	t.Run("OR-J31-S09/a-paid-stripe-hosted-page-invoice-moves-with-the-book", func(t *testing.T) {
		source, provider := newPaymentWorld(t)
		provider.core.SendWebhooksTo(source.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_fixture")
		sale := saleInput(t, source, provider)
		hosted := billing.CreateMyCheckoutSessionParams{Lines: sale.Lines, ExpectedTotal: sale.ExpectedTotal, Payment: &billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}
		status, raw := source.request(t, http.MethodPost, "/v1/me/checkout-sessions", source.aliceToken, hosted, map[string]string{"Idempotency-Key": "archived-hosted"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Nil(t, session.InvoiceID)
		require.NotNil(t, session.Payment.NextAction)
		require.Equal(t, "redirect_to_url", session.Payment.NextAction.Type)
		_, err := provider.core.CompleteCheckoutSession(t.Context(), strings.TrimPrefix(*session.Payment.NextAction.URL, stripemock.CheckoutURL))
		require.NoError(t, err)
		var complete *billing.CheckoutSession
		eventually(t, func() bool {
			complete, err = source.alpha.Checkouts().Get(t.Context(), session.ID)
			return err == nil && complete.Status == billing.CheckoutSessionComplete
		}, 20*time.Second, 20*time.Millisecond)
		require.NotNil(t, complete.InvoiceID)
		require.NotEmpty(t, complete.Lines)
		paid, err := source.alpha.Invoices().Get(t.Context(), *complete.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.Equal(t, &session.ID, paid.CheckoutSessionID)
		require.NotNil(t, paid.Payment.PaymentID)

		archive := archiveBytes(t, source.alpha)
		_, client := archiveTarget(t, source.world)
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		restoredSession, err := client.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionComplete, restoredSession.Status)
		require.Equal(t, complete.InvoiceID, restoredSession.InvoiceID)
		require.Equal(t, complete.Lines, restoredSession.Lines)
		restoredInvoice, err := client.Invoices().Get(t.Context(), *restoredSession.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, restoredInvoice.Status)
		require.Equal(t, &session.ID, restoredInvoice.CheckoutSessionID)
		require.Equal(t, paid.Payment.PaymentID, restoredInvoice.Payment.PaymentID)
	})
	t.Run("OR-J31-S10/a-restored-solana-pull-runs-at-its-due-time", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		// The source's poller settles the subscribe's collection, which ends
		// its watch: a pending one stays with the deployment that watches the
		// chain.
		quietFleet(t, s.world)
		eventually(t, func() bool {
			s.clock.Advance(time.Second)
			var pending int
			err := s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{s.schema, "provider_intents"}.Sanitize()+" WHERE intent_type = 'solana_pay' AND rail_state ? 'watch_ends_at'").Scan(&pending)
			return err == nil && pending == 0
		}, 20*time.Second, 100*time.Millisecond, "the poller confirms the landed subscribe")
		target, client := restoreSolanaBook(t, s, archiveBytes(t, s.alpha))
		fleet := quietFleet(t, target)
		require.NotEmpty(t, operationJobs(t, fleet), "the restore queues the pull's wake")
		// Pause the workers at each clock advance. River's JobRetry leaves a
		// running wake alone, so it could otherwise snooze against the old clock.
		require.NoError(t, fleet.Stop(t.Context()))
		sends := s.wire.sends()
		pullAt := due.Add(pullMargin)
		target.clock.advanceTo(pullAt)
		wakeOperations(t, fleet)
		require.NoError(t, fleet.Start(t.Context()))
		operations := pgx.Identifier{target.schema, "provider_intents"}.Sanitize()
		eventually(t, func() bool {
			var reason string
			err := target.pool.QueryRow(t.Context(), "SELECT last_failure_reason FROM "+operations+" WHERE intent_type = 'solana_pull' AND status = 'pending' AND blocked_by IN (SELECT id FROM "+
				pgx.Identifier{target.schema, "incidents"}.Sanitize()+" WHERE type = 'hold.controls' AND subject = 'readonly' AND state = 'open')").Scan(&reason)
			return err == nil && strings.Contains(reason, "writes are readonly")
		}, 20*time.Second, 20*time.Millisecond, "the due pull waits on the restored merchant's writes, not a retry")
		require.NoError(t, fleet.Stop(t.Context()))
		require.Equal(t, sends, s.wire.sends(), "a restored pull sends nothing before the operator arms")
		armedAt := pullAt.Add(5 * time.Minute)
		target.clock.advanceTo(armedAt)
		// Raising the writes releases the pull: the workers stopped, it runs
		// once they start.
		hostCLI(t, target, "merchant", "writes", "full", "--merchant", "id:"+client.MerchantID().String(), "--by", "critical verified operator", "--reason", "the source is stopped")
		// A restored merchant's rebills are held as a new one's: they wait for their own release.
		hostCLI(t, target, "merchant", "rebills", "release", "--merchant", "id:"+client.MerchantID().String(), "--by", "critical verified operator", "--reason", "the source is stopped")
		require.NoError(t, fleet.Start(t.Context()))
		eventually(t, func() bool {
			current, err := client.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.Equal(armedAt.Add(168*time.Hour))
		}, 20*time.Second, 20*time.Millisecond, "the restored pull renews the period once the writes are raised")
		require.Equal(t, sends+1, s.wire.sends())
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), client, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 2, "the restored subscribe payment and one renewal")
		require.EqualValues(t, 20_000_000, s.node.Balance(s.treasury.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
	})
	t.Run("OR-J31-S21/a-renewed-solana-subscription-moves-with-its-pull-and-keeps-renewing", func(t *testing.T) {
		// Alice subscribes from her wallet, and the subscribe settles.
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		merchant := s.alpha.MerchantID()
		fleet := quietFleet(t, s.world)
		eventually(t, func() bool {
			s.clock.Advance(time.Second)
			var pending int
			err := s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{s.schema, "provider_intents"}.Sanitize()+" WHERE intent_type = 'solana_pay' AND rail_state ? 'watch_ends_at'").Scan(&pending)
			return err == nil && pending == 0
		}, 20*time.Second, 100*time.Millisecond, "the poller confirms the landed subscribe")

		// The cranker pulls her first renewal.
		require.NoError(t, fleet.Stop(t.Context()))
		sends := s.wire.sends()
		s.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(pullMargin))
		renewedAt := s.clock.Now()
		wakeOperations(t, fleet)
		require.NoError(t, fleet.Start(t.Context()))
		s.renewed(t, sub, renewedAt.Add(168*time.Hour))
		require.Equal(t, sends+1, s.wire.sends())
		settleOperations(t, fleet)
		require.NoError(t, fleet.Stop(t.Context()))

		// The pull froze its agreement, fenced its signed execution and
		// settled its receipt; it is the collection of its bill.
		var pull string
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT id::text FROM "+pgx.Identifier{s.schema, "provider_intents"}.Sanitize()+
			" WHERE merchant_id = $1 AND intent_type = 'solana_pull' AND status = 'succeeded'", merchant.UUID()).Scan(&pull))
		book := func(w *world) map[string]map[string]any {
			return map[string]map[string]any{
				"pull":         archivedRow(t, w, merchant, "provider_intents", "id = $2", pull),
				"next pull":    archivedRow(t, w, merchant, "provider_intents", "intent_type = 'solana_pull' AND status = 'pending'"),
				"bill":         archivedRow(t, w, merchant, "invoices", "source_kind = 'solana_pull' AND source_key = $2", pull),
				"subscription": archivedRow(t, w, merchant, "subscriptions", "id = $2", sub.ID.UUID()),
			}
		}
		renewed := book(s.world)
		evidence, ok := renewed["pull"]["result_evidence"].(map[string]any)
		require.True(t, ok, "%v", renewed["pull"])
		require.Contains(t, renewed["pull"]["payload"], "agreement")
		require.Contains(t, evidence, "solana_receipt")
		require.NotEmpty(t, evidence["execution"])
		require.Equal(t, renewed["bill"]["id"], renewed["pull"]["invoice_id"])
		require.Equal(t, evidence["transaction_id"], renewed["pull"]["transaction_id"])
		chain, ok := renewed["subscription"]["rail_state"].(map[string]any)
		require.True(t, ok, "the subscription carries its chain state: %v", renewed["subscription"])
		require.Equal(t, s.payer.PublicKey().String(), chain["subscriber_wallet"])
		require.Contains(t, chain, "plan_created_at")
		require.NotEmpty(t, renewed["pull"]["payment_id"])

		// The merchant exports its book and restores it: the pull, its bill
		// and the subscription come through exactly.
		target, client := restoreSolanaBook(t, s, archiveBytes(t, s.alpha))
		require.Equal(t, renewed, book(target))

		// Once the operator arms it, the restored subscription renews again
		// from its scheduled pull.
		fleet = quietFleet(t, target)
		require.NoError(t, fleet.Stop(t.Context()))
		hostCLI(t, target, "merchant", "writes", "full", "--merchant", "id:"+client.MerchantID().String(), "--by", "critical verified operator", "--reason", "the source is stopped")
		hostCLI(t, target, "merchant", "rebills", "release", "--merchant", "id:"+client.MerchantID().String(), "--by", "critical verified operator", "--reason", "the source is stopped")
		sends = s.wire.sends()
		target.clock.advanceTo(renewedAt.Add(168*time.Hour + pullMargin))
		nextAt := target.clock.Now()
		wakeOperations(t, fleet)
		require.NoError(t, fleet.Start(t.Context()))
		eventually(t, func() bool {
			current, err := client.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.Equal(nextAt.Add(168*time.Hour))
		}, 20*time.Second, 20*time.Millisecond, "the restored subscription's next pull renews it")
		require.Equal(t, sends+1, s.wire.sends())
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), client, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 3, "the subscribe, the source's renewal and the destination's")
		require.EqualValues(t, 30_000_000, s.node.Balance(s.treasury.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
		settleOperations(t, fleet)
		// Both renewals' records move again.
		archiveBytes(t, client)
	})
	t.Run("schema-digest-mismatch-returns-invalid-artifact", func(t *testing.T) {
		source := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "digest-check"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)

		// Rewrite header.schema_digest to a different valid 64-hex digest and
		// recompute the footer SHA-256 so transport integrity passes.
		lines := bytes.Split(bytes.TrimSuffix(archive, []byte("\n")), []byte("\n"))
		require.GreaterOrEqual(t, len(lines), 3)
		var hdr archivewire.Header
		require.NoError(t, json.Unmarshal(lines[0], &hdr))
		replacement := strings.Repeat("0", 64)
		if hdr.SchemaDigest == replacement {
			replacement = strings.Repeat("f", 64)
		}
		hdr.SchemaDigest = replacement
		newHdr, err := json.Marshal(hdr)
		require.NoError(t, err)
		lines[0] = newHdr
		var footer archivewire.Record
		require.NoError(t, json.Unmarshal(lines[len(lines)-1], &footer))
		h := sha256.New()
		var forged bytes.Buffer
		for _, line := range lines[:len(lines)-1] {
			forged.Write(line)
			forged.WriteByte('\n')
			_, _ = h.Write(line)
			_, _ = h.Write([]byte{'\n'})
		}
		footer.Digest = hex.EncodeToString(h.Sum(nil))
		newFooter, err := json.Marshal(footer)
		require.NoError(t, err)
		forged.Write(newFooter)
		forged.WriteByte('\n')

		_, client := archiveTarget(t, source)
		_, err = importArchive(t.Context(), client, bytes.NewReader(forged.Bytes()))
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeBillingArchiveInvalidArtifact, refused.Code)

		// Destination stays empty and accepts the real archive.
		items, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, items.Items)
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
	})
}
