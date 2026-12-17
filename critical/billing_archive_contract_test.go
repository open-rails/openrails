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
	"regexp"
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
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/archivewire"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantarchive"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/solanafake"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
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
	var env string
	require.NoError(t, source.pool.QueryRow(t.Context(), "SELECT environment FROM "+pgx.Identifier{source.schema, "merchants"}.Sanitize()+" WHERE id = $1", id.UUID()).Scan(&env))
	hostCLI(t, target, "billing", "prepare-target", "--merchant", id.String(), "--slug", "restored-source", "--environment", env, "--unbound-merchants")
	catalogsFromDashboard(t, target.pool, target.schema)
	client, err := target.engine.Merchant(id)
	require.NoError(t, err)
	return target, client
}

// restoredDeclaration is the restored merchant's declaration at a target:
// the source's environment and units, which an archive does not carry.
func restoredDeclaration(source *world) billing.MerchantDeclaration {
	m := cfgMerchant(source.cfg, "alpha")
	return billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{
		Environment:      m.Environment,
		DisplayName:      "Restored",
		MerchantSettings: billing.MerchantSettings{PricingUnits: m.PricingUnits},
		EventNotices:     m.EventNotices,
	}}
}

// restoreArchive imports the source's archive into a new deployment and
// declares the restored merchant there, as an operator restores one: the
// merchant's client from then.
func restoreArchive(t *testing.T, source *world, archive []byte) (*world, *openrails.Client) {
	t.Helper()
	target, client := archiveTarget(t, source)
	_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
	require.NoError(t, err)
	return target, bindRestoredMerchant(t, source, target, client.MerchantID())
}

// bindRestoredMerchant declares the restored merchant at the target with the
// source's units, as an operator declares a restored merchant's
// configuration once its archive is in, and restarts the target on it: the
// merchant's client from then. An archive carries no configuration.
func bindRestoredMerchant(t *testing.T, source, target *world, merchant billing.MerchantID) *openrails.Client {
	t.Helper()
	require.NoError(t, target.engine.Close(t.Context()))
	target.cfg.Merchants = slices.Clone(target.cfg.Merchants)
	setCfgMerchant(&target.cfg, "restored-source", restoredDeclaration(source))
	var err error
	target.engine, err = embedded.New(t.Context(), target.cfg, target.deps)
	require.NoError(t, err)
	target.alpha, err = declaredMerchant(target.engine, "alpha")
	require.NoError(t, err)
	target.beta, err = declaredMerchant(target.engine, "beta")
	require.NoError(t, err)
	client, err := target.engine.Merchant(merchant)
	require.NoError(t, err)
	return client
}

// checkBookedSales runs the read-back of every NMI sale alpha booked from
// NMI's approval, as its verifier does, and requires NMI to confirm each: a
// sale still to be read back is an operation the archive does not move.
func checkBookedSales(t *testing.T, a *authorityWorld) {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND intent_type = 'card_sale' AND status = 'unknown_needs_verify' AND result_evidence->>'answer_booked' = 'true'", a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	require.NotEmpty(t, ids, "a sale booked from NMI's approval awaits its read-back")
	rt := internalengine.Graph(a.engine).Runtime
	for _, id := range ids {
		var row gen.BillingAction
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			row, err = rt.IntentRunner().VerifyByID(ctx, id)
			return err
		}))
		require.Equal(t, intents.StatusSucceeded, row.Status)
		require.Equal(t, "confirmed", intents.EvidenceString(row, "answer_checked"))
	}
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
		w.deps.ProviderEndpoints = embedded.ProviderEndpoints{SolanaRPCURL: s.wire.server.URL}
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
	declaration := restoredDeclaration(s.world)
	declaration.Issuer = alphaSite
	declaration.PSPs = billing.PSPs{"solana": billing.SolanaPSP{Environment: billing.EnvironmentDevnet, Treasury: s.treasury.PublicKey().String(), RPCURL: s.wire.server.URL}.PSPConfig()}
	setCfgMerchant(&cfg, "restored-source", declaration)
	target.engine, err = embedded.New(t.Context(), cfg, target.deps)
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
		grants, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(12345), Source: "critical", SourceID: "steady-upload"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source.world)
		mux := http.NewServeMux()
		require.NoError(t, openrailshttp.Mount(mux, target.engine, embedded.Routes{Auth: source.auth.Authenticator(), RouteGroups: embedded.RouteGroups{MerchantConfig: true}}))
		server := httptest.NewUnstartedServer(mux)
		server.Config.ReadTimeout = time.Second
		server.Start()
		defer server.Close()

		for _, steady := range []bool{false, true} {
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(8*time.Second)))
			_, err = fmt.Fprintf(conn, "POST /v1/billing-archive HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/x-ndjson\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", server.Listener.Addr(), source.alphaKey.Secret, len(archive))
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
			client = bindRestoredMerchant(t, source.world, target, client.MerchantID())
			walletBalance(t, client, customer, 12345, 0, 12345)
		}
	})
	t.Run("OR-J31-S23/an-archive-upload-holds-no-merchant-lock-until-the-whole-archive-has-arrived", func(t *testing.T) {
		source := newAuthorityWorld(t, fullWrites)
		customer := billing.CustomerID(uuid.New())
		grants, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(6789), Source: "critical", SourceID: "slow-upload"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source.world)
		mux := http.NewServeMux()
		require.NoError(t, openrailshttp.Mount(mux, target.engine, embedded.Routes{Auth: source.auth.Authenticator(), RouteGroups: embedded.RouteGroups{MerchantConfig: true}}))
		server := httptest.NewUnstartedServer(mux)
		server.Config.ReadTimeout = 10 * time.Second
		server.Start()
		defer server.Close()

		conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
		_, err = fmt.Fprintf(conn, "POST /v1/billing-archive HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/x-ndjson\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", server.Listener.Addr(), source.alphaKey.Secret, len(archive))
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
		_, err := source.alpha.UsageSessions().Start(t.Context(), billing.StartUsageSessionParams{Reference: "restored-running", CustomerID: running, Currency: walletUnit, RatePerHour: decCredits(100)})
		require.NoError(t, err)
		lapse := start.Add(time.Hour)
		expiring, grant := fundForBalance(t, source, 1200, &lapse)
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
		}, 10*time.Second, 20*time.Millisecond, "the restored active charge and wallet grant schedule their deadlines")
		target.clock.advanceTo(lapse)
		runBalanceDeadline(t, fleet, balanceDeadline(t, fleet, expiring, lapse))
		require.EqualValues(t, 1200, grantExpired(t, client, grant))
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
		status, raw := a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Cut access immediately", "revoke_access": true})
		require.Equal(t, http.StatusOK, status, string(raw))
		rt := internalengine.Graph(a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			var err error
			row, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Checked empty renewal order"})
			return err
		}))
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		require.Equal(t, a.clock.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano), intents.EvidenceString(row, "cancel_revoked_access_at"))
		require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
		checkBookedSales(t, a)
		archive := archiveBytes(t, a.alpha)
		target, client := archiveTarget(t, a.world, func(w *world) { w.deps.NMITransport = a.deps.NMITransport })
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		var evidence []byte
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT result_evidence FROM "+pgx.Identifier{target.schema, "actions"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), row.ID).Scan(&evidence))
		require.JSONEq(t, string(row.ResultEvidence), string(evidence))
		row.ResultEvidence = evidence
		require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
	})
	t.Run("OR-J31-S01/empty-target-restore-preserves-ledger-and-resets-destination-stream", func(t *testing.T) {
		actor, provider := newPaymentWorld(t)
		source := actor.world
		status, raw := actor.request(t, "POST", "/v1/me/checkout-sessions", actor.aliceToken, saleInput(t, actor, provider), map[string]string{"Idempotency-Key": "archive-settled"})
		require.Equal(t, 201, status, string(raw))
		require.Len(t, provider.effects(t), 1)
		customer := billing.CustomerID(uuid.New())
		grants, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(12345), Source: "critical", SourceID: "archive-credit"}})
		require.NoError(t, err)
		lines := []billing.LowBalanceLine{{Currency: walletUnit, Amount: ptr(decCredits(15))}}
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
		require.NotEmpty(t, before.Data)
		archive := archiveBytes(t, source.alpha)
		require.NotContains(t, string(archive), "archive-contact@directory.invalid")
		var inbox *notifypg.Store
		targetWorld, target := archiveTarget(t, source, accountInbox(t, &inbox))
		receipt, err := importArchive(t.Context(), target, bytes.NewReader(archive))
		require.NoError(t, err)
		// The merchant's invoice numbering moves with its book: the
		// destination's next invoice continues past every restored one.
		numbering := func(w *world) (next, highest int64) {
			t.Helper()
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT s.next_number, (SELECT max(i.number) FROM "+booksTable(w, "invoices")+" i WHERE i.merchant_id = s.merchant_id) FROM "+
				booksTable(w, "merchant_document_sequences")+" s WHERE s.merchant_id = $1 AND s.doc_kind = 'invoice'", source.alpha.MerchantID().UUID()).Scan(&next, &highest))
			return next, highest
		}
		next, highest := numbering(source)
		require.Positive(t, highest)
		same(t, highest+1, next)
		restoredNext, restoredHighest := numbering(targetWorld)
		same(t, next, restoredNext)
		same(t, highest, restoredHighest)
		require.Equal(t, source.alpha.MerchantID(), receipt.MerchantID)
		require.NotEmpty(t, receipt.Digest)
		require.Positive(t, receipt.Rows)
		require.False(t, receipt.AlreadyImported)
		require.Equal(t, importedHistory(source), importedHistory(targetWorld), "an imported grant's window, its end corrected, restores exactly")
		access, err := target.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"archive:comp"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["archive:comp"])
		require.Empty(t, customerNoticeJobs(t, targetWorld), "a financial restore queues no notice")
		require.Empty(t, accountNotices(t, inbox, actor.alice.ID), "a financial restore must not replay old inbox messages")
		after, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), target, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, after.Items, 1)
		require.Equal(t, grants[0].ID, after.Items[0].ID)
		gotPrice, err := invoke[*billing.Price](t.Context(), target, "GetPrice", price.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), gotPrice.UnitAmount)
		// The target's log holds only what it raised since: its incidents about
		// the merchant it does not declare yet, as its configuration loads.
		events, err := invoke[*billing.EventPage](t.Context(), target, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		for _, event := range events.Data {
			require.True(t, strings.HasPrefix(event.Type, "incident."), "deployment event-log rows are not portable billing records: %s", event.Type)
			require.False(t, slices.ContainsFunc(before.Data, func(e billing.Event) bool { return e.ID == event.ID }), "no source event is copied")
		}
		_, err = invoke[*billing.EventPage](t.Context(), target, "ListEvents", billing.EventListParams{Cursor: before.NextCursor, Limit: 100})
		var expired *billing.StatusError
		require.ErrorAs(t, err, &expired)
		require.Equal(t, http.StatusGone, expired.Status)
		require.Equal(t, billing.CodeEventCursorExpired, expired.Code)
		sourceEvents, err := invoke[*billing.EventPage](t.Context(), source.alpha, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		same(t, before.Data, sourceEvents.Data)
		// Its configuration declared, its units are its own again.
		target = bindRestoredMerchant(t, source, targetWorld, target.MerchantID())
		walletBalance(t, target, customer, 12345, 0, 12345)
		restored, err := target.Customers().Get(t.Context(), customer)
		require.NoError(t, err)
		require.Equal(t, lines, restored.Settings.LowBalanceLines)
		require.Nil(t, restored.Contact, "the destination directory provisions its own copy")
		require.Len(t, restored.CreditBalances, 1, "its CREDITS wallet, the alert preference its setting")
		replay, err := importArchive(t.Context(), target, bytes.NewReader(archive))
		require.NoError(t, err)
		require.True(t, replay.AlreadyImported)
		require.Equal(t, receipt.Digest, replay.Digest)
		walletBalance(t, target, customer, 12345, 0, 12345)
		t.Run("a-restored-stream-uses-a-new-wake-id", func(t *testing.T) {
			var ep *noticeEndpoint
			source := newWorld(t, fullWrites, eventNoticesTo(t, &ep))
			mid := source.alpha.MerchantID()
			hostFact(t, configuredDB(t, source), mid, "source-first")
			sourceFleet := manualFleet(t, source)
			noticesSettle(t, sourceFleet, ep, []int64{1})
			first, err := invoke[*billing.EventPage](t.Context(), source.alpha, "ListEvents", billing.EventListParams{})
			require.NoError(t, err)
			require.Len(t, first.Data, 1)
			require.NoError(t, sourceFleet.Stop(t.Context()))
			archive := archiveBytes(t, source.alpha)
			require.NoError(t, source.engine.Close(t.Context()))

			targetWorld, target := archiveTarget(t, source)
			target = bindRestoredMerchant(t, source, targetWorld, mid)
			_, err = importArchive(t.Context(), target, bytes.NewReader(archive))
			require.NoError(t, err)
			_, err = invoke[*billing.EventPage](t.Context(), target, "ListEvents", billing.EventListParams{Cursor: first.NextCursor})
			var expired *billing.StatusError
			require.ErrorAs(t, err, &expired)
			require.Equal(t, http.StatusGone, expired.Status)
			require.Equal(t, billing.CodeEventCursorExpired, expired.Code)

			setWritePosture(t, targetWorld, "readonly", mid)
			database := internalengine.Graph(targetWorld.engine).Runtime.DB
			require.Zero(t, streamHead(t, database, mid), "restore starts a fresh stream")
			hostFact(t, database, mid, "target-first")
			require.Equal(t, int64(1), streamHead(t, database, mid))
			targetFleet := manualFleet(t, targetWorld)
			eventually(t, func() bool {
				jobs := eventNoticeJobs(t, targetFleet)
				return len(jobs) == 1 && jobs[0].State == rivertype.JobStateScheduled
			}, 20*time.Second, 20*time.Millisecond, "the restored book holds its notice until armed")
			require.Equal(t, []int64{1}, ep.accepted(), "the restored book is silent while held")
			ep.fail(1)
			setWritePosture(t, targetWorld, "full", mid)
			noticesSettle(t, targetFleet, ep, []int64{1, 1})
			got, _ := ep.deliveries()
			require.Len(t, got, 3, "source, failed target attempt, and successful target retry")
			require.False(t, got[1].accepted)
			require.Equal(t, got[0].notice, got[2].notice, "both epochs deliver the same position and body")
			require.Equal(t, got[1].id, got[2].id, "the target retries with the same ID")
			assert.NotEqual(t, got[0].id, got[2].id, "source and target position 1 have different IDs")
			scheduled := map[string]bool{}
			for _, delivery := range got {
				if delivery.accepted {
					scheduled[delivery.id] = true
				}
			}
			assert.Len(t, scheduled, 2, "a receiver deduplicating by ID schedules both wakes")
		})
	})
	t.Run("OR-J31-S02/wrong-merchant-corrupt-and-occupied-target-refuse-atomically", func(t *testing.T) {
		source := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "archive-source"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source)
		// Re-preparing with the same environment is idempotent; a conflicting
		// environment is refused rather than rebinding the destination row.
		hostCLI(t, target, "billing", "prepare-target", "--merchant", client.MerchantID().String(), "--slug", "restored-source", "--environment", "test", "--unbound-merchants")
		out, err := hostCLIResult(t, target, "billing", "prepare-target", "--merchant", client.MerchantID().String(), "--slug", "restored-source", "--environment", "live", "--unbound-merchants")
		require.Error(t, err, "conflicting environment must refuse: %s", out)
		require.Contains(t, out, "restore destination identity conflict")
		// A test archive cannot be restored into a live destination book.
		liveTarget := newWorld(t)
		hostCLI(t, liveTarget, "billing", "prepare-target", "--merchant", client.MerchantID().String(), "--slug", "restored-live", "--environment", "live", "--unbound-merchants")
		liveClient, err := liveTarget.engine.Merchant(client.MerchantID())
		require.NoError(t, err)
		_, err = importArchive(t.Context(), liveClient, bytes.NewReader(archive))
		var envMismatch *billing.StatusError
		require.ErrorAs(t, err, &envMismatch)
		require.Equal(t, http.StatusConflict, envMismatch.Status)
		require.Equal(t, billing.CodeBillingArchiveMerchantMismatch, envMismatch.Code)
		liveItems, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), liveClient, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, liveItems.Items)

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
		client = bindRestoredMerchant(t, source, target, client.MerchantID())
		_, err = client.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(700), Source: "critical", SourceID: "already-here"}})
		require.NoError(t, err)
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.Error(t, err)
		walletBalance(t, client, customer, 700, 0, 700)
		grants, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, grants.Items, 1)
		require.Equal(t, ptr("already-here"), grants.Items[0].SourceID)
	})
	t.Run("OR-J31-S17/a-destination-holding-any-merchant-table-is-not-empty", func(t *testing.T) {
		source := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "archive-source"}})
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
		var destructiveArmed bool
		readControls := func() error {
			return target.pool.QueryRow(t.Context(), "SELECT writes, destructive_armed FROM "+merchants+" WHERE id=$1", merchant).
				Scan(&writes, &destructiveArmed)
		}
		require.NoError(t, readControls())
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err, "the same destination emptied takes the restore")
		require.NoError(t, readControls())
		require.Equal(t, "readonly", writes)
		require.False(t, destructiveArmed)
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
		declaration := restoredDeclaration(source.world)
		declaration.Issuer = alphaSite
		declaration.PSPs = billing.PSPs{"stripe": billing.StripePSP{AccountID: "acct_e2e", Environment: billing.EnvironmentTest, SecretKey: "sk_test_critical", WebhookSigningSecret: "whsec_critical_fixture", PublishableKey: "pk_test_critical"}.PSPConfig()}
		setCfgMerchant(&cfg, "restored-source", declaration)
		deps := target.deps
		page := declareCheckoutPage(t, &cfg, &deps)
		target.engine, err = embedded.New(t.Context(), cfg, deps)
		require.NoError(t, err)
		client, err = target.engine.Merchant(source.alpha.MerchantID())
		require.NoError(t, err)
		serveCheckoutPage(t, page, target.engine)
		customer := billing.CustomerID(uuid.MustParse(source.alice.ID))
		request := billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: input.Lines, PayURL: &billing.CheckoutPayURLParams{SuccessURL: alphaSite + "/done"}}
		_, err = client.Checkouts().Create(t.Context(), request, openrails.WithIdempotencyKey("destination-checkout"))
		var held *billing.StatusError
		require.ErrorAs(t, err, &held)
		require.Equal(t, billing.CodeProviderWritesDisabled, held.Code)
		require.Len(t, provider.effects(t), 1)
		// Final source writers really stop before the operator authorizes the copy.
		require.NoError(t, source.engine.Close(context.Background()))
		hostCLI(t, target, "merchant", "writes", "full", "--merchant", "id:"+client.MerchantID().String(), "--by", "critical verified operator", "--reason", "the source is stopped")
		session, err := client.Checkouts().Create(t.Context(), request, openrails.WithIdempotencyKey("destination-after-arm"))
		require.NoError(t, err)
		require.NotNil(t, session.PayURL)
		address, err := url.Parse(*session.PayURL)
		require.NoError(t, err)
		payment := billing.PayParams{ExpectedTotal: decUSD(30_000_000), Payment: billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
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
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "held-work"}})
		require.NoError(t, err)
		// A live gate holds usage for an open request.
		stream := newStream()
		syncUsage(t, source.alpha, billing.SyncUsageParams{SessionID: stream, Holds: []billing.UsageHold{{CustomerID: customer, Allowance: "quota", Unit: "units", Amount: decQty(600)}}})
		var partial bytes.Buffer
		err = exportArchive(t.Context(), source.alpha, &partial)
		require.Error(t, err)
		require.Empty(t, partial.Bytes())
		walletBalance(t, source.alpha, customer, 1000, 0, 1000)
		status, raw := source.request(t, "POST", "/v1/me/checkout-sessions", source.aliceToken, saleInput(t, source, provider), map[string]string{"Idempotency-Key": "after-failed-export"})
		require.Equal(t, 201, status, string(raw))
		require.Len(t, provider.effects(t), 1)
		syncUsage(t, source.alpha, billing.SyncUsageParams{SessionID: stream, Close: true})
		walletBalance(t, source.alpha, customer, 1000, 0, 1000)
		require.NotEmpty(t, archiveBytes(t, source.alpha))
	})
	t.Run("OR-J31-S25/a-stream-lapsed-on-the-business-clock-holds-no-export", func(t *testing.T) {
		// The business clock leads the database's: a stream lives by the
		// business clock alone.
		source, _ := newPaymentWorld(t)
		source.clock.Advance(24 * time.Hour)
		customer := billing.CustomerID(uuid.MustParse(source.alice.ID))
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "held-work"}})
		require.NoError(t, err)
		stream := newStream()
		syncUsage(t, source.alpha, billing.SyncUsageParams{SessionID: stream, Holds: []billing.UsageHold{{CustomerID: customer, Allowance: "quota", Unit: "units", Amount: decQty(600)}}})
		var refused *billing.StatusError
		require.ErrorAs(t, exportArchive(t.Context(), source.alpha, io.Discard), &refused, "a live gate's holds keep the merchant")
		require.Equal(t, billing.CodeBillingArchiveUnsupportedState, refused.Code)
		require.Equal(t, "usage_streams", refused.Metadata["table"])
		// The gate stops syncing: past its lifetime the stream holds nothing.
		source.clock.Advance(allowances.StreamLifetime + time.Second)
		require.NotEmpty(t, archiveBytes(t, source.alpha))
	})
	t.Run("OR-J31-S26/a-card-number-in-any-text-refuses-the-export-and-the-restore", func(t *testing.T) {
		// SAQ A: an archive is one more door into OpenRails' tables, so no card
		// number or secret goes out or comes in through one, whichever column
		// holds it.
		source := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "screened"}})
		require.NoError(t, err)
		memo := func(v *string) {
			tag, err := source.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{source.schema, "customers"}.Sanitize()+
				" SET invoice_collection_method='send_invoice', invoice_net_terms_days=30, invoice_memo=$3 WHERE merchant_id=$1 AND id=$2", source.alpha.MerchantID().UUID(), customer.UUID(), v)
			require.NoError(t, err)
			require.EqualValues(t, 1, tag.RowsAffected())
		}
		// A card number the source holds refuses its export, which names the
		// table and never the number.
		memo(ptr("card 4111 1111 1111 1111"))
		err = exportArchive(t.Context(), source.alpha, io.Discard)
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusConflict, refused.Status)
		require.Equal(t, billing.CodeBillingArchiveUnsupportedState, refused.Code)
		require.Equal(t, "customers", refused.Metadata["table"])
		require.NotContains(t, refused.Error(), "4111")
		memo(nil)
		archive := archiveBytes(t, source.alpha)

		// An archive carrying one is refused whole, however COPY spells it and
		// whichever key holds it: an exemption is its own column's and path's.
		// A value of another type is refused before PostgreSQL could quote it
		// into its log.
		target, client := archiveTarget(t, source)
		forgedCustomer := `invoice_collection:customer:` + uuid.NewString() + `:6deaa6624932193858afdeb8fde84697ebf9b64b5631a638927cdd69d0260f50`
		for _, forged := range []struct{ table, column, value string }{
			{"customers", "invoice_memo", `card 4111\0401111 1111 1111`},
			{"customers", "invoice_po_number", `\x34111111111111111`},
			{"customers", "invoice_billing_contacts", `[{"name": "4111111111111111", "email": "billing@critical.invalid"}]`},
			{"customers", "invoice_po_number", "sk_live_critical"},
			{"customers", "invoice_po_number", "rk_live_critical"},
			{"customers", "invoice_po_number", "whsec_critical"},
			{"customers", "invoice_po_number", "vault hvs.CAESIcritical"},
			{"customers", "invoice_tax", `{"amount": "4111111111111111"}`},
			{"customers", "invoice_tax", `{"n": 4111111111111111}`},
			{"customers", "invoice_tax", `{"n": 4.111111111111111e15}`},
			{"customers", "invoice_tax", `{"rail": "solana", "plan_id": "4111111111111111"}`},
			{"customers", "invoice_tax", `{"request_fingerprint": "4111111111111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`},
			{"customers", "invoice_tax", `{"phone": "+4222222222222"}`},
			{"customers", "invoice_tax", `{"checkout_url": "https://pay.critical.invalid/?signature=6deaa6624932193858afdeb8fde84697ebf9b64b5631a638927cdd69d0260f50&u=4111 1111 1111 1111"}`},
			{"customers", "default_payment_method_id", "4111-1111-1111-1111-1111-1111-1111-1111"},
			{"customers", "created_at", "4111 1111 1111 1111"},
			{"credit_transactions", "source_id", forgedCustomer},
		} {
			name := forged.table + "." + forged.column + " " + forged.value
			edited := forgedArchive(t, archive, forged.table, func(row map[string]*string) { row[forged.column] = &forged.value })
			require.NotEqual(t, archive, edited, name)
			_, err = importArchive(t.Context(), client, bytes.NewReader(edited))
			require.ErrorAs(t, err, &refused, name)
			require.Equal(t, http.StatusBadRequest, refused.Status, name)
			require.Equal(t, billing.CodeBillingArchiveInvalidArtifact, refused.Code, name)
			require.Equal(t, forged.table, refused.Metadata["table"], name)
		}
		var held int
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{target.schema, "customers"}.Sanitize()+" WHERE merchant_id=$1", client.MerchantID().UUID()).Scan(&held))
		require.Zero(t, held, "a refused archive writes nothing")
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
	})
	t.Run("OR-J31-S27/an-open-card-capture-refuses-the-export-and-its-secret-the-restore", func(t *testing.T) {
		// A HyperSwitch card save holds the SDK authorization, sealed for this
		// deployment, until it completes or expires: it never leaves in an
		// archive, and none comes in with one.
		a, _ := newNMIWorld(t, func(w *world) {
			hyperswitch := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, _ *http.Request) {
				http.Error(out, "fixture answers nothing", http.StatusServiceUnavailable)
			}))
			t.Cleanup(hyperswitch.Close)
			w.cfg.HyperSwitch = billing.HyperSwitchConfig{APIBaseURL: hyperswitch.URL, SDKURL: hyperswitch.URL + "/sdk"}
			merchant := cfgMerchant(w.cfg, "alpha")
			merchant.CardVaults = billing.CardVaults{"hs": {Kind: billing.CardVaultHyperSwitch, Environment: billing.EnvironmentTest, AccountID: "merchant_critical",
				Settings: map[string]any{"public_api_key": "pk_snd_critical", "profile_id": "pro_critical"}, Secrets: map[string]string{"api_key": "snd_critical_private"}}}
			merchant.PSPs["hs"] = billing.NMIPSP{GatewayID: "critical-hyperswitch", Environment: billing.EnvironmentTest, CardVault: "hs", SecurityKey: "critical-hs-key", WebhookSigningSecret: "critical-hs-webhook"}.PSPConfig()
			setCfgMerchant(&w.cfg, "alpha", merchant)
		})
		mid := a.alpha.MerchantID().UUID()
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "captured"}})
		require.NoError(t, err)
		table := func(name string) string { return pgx.Identifier{a.schema, name}.Sanitize() }
		var custodian, psp uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+table("card_vaults")+" WHERE merchant_id=$1 AND kind='hyperswitch'", mid).Scan(&custodian))
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+table("psps")+" WHERE merchant_id=$1 AND key='hs'", mid).Scan(&psp))
		// The save as the purchase service opens it (CreateCapturedPaymentMethod).
		capture, err := json.Marshal(models.CardCapture{MerchantID: mid, CustomerID: customer.UUID(), PSPID: psp, CustodianID: custodian, Environment: "test",
			AccountID: "merchant_critical", ProfileID: "pro_critical", PublicAPIKey: "pk_snd_critical", APIBaseURL: "https://hyperswitch.critical.invalid", SDKURL: "https://hyperswitch.critical.invalid/sdk",
			VendorCustomerID: "cus_critical", VendorSessionID: "ses_critical", ExpiresAt: a.clock.Now().Add(15 * time.Minute).UTC().Truncate(time.Microsecond), SecretCiphertext: "sealed-sdk-authorization"})
		require.NoError(t, err)
		method := uuid.New()
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+table("payment_methods")+" (id,merchant_id,customer_id,rail,custodian,card_vault_id,charge_via,status,setup_ref,capture,created_at,updated_at) "+
			"VALUES ($1,$2,$3,'nmi','hyperswitch',$4,'pan_proxy','requires_action','ses_critical',$5,now(),now())", method, mid, customer.UUID(), custodian, capture)
		require.NoError(t, err)
		err = exportArchive(t.Context(), a.alpha, io.Discard)
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusConflict, refused.Status)
		require.Equal(t, billing.CodeBillingArchiveUnsupportedState, refused.Code)
		require.Equal(t, "payment_methods", refused.Metadata["table"])

		// Expired (ExpireCapturedPaymentMethod), its binding moves without the secret.
		_, err = a.pool.Exec(t.Context(), "UPDATE "+table("payment_methods")+" SET status='removed', setup_ref=NULL, capture=capture-'secret_ciphertext' WHERE merchant_id=$1 AND id=$2", mid, method)
		require.NoError(t, err)
		archive := archiveBytes(t, a.alpha)
		require.NotContains(t, string(archive), "sealed-sdk-authorization")
		target, client := archiveTarget(t, a.world, func(w *world) { w.deps.NMITransport = a.deps.NMITransport })
		for name, edit := range map[string]func(string) string{
			"secret": func(v string) string {
				return `{"secret_ciphertext": "sealed-sdk-authorization", ` + strings.TrimPrefix(v, "{")
			},
			"unknown key": func(v string) string { return `{"api_key": "snd_critical_private", ` + strings.TrimPrefix(v, "{") },
			// encoding/json would read the last of these, in any case, as none.
			"case variant": func(v string) string {
				return `{"secret_ciphertext": "sealed-sdk-authorization", ` + strings.TrimSuffix(strings.TrimPrefix(v, "{"), "}") + `, "SECRET_CIPHERTEXT": ""}`
			},
		} {
			forged := forgedArchive(t, archive, "payment_methods", func(row map[string]*string) {
				if v := row["capture"]; v != nil {
					row["capture"] = new(edit(*v))
				}
			})
			require.NotEqual(t, archive, forged, name)
			_, err = importArchive(t.Context(), client, bytes.NewReader(forged))
			require.ErrorAs(t, err, &refused, name)
			require.Equal(t, billing.CodeBillingArchiveInvalidArtifact, refused.Code, name)
			require.Equal(t, "payment_methods", refused.Metadata["table"], name)
		}
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		var restored []byte
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT capture FROM "+pgx.Identifier{target.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2", mid, method).Scan(&restored))
		require.Contains(t, string(restored), "ses_critical")
		require.NotContains(t, string(restored), "secret_ciphertext")
	})
	t.Run("OR-J31-S29/a-landed-archive-replays-after-its-schema-moves-and-a-new-one-is-refused", func(t *testing.T) {
		source := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		_, err := source.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "digest-check"}})
		require.NoError(t, err)
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source)

		// An archive of another schema is refused, and writes nothing.
		lines := bytes.Split(bytes.TrimSuffix(archive, []byte("\n")), []byte("\n"))
		var header archivewire.Header
		require.NoError(t, json.Unmarshal(lines[0], &header))
		header.SchemaDigest = strings.Repeat("0", 64)
		lines[0], err = json.Marshal(header)
		require.NoError(t, err)
		_, err = importArchive(t.Context(), client, bytes.NewReader(resealedArchive(t, lines)))
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeBillingArchiveInvalidArtifact, refused.Code)
		items, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, items.Items)
		landed, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)

		// The destination's schema moves on; the same archive still replays.
		_, err = target.pool.Exec(t.Context(), "ALTER TABLE "+pgx.Identifier{target.schema, "subscription_changes"}.Sanitize()+" ADD COLUMN critical_added text")
		require.NoError(t, err)
		replay, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		require.True(t, replay.AlreadyImported)
		require.Equal(t, landed.Digest, replay.Digest)
	})
}

// What moves with a merchant's book: each kind of record an archive carries
// and restores.
func TestBillingArchiveMoves(t *testing.T) {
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
				pgx.Identifier{w.schema, "actions"}.Sanitize()+" o JOIN "+pgx.Identifier{w.schema, "payments"}.Sanitize()+
				" r ON r.merchant_id = o.merchant_id AND r.refunded_payment_id = o.payment_id WHERE o.merchant_id = $1 AND o.intent_type = 'refund' AND o.payment_id = $2",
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
		checkBookedSales(t, a)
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
		armDestructive(t, a, true)
		_, book := soleProduct(t, a, "held-book", amount("5 USD"), nil, nil)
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
		inFlight := "SELECT (SELECT count(*) FROM " + table("actions") + " WHERE status NOT IN ('succeeded','failed_terminal','expired','superseded','discarded'))" +
			" + (SELECT count(*) FROM " + table("payment_collections") + " WHERE status = 'requires_action')" +
			" + (SELECT count(*) FROM " + table("payments") + " WHERE status = 'pending')" +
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
		u, err := a.auth.Users().Create(t.Context(), iam.NewUser{Email: "flexformbuyer411@example.com", Username: "flexformbuyer411", Password: authtest.Password, EmailVerified: true})
		require.NoError(t, err)
		buyer := authtest.User{User: u, Email: "flexformbuyer411@example.com", Password: authtest.Password}
		price := ccbillMemberPrice(t, a.alpha)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", signIn(t, a.auth, buyer).AccessToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}},
			ExpectedTotal: ptr(decUSD(10_000_000)), Payment: &billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "archived-ccbill"})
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
			return archivedRow(t, w, a.alpha.MerchantID(), "payment_collections", "checkout_session_id = $2", session.ID.UUID())
		}
		paid := attempt(a.world)
		require.Equal(t, "succeeded", paid["status"])
		require.Equal(t, "ccbill_flexform", paid["collection_type"])
		state, ok := paid["rail_state"].(map[string]any)
		require.True(t, ok, "%v", paid)
		require.Equal(t, "critical-flex", state["flex_id"])
		require.Equal(t, buyer.Username, state["username"])
		require.Equal(t, "720", state["interval_hours"])
		require.Contains(t, state, "recurring_billing_option_id")
		require.Contains(t, state, "price_id")

		// The book exports and restores with the collection as it stood. The
		// signature is exempt, and only it: a card number as the buyer's name in
		// the same state refuses the whole archive.
		archive := archiveBytes(t, a.alpha)
		target, client := archiveTarget(t, a.world)
		checkoutURL := regexp.MustCompile(`("checkout_url": "[^"]*)"`)
		for name, edit := range map[string]func(string) string{
			"buyer": func(v string) string {
				return strings.ReplaceAll(v, `"username": "`+buyer.Username+`"`, `"username": "4111111111111111"`)
			},
			// The rest of the signed link is read as written.
			"link": func(v string) string { return checkoutURL.ReplaceAllString(v, `${1}&note=4111 1111 1111 1111"`) },
		} {
			forged := forgedArchive(t, archive, "payment_collections", func(row map[string]*string) {
				if v := row["rail_state"]; v != nil {
					row["rail_state"] = new(edit(*v))
				}
			})
			require.NotEqual(t, archive, forged, name)
			_, err = importArchive(t.Context(), client, bytes.NewReader(forged))
			var refused *billing.StatusError
			require.ErrorAs(t, err, &refused, name)
			require.Equal(t, billing.CodeBillingArchiveInvalidArtifact, refused.Code, name)
			require.Equal(t, "payment_collections", refused.Metadata["table"], name)
		}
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
	t.Run("OR-J31-S06/nmi-receipts-naming-their-card-move-with-the-book", func(t *testing.T) {
		source, provider, customer := usageBillingWorld(t, false)
		// A sale and a usage collection, each holding the receipt that names the card NMI reported.
		product, err := invoke[*billing.Product](t.Context(), source.alpha, "CreateProduct", billing.CreateProductParams{Key: "archived-download", DisplayName: "Download", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"download:owned"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), source.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "archived-download", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(9_990_000)}})
		require.NoError(t, err)
		sale := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(9_990_000)), Reusable: ptr(false),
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
			rows, err := w.pool.Query(t.Context(), "SELECT intent_type, result_evidence#>>'{qualified_receipt,nmi,card_brand}', result_evidence#>>'{qualified_receipt,nmi,card_last4}' FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+" WHERE status = 'succeeded' AND result_evidence ? 'qualified_receipt'")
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
		held := map[string]string{"card_sale": "mastercard 5454", "invoice_collection": "visa 4242"}
		require.Equal(t, held, cards(source.world))
		// The reporter is done: its stream holds nothing the archive drops.
		syncUsage(t, source.alpha, billing.SyncUsageParams{SessionID: stream, Close: true})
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
			err := s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{s.schema, "payment_collections"}.Sanitize()+" WHERE collection_type = 'solana_pay' AND rail_state ? 'watch_ends_at'").Scan(&pending)
			return err == nil && pending == 0
		}, 20*time.Second, 100*time.Millisecond, "the poller confirms the landed subscribe")
		archive := archiveBytes(t, s.alpha)
		// A pull whose key names another episode is the archive's fault.
		_, refusing := archiveTarget(t, s.world, func(w *world) {
			w.deps.ProviderEndpoints = embedded.ProviderEndpoints{SolanaRPCURL: s.wire.server.URL}
			w.cfg.Solana = billing.SolanaConfig{Crankers: []billing.SolanaCrankerConfig{{Mode: "local_keypair", PrivateKey: s.cranker.PrivateKey.String()}}}
		})
		forged := forgedArchive(t, archive, "actions", func(row map[string]*string) {
			if v := row["intent_type"]; v != nil && *v == "solana_pull" {
				row["idempotency_key"] = new(*row["idempotency_key"] + "0")
			}
		})
		require.NotEqual(t, archive, forged)
		_, err := importArchive(t.Context(), refusing, bytes.NewReader(forged))
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeBillingArchiveInvalidArtifact, refused.Code)
		require.Equal(t, "actions", refused.Metadata["table"])
		// Even if an archive header is forged to claim live, restoring a
		// devnet Solana PSP into a live book is refused atomically.
		liveSolana := newWorld(t)
		hostCLI(t, liveSolana, "billing", "prepare-target", "--merchant", s.alpha.MerchantID().String(), "--slug", "restored-live-solana", "--environment", "live", "--unbound-merchants")
		liveSolanaClient, err := liveSolana.engine.Merchant(s.alpha.MerchantID())
		require.NoError(t, err)
		forgedLiveLines := bytes.Split(bytes.TrimSuffix(archive, []byte("\n")), []byte("\n"))
		var forgedLiveHdr archivewire.Header
		require.NoError(t, json.Unmarshal(forgedLiveLines[0], &forgedLiveHdr))
		forgedLiveHdr.Environment = string(billing.MerchantEnvironmentLive)
		forgedLiveLines[0], err = json.Marshal(forgedLiveHdr)
		require.NoError(t, err)
		_, err = importArchive(t.Context(), liveSolanaClient, bytes.NewReader(resealedArchive(t, forgedLiveLines)))
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeBillingArchiveInvalidArtifact, refused.Code)
		require.Equal(t, "psps", refused.Metadata["table"])
		target, client := restoreSolanaBook(t, s, archive)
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
		operations := pgx.Identifier{target.schema, "actions"}.Sanitize()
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
			err := s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{s.schema, "payment_collections"}.Sanitize()+" WHERE collection_type = 'solana_pay' AND rail_state ? 'watch_ends_at'").Scan(&pending)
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
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT id::text FROM "+pgx.Identifier{s.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND intent_type = 'solana_pull' AND status = 'succeeded'", merchant.UUID()).Scan(&pull))
		book := func(w *world) map[string]map[string]any {
			return map[string]map[string]any{
				"pull":         archivedRow(t, w, merchant, "actions", "id = $2", pull),
				"next pull":    archivedRow(t, w, merchant, "actions", "intent_type = 'solana_pull' AND status = 'pending'"),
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
		require.NotEmpty(t, renewed["pull"]["collection_bound_at"])
		require.NotEmpty(t, evidence["transaction_id"])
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
	t.Run("OR-J31-S28/a-restored-subscription-derives-whether-a-saved-card-pays-it", func(t *testing.T) {
		// card_subscription follows from a subscription's rail and policy; a
		// restore sets it as its writers do, not as the source held it.
		a, _, sub := nmiEngineMembership(t)
		subscriptions := pgx.Identifier{a.schema, "subscriptions"}.Sanitize()
		var card bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT card_subscription FROM "+subscriptions+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&card))
		require.True(t, card, "an NMI subscription OpenRails collects is paid by a saved card")
		_, err := a.pool.Exec(t.Context(), "UPDATE "+subscriptions+" SET card_subscription=false WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NoError(t, err)
		checkBookedSales(t, a)
		archive := archiveBytes(t, a.alpha)
		target, client := archiveTarget(t, a.world, func(w *world) { w.deps.NMITransport = a.deps.NMITransport })
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT card_subscription FROM "+pgx.Identifier{target.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&card))
		require.True(t, card, "the restore derives it from rail and collection policy")
	})
	t.Run("OR-J31-S30/an-imported-member-awaiting-its-schedule-moves-with-the-book", func(t *testing.T) {
		// A member an import knows only by a charge keeps access while a read
		// finds the schedule: its subscription has no binding yet.
		c := newClaimWorld(t)
		eve := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		charge := c.p.core.AddScheduleSale(eve.schedule, eve.start)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{{SourceID: "sub-eve", Customer: eve.customer, Price: c.price, Rail: "nmi", RailTransactionID: charge.TransactionID}}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		waiting := onlySubscription(t, c.a.alpha, eve.customer)
		require.Nil(t, waiting.RailSubscriptionID, "it awaits its schedule")
		archive := archiveBytes(t, c.a.alpha)
		_, client := archiveTarget(t, c.a.world, func(w *world) { w.deps.NMITransport = c.a.deps.NMITransport })
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		kept := onlySubscription(t, client, eve.customer)
		require.Equal(t, waiting.ID, kept.ID)
		require.Nil(t, kept.RailSubscriptionID)
	})
	t.Run("OR-J31-S31/a-card-removal-set-aside-moves-with-the-book", func(t *testing.T) {
		// The merchant's writes hold a card's removal and an operator sets it
		// aside: the removal never ran, and keeps only its request.
		a, journal := newNMIWorld(t)
		quietFleet(t, a.world)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
			PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001"),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		operator(t, a.world, "writes", "readonly", merchantRef(a.alpha.MerchantID()), "processor review")
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+method.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		removal := readCardRemoval(t, raw)
		canceled, err := invoke[*billing.ProviderOperationCancelResult](t.Context(), a.alpha, "CancelProviderOperations", billing.CancelProviderOperationsParams{IDs: []billing.ProviderOperationID{removal.Reference}, Reason: "set aside by hand"})
		require.NoError(t, err)
		require.Len(t, canceled.Canceled, 1)
		operator(t, a.world, "writes", "full", merchantRef(a.alpha.MerchantID()), "review done")
		archive := archiveBytes(t, a.alpha)
		target, client := archiveTarget(t, a.world, func(w *world) { w.deps.NMITransport = a.deps.NMITransport })
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		var kept string
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{target.schema, "actions"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2",
			client.MerchantID().UUID(), uuid.UUID(removal.Reference)).Scan(&kept))
		require.Equal(t, "superseded", kept)
	})
	t.Run("OR-J31-S32/a-derived-vault-id-that-looks-like-a-card-moves-with-the-book", func(t *testing.T) {
		// A server card entry derives its NMI vault and billing ids, 18 digits
		// (intents.CardVaultID), about one in 26 of which passes the card scan.
		a, journal := newNMIWorld(t)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
			PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001"),
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		const derived = "411111111111111118"
		require.True(t, cardguard.ContainsPAN(derived), "the fixture passes the card scan")
		methods := func(w *world) string { return pgx.Identifier{w.schema, "payment_methods"}.Sanitize() }
		_, err = a.pool.Exec(t.Context(), "UPDATE "+methods(a.world)+" SET rail_customer_ref=$3, rail_method_ref=$3 WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), method.ID.UUID(), derived)
		require.NoError(t, err)
		archive := archiveBytes(t, a.alpha)
		target, client := archiveTarget(t, a.world, func(w *world) { w.deps.NMITransport = a.deps.NMITransport })
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		var vault, billingID string
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT rail_customer_ref, rail_method_ref FROM "+methods(target)+" WHERE merchant_id=$1 AND id=$2",
			client.MerchantID().UUID(), method.ID.UUID()).Scan(&vault, &billingID))
		require.Equal(t, []string{derived, derived}, []string{vault, billingID})
	})
}

// forgedArchive is archive with each COPY row of table rewritten by edit (its
// columns by name, as COPY spells them, NULL as nil) and its footer signed
// again: well formed, and saying what edit made it say.
func forgedArchive(t *testing.T, archive []byte, table string, edit func(row map[string]*string)) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSuffix(archive, []byte("\n")), []byte("\n"))
	current, columns := "", []string(nil)
	for i := 1; i < len(lines)-1; i++ {
		var r archivewire.Record
		require.NoError(t, json.Unmarshal(lines[i], &r))
		switch {
		case r.Kind == "table":
			current, columns = r.Table, r.Columns
		case r.Kind == "copy" && current == table:
			fields := strings.Split(*r.Data, "\t")
			require.Len(t, fields, len(columns))
			row := map[string]*string{}
			for j, c := range columns {
				if fields[j] != `\N` {
					row[c] = &fields[j]
				}
			}
			edit(row)
			for j, c := range columns {
				if v := row[c]; v != nil {
					fields[j] = *v
				} else {
					fields[j] = `\N`
				}
			}
			data := strings.Join(fields, "\t")
			r.Data = &data
			var err error
			lines[i], err = json.Marshal(r)
			require.NoError(t, err)
		}
	}
	return resealedArchive(t, lines)
}

// resealedArchive is an archive's lines with its footer's digest computed again.
func resealedArchive(t *testing.T, lines [][]byte) []byte {
	t.Helper()
	var footer archivewire.Record
	require.NoError(t, json.Unmarshal(lines[len(lines)-1], &footer))
	digest := sha256.New()
	var out bytes.Buffer
	for _, line := range lines[:len(lines)-1] {
		out.Write(line)
		out.WriteByte('\n')
		digest.Write(line)
		digest.Write([]byte{'\n'})
	}
	footer.Digest = hex.EncodeToString(digest.Sum(nil))
	raw, err := json.Marshal(footer)
	require.NoError(t, err)
	out.Write(raw)
	out.WriteByte('\n')
	return out.Bytes()
}
