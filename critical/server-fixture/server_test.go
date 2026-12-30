//go:build integration

package serverfixture_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	vaultapi "github.com/hashicorp/vault/api"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/keys"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/db"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	merchantctx "github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type config struct {
	MappedCustomers, CustomerAdmissionPolicy bool
	// Console serves the admin console; StaffMFA keeps the production rule
	// that every own account needs a second factor. StaffElsewhere is a
	// hosted product whose staff sign in elsewhere: its AuthKit mounts
	// sign-in alone and registers nobody.
	Console, StaffMFA, StaffElsewhere bool
	ConsoleShell                      bool
	ZeroMerchants                     bool
	// MerchantCreation declares a hosted product's creation policy with
	// FreeAllowance owned merchants and no payment-method check.
	MerchantCreation bool
	FreeAllowance    int
	// PoolMaxConns caps the one pool OpenRails and AuthKit share; 0 is
	// pgxpool's default.
	PoolMaxConns                               int32
	Schema, Ready, ControlKey, FXURL, RedisURL string
	CheckoutOrigin, PaymentAssets              string
	// VaultMount holds merchant configuration in the Vault at VaultAddr
	// (Config.Vault); NMIURL is a fake NMI gateway the parent runs.
	VaultAddr, VaultToken, VaultMount, NMIURL string
	// Notices is a file the host's inbox appends every publication to, one
	// JSON line each, for one operator of every merchant. The server then
	// runs its background work, which tells the inbox.
	Notices string
	// Email is a file the server's direct-email sender appends every sent
	// message to, one JSON line each. When set, the server wires Deps.Email
	// and runs its background workers.
	Email string
	At    time.Time
	// Units are the units every merchant declares: the parent's default.
	Units []billing.PricingUnit
}
type merchant struct {
	ID                                          billing.MerchantID
	Key                                         string
	CustomerID                                  billing.CustomerID
	CustomerToken                               string
	OAuth                                       iam.OAuthClientCreated
	DirectoryKey, DirectoryKeyID, ApplicationID string
	// RoleKeys are an API key per role the server declares, by its name.
	RoleKeys map[string]string
}
type ready struct {
	URL, ControlURL                      string
	DirectoryURL                         string
	AliceID, BobID, AliceToken, BobToken string
	Merchants                            map[string]merchant
}
type command struct {
	Op, Merchant, Account, Nonce string
	Scopes, Permissions          []string
	ID, Email                    string
	Body                         json.RawMessage
	reply                        chan answer
}
type answer struct {
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
	// Code and Status are a refusal's (*billing.StatusError).
	Code   billing.ErrorCode `json:"code,omitempty"`
	Status int               `json:"status,omitempty"`
}
type wire struct {
	target *url.URL
	base   http.RoundTripper
}

func (w wire) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.URL.Scheme, c.URL.Host, c.Host = w.target.Scheme, w.target.Host, w.target.Host
	return w.base.RoundTrip(c)
}

// noticeFile is the host's inbox as a file the parent reads: one operator
// of every merchant, told of its incidents.
type noticeFile struct {
	path string
	mu   sync.Mutex
}

func (n *noticeFile) Channel(m billing.MerchantID) *embedded.NotificationChannel {
	return &embedded.NotificationChannel{
		Merchant:  m,
		Publisher: n,
		Operators: func(context.Context) ([]string, error) { return []string{"critical-operator"}, nil },
	}
}

func (n *noticeFile) Publish(_ context.Context, pubs []notify.Publication, _ ...pgx.Tx) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	f, err := os.OpenFile(n.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrNotExist) {
		return incidents.ErrNoNoticeRoute
	}
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, p := range pubs {
		if err := enc.Encode(p); err != nil {
			return err
		}
	}
	return nil
}

func (n *noticeFile) Withdraw(context.Context, []notify.Withdrawal, ...pgx.Tx) error { return nil }

// emailFile records every direct email sent by the server as one JSON line.
type emailFile struct {
	path string
	mu   sync.Mutex
}

func (e *emailFile) Send(_ context.Context, m message.Message) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, err := os.OpenFile(e.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(m)
}

func (e *emailFile) CheckHealth(context.Context) error { return nil }

// declareUnits declares units in the merchant's configuration where it
// lives, as its operator would: Vault's document, or else the file's. No edit
// is admitted or recorded as an actor's.
func declareUnits(t *testing.T, engine *embedded.Engine, id billing.MerchantID, units []billing.PricingUnit) {
	t.Helper()
	require.NotEmpty(t, units, "the parent names the units every merchant declares")
	config := internalengine.Graph(engine).Runtime.MerchantConfig
	ctx := merchantctx.WithID(t.Context(), id)
	held, err := config.Reload(ctx, id)
	require.NoError(t, err)
	doc := held.Merchant.Value
	doc.PricingUnits = units
	switch source := config.Source().(type) {
	case *merchantdocs.VaultSource:
		_, err = source.PutMerchant(ctx, id, doc, held.Merchant.Revision)
		require.NoError(t, err)
	case *merchantdocs.FileSource:
		held.Merchant, held.HasMerchant = merchantdocs.Doc[merchantdocs.Merchant]{Value: doc, UpdatedAt: time.Now().UTC()}, true
		source.Put(id, held)
	default:
		t.Fatalf("merchant configuration in %T", source)
	}
	served, err := config.Reload(ctx, id)
	require.NoError(t, err)
	require.NotContains(t, served.Rejected, merchantdocs.MerchantDoc)
	require.Len(t, served.Merchant.Value.PricingUnits, len(units), "%s serves its units", id)
}

// Only a parent critical scenario launches this owned process. Setup uses
// the shipped Server, AuthKit, and merchant client interfaces exclusively.
func TestServerFixture(t *testing.T) {
	path := os.Getenv("OPENRAILS_CRITICAL_SERVER_CONFIG")
	if path == "" {
		t.Fatal("server fixture needs an owned parent configuration")
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var cfg config
	require.NoError(t, json.Unmarshal(data, &cfg))
	poolConfig, err := pgxpool.ParseConfig(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	require.NoError(t, err)
	if cfg.PoolMaxConns > 0 {
		poolConfig.MaxConns = cfg.PoolMaxConns
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	require.NoError(t, err)
	defer pool.Close()
	var current atomic.Pointer[http.Handler]
	calls := make(chan command)
	controlPath := "/__critical/" + cfg.ControlKey
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == controlPath {
			var cmd command
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&cmd) != nil {
				http.Error(w, "invalid fixture command", http.StatusBadRequest)
				return
			}
			cmd.reply = make(chan answer, 1)
			select {
			case calls <- cmd:
			case <-r.Context().Done():
				return
			}
			select {
			case result := <-cmd.reply:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(result)
			case <-r.Context().Done():
			}
			return
		}
		if h := current.Load(); h != nil {
			(*h).ServeHTTP(w, r)
			return
		}
		http.Error(w, "fixture starting", http.StatusServiceUnavailable)
	}))
	defer httpServer.Close()
	fx, err := url.Parse(cfg.FXURL)
	require.NoError(t, err)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := keys.SignerFromKey("standalone-fixture", "", key)
	require.NoError(t, err)
	clock := clockwork.NewFakeClockAt(cfg.At)
	var shared redis.UniversalClient
	if cfg.RedisURL != "" {
		options, err := redis.ParseURL(cfg.RedisURL)
		require.NoError(t, err)
		shared = redis.NewClient(options)
		defer shared.Close()
		require.NoError(t, shared.Ping(t.Context()).Err())
	}
	var denyNative atomic.Bool
	denyNative.Store(cfg.CustomerAdmissionPolicy)
	var customerPolicy func(context.Context, auth.Verified, embedded.CustomerBinding) error
	if cfg.CustomerAdmissionPolicy {
		customerPolicy = func(_ context.Context, v auth.Verified, binding embedded.CustomerBinding) error {
			id := v.Identity()
			if binding.MerchantID.IsZero() || binding.CustomerID.String() != id.Subject {
				return auth.ErrForbidden
			}
			if asserted, ok := v.(auth.Asserted); ok && asserted.Asserted() {
				return nil
			}
			if denyNative.Load() && id.Issuer == httpServer.URL {
				return auth.ErrForbidden
			}
			return nil
		}
	}
	// Authenticator apps need a TOTP key.
	totpKey := make([]byte, 32)
	_, err = rand.Read(totpKey)
	require.NoError(t, err)
	engineCfg := embedded.Config{Database: billing.DatabaseConfig{Schema: cfg.Schema}, PublicURL: httpServer.URL, RateLimits: billing.RateLimitsConfig{Purchase: &billing.RateLimit{}, Payment: &billing.RateLimit{}, Subscribe: &billing.RateLimit{}, Webhook: &billing.RateLimit{}}, CheckoutOrigin: cfg.CheckoutOrigin}
	var vault *vaultapi.Client
	if cfg.VaultMount != "" {
		vaultCfg := vaultapi.DefaultConfig()
		vaultCfg.Address = cfg.VaultAddr
		vault, err = vaultapi.NewClient(vaultCfg)
		require.NoError(t, err)
		vault.SetToken(cfg.VaultToken)
		engineCfg.Vault = billing.VaultConfig{KVMount: cfg.VaultMount}
	}
	engineDeps := embedded.Deps{Postgres: pool, Redis: shared, Vault: vault, Clock: clock, FXTransport: wire{fx, transport}, ProviderEndpoints: embedded.ProviderEndpoints{NMIGatewayURL: cfg.NMIURL}, CheckoutAssets: hostPaymentAssets(cfg.PaymentAssets)}
	if cfg.Notices != "" {
		publisher := &noticeFile{path: cfg.Notices}
		engineDeps.Notifications = publisher
		engineDeps.DeploymentNotifications = &embedded.DeploymentNotifications{
			Publisher: publisher,
			Operators: func(context.Context) ([]string, error) { return []string{"critical-operator"}, nil },
		}
	}
	var consoleAssets fs.FS
	if cfg.ConsoleShell {
		consoleAssets = fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte(`<base href="/admin/">`)}}
	}
	var emailSender message.Sender
	if cfg.Email != "" {
		emailSender = &emailFile{path: cfg.Email}
	}
	srv, err := server.New(t.Context(), server.Config{
		Engine: engineCfg,
		// A hosted product's account policy: a host-owned consent scope and
		// network terms; a test rig's lifted limits.
		AuthKit: func(c *authkit.Config) {
			authtest.LiftLimits(c)
			c.Resource.Scopes = map[string][]string{"fixture:host": {}}
			c.AuthorizationServer = authkit.AuthorizationServerConfig{Resources: []authkit.ResourceServerConfig{{ID: httpServer.URL, Scopes: []string{billing.ScopeSelf, "fixture:host"}}}, GroupClients: authkit.GroupClientsConfig{Scopes: []authkit.GroupClientScope{{Name: billing.ScopeSelf, Resource: httpServer.URL, Description: "Use own billing"}, {Name: "fixture:host", Resource: httpServer.URL, Description: "Host-owned consent"}}}}
			c.Agreements = []authkit.AgreementConfig{{Key: "network-terms", Version: "critical-v1", URL: "https://critical.invalid/network-terms"}}
			if !cfg.StaffMFA {
				c.TwoFactor = iam.TwoFactorDisabled
			}
			if cfg.StaffElsewhere {
				c.Registration = iam.RegistrationModeClosed
				c.HTTP = &authkit.HTTPConfig{Groups: []iam.RouteGroup{iam.RouteAuth, iam.RouteAccount, iam.RouteAuthorizationServer, iam.RouteSCIM}}
			}
		},
		AdminConsole:     server.AdminConsole{Disabled: !cfg.Console},
		MerchantCreation: merchantCreation(cfg),
	}, server.Deps{CustomerAdmissionPolicy: customerPolicy, Email: emailSender, Engine: engineDeps, ConsoleAssets: consoleAssets, Auth: authkit.Deps{Postgres: pool, KeySource: keys.Static{Signing: []keys.Signer{signer}, TOTP: totpKey}}})
	require.NoError(t, err)
	defer srv.Close(context.Background())
	started := false
	start := func() {
		if !started {
			require.NoError(t, srv.Start(t.Context()))
			started = true
		}
	}
	if cfg.Notices != "" || cfg.Email != "" {
		start()
	}
	handler := srv.Handler()
	current.Store(&handler)
	ak := srv.AuthKit()
	users := map[string]authtest.User{"alice": authtest.NewUser(t, ak), "bob": authtest.NewUser(t, ak)}
	if cfg.ZeroMerchants {
		authtest.GrantRole(t, ak, iam.RootGroup(), iam.UserSubject(users["alice"].ID), iam.RootPersona().OwnerRole())
	}
	for _, user := range users {
		require.NoError(t, ak.Agreements().Accept(t.Context(), user.ID, []iam.AgreementRef{{Key: "network-terms", Version: "critical-v1"}}))
	}
	alice := authtest.SignIn(t, ak, users["alice"])
	bob := authtest.SignIn(t, ak, users["bob"])
	as := authtest.Attach(t, ak, httpServer)
	// grants are the keys of the user grants "authorize" got, by token.
	grants := map[string]*authtest.DPoPKey{}
	out := ready{DirectoryURL: httpServer.URL + "/directory/scim/v2", URL: httpServer.URL, ControlURL: httpServer.URL + controlPath, AliceID: users["alice"].ID, BobID: users["bob"].ID, AliceToken: alice.AccessToken, BobToken: bob.AccessToken, Merchants: map[string]merchant{}}
	clients := map[string]*openrails.Client{}
	issuerKeys := map[string]ed25519.PrivateKey{}
	env := billing.MerchantEnvironmentLive
	if cfg.NMIURL != "" {
		env = billing.MerchantEnvironmentTest
	}
	slugs := []string{"alpha", "beta"}
	if cfg.ZeroMerchants {
		slugs = nil
	}
	for _, slug := range slugs {
		created, err := srv.ProvisionMerchant(t.Context(), billing.ProvisionMerchantParams{Slug: slug, Environment: env})
		require.NoError(t, err)
		// A hosted merchant's catalog is its dashboard's.
		host, err := srv.Engine().Merchant(created.MerchantID)
		require.NoError(t, err)
		_, err = host.Merchant().UpdateControls(t.Context(), ops.UpdateMerchantControlsParams{CatalogSource: catalog.Value(billing.CatalogSourceDashboard), Reason: "a hosted merchant"})
		require.NoError(t, err)
		declareUnits(t, srv.Engine(), created.MerchantID, cfg.Units)
		group := iam.GroupByID(created.GroupID)
		owner, ok := server.MerchantRole("owner")
		require.True(t, ok)
		apiKey, err := ak.APIKeys().Create(t.Context(), iam.SystemIdentity(), group, iam.NewAPIKey{Name: "critical backend", Role: owner})
		require.NoError(t, err)
		roleKeys := map[string]string{}
		for _, role := range server.MerchantRoles() {
			key, err := ak.APIKeys().Create(t.Context(), iam.SystemIdentity(), group, iam.NewAPIKey{Name: "critical " + role.Name(), Role: role})
			require.NoError(t, err)
			roleKeys[role.Name()] = key.Secret
		}
		_, assertionKey, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		der, err := x509.MarshalPKIXPublicKey(assertionKey.Public())
		require.NoError(t, err)
		issuer := "https://" + slug + ".critical.invalid"
		issuerKeys[slug] = assertionKey
		app, err := ak.RemoteApps().Upsert(t.Context(), iam.SystemIdentity(), group, iam.RemoteApplication{Issuer: issuer, Mode: iam.RemoteApplicationModeStatic, PublicKeys: []iam.RemoteApplicationKey{{KID: "merchant-key", PublicKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}}, Enabled: true})
		require.NoError(t, err)
		_, err = ak.Groups().SetRole(t.Context(), iam.SystemIdentity(), group, iam.RemoteApplicationSubject(app.ID), owner)
		require.NoError(t, err)
		registered, err := ak.OAuth().CreateClient(t.Context(), iam.SystemIdentity(), group, iam.NewOAuthClient{ClientName: slug + " sign-in", RedirectURIs: []string{"https://" + slug + ".critical.invalid/callback"}, TokenEndpointAuthMethod: iam.OAuthClientSecretBasic, Scope: "openid openrails:self fixture:host"})
		require.NoError(t, err)
		remote, err := openrails.NewRemote(httpServer.URL, openrails.RemoteOptions{Credentials: map[billing.MerchantID]openrails.RemoteCredential{created.MerchantID: {APIKey: apiKey.Secret, Assertion: &openrails.AssertionKey{Issuer: issuer, KeyID: "merchant-key", Signer: assertionKey, TokenURL: httpServer.URL + iam.OAuthTokenPath}}}})
		require.NoError(t, err)
		defer remote.Close(context.Background())
		client, err := remote.Merchant(created.MerchantID)
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.New())
		token, err := client.Customers().CreateToken(t.Context(), billing.CustomerTokenParams{CustomerID: customer, Email: slug + "@critical.invalid", EmailVerified: true})
		require.NoError(t, err)
		directoryKey, err := ak.APIKeys().Create(t.Context(), iam.SystemIdentity(), group, iam.NewAPIKey{Name: "directory provisioner", Role: owner, ProvisionsFor: app.ID})
		require.NoError(t, err)
		out.Merchants[slug] = merchant{DirectoryKey: directoryKey.Secret, DirectoryKeyID: directoryKey.APIKey.ID, ApplicationID: app.ID, ID: created.MerchantID, Key: apiKey.Secret, CustomerID: customer, CustomerToken: token.AccessToken, OAuth: registered, RoleKeys: roleKeys}
		clients[slug] = client
	}
	if cfg.MappedCustomers {
		mapped, err := srv.Engine().CustomerRoutes(embedded.CustomerRoutes{Prefix: "/__mapped/{merchant}/me", Auth: ak.Authenticator(), Resolve: func(r *http.Request, verified auth.Verified) (embedded.CustomerBinding, error) {
			actor, err := ak.ResolveTenantActor(r.Context(), verified)
			if err != nil {
				return embedded.CustomerBinding{}, err
			}
			slug := r.PathValue("merchant")
			customer, exists := out.Merchants[slug]
			owner := out.AliceID
			if slug == "beta" {
				owner = out.BobID
			}
			if !exists || actor.AccountID != owner {
				return embedded.CustomerBinding{}, billing.ErrNotFound
			}
			return embedded.CustomerBinding{MerchantID: customer.ID, CustomerID: customer.CustomerID}, nil
		}})
		require.NoError(t, err)
		mux := http.NewServeMux()
		for _, route := range mapped {
			mux.Handle(route.Method+" "+route.Path, route.Handler)
		}
		mux.Handle("/", handler)
		var combined http.Handler = mux
		current.Store(&combined)
	}
	data, err = json.Marshal(out)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfg.Ready, data, 0600))
	for {
		select {
		case <-t.Context().Done():
			return
		case cmd := <-calls:
			result := answer{}
			switch cmd.Op {
			case "close":
				// The nil loggers server.New left reachable, walked once
				// nothing runs.
				require.NoError(t, srv.Close(context.Background()))
				result.Result = logx.Unset(srv)
			case "dpop":
				// The parent presents a session SignIn bound here: this
				// process holds its key, as a browser keeps its own.
				var in struct{ Method, URL, Token, Nonce string }
				require.NoError(t, json.Unmarshal(cmd.Body, &in))
				r, err := http.NewRequest(in.Method, in.URL, nil)
				require.NoError(t, err)
				if key := grants[in.Token]; key != nil {
					key.Authorize(t, r, in.Token, in.Nonce)
				} else {
					authtest.Authorize(t, ak, r, in.Token)
				}
				result.Result = map[string]string{"Authorization": r.Header.Get("Authorization"), "DPoP": r.Header.Get("DPoP")}
			case "customer-policy":
				denyNative.Store(cmd.ID != "allow")
				result.Result = map[string]bool{"denied": denyNative.Load()}
			case "native-customer-token":
				token, err := ak.Sessions().MintAccessToken(t.Context(), users[cmd.Account].ID, iam.AccessTokenOptions{Group: iam.GroupByID(out.Merchants[cmd.Merchant].ID.String())})
				require.NoError(t, err)
				result.Result = token
			case "grant-customer-owner":
				owner, ok := server.MerchantRole("owner")
				require.True(t, ok)
				_, err := ak.Groups().SetRole(t.Context(), iam.SystemIdentity(), iam.GroupByID(out.Merchants[cmd.Merchant].ID.String()), iam.UserSubject(users[cmd.Account].ID), owner)
				require.NoError(t, err)
				result.Result = map[string]bool{"granted": true}
			case "legacy-account-fact":
				// A host fact goes through its writer, which logs its event.
				database, err := db.NewWithPGXPool(slog.Default(), pool, cfg.Schema)
				require.NoError(t, err)
				mid := out.Merchants[cmd.Merchant].ID
				require.NoError(t, database.RunInMerchantConn(merchantctx.WithID(t.Context(), mid), func(ctx context.Context) error {
					err := hostevents.Record(ctx, database.Gen(ctx), hostevents.Fact{
						MerchantID: mid.UUID(), EventType: string(billing.HostEventMandateRevoked), SubjectType: "mandate",
						SubjectID: uuid.New(), OccurredAt: time.Now().UTC(), Data: []byte(`{"legacy":true}`), DedupeKey: "legacy:read",
					})
					return err
				}))
				result.Result = map[string]bool{"inserted": true}
			case "authorize":
				shop, ok := out.Merchants[cmd.Merchant]
				require.True(t, ok)
				user, ok := users[cmd.Account]
				require.True(t, ok)
				scopes := cmd.Scopes
				if len(scopes) == 0 {
					scopes = []string{"openid", billing.ScopeSelf}
				}
				tokens := as.Authorize(t, user, authtest.CodeFlow{ClientID: shop.OAuth.ClientID, ClientSecret: *shop.OAuth.ClientSecret, RedirectURI: "https://" + cmd.Merchant + ".critical.invalid/callback", Resource: httpServer.URL, Scopes: scopes, Nonce: cmd.Nonce, Consent: true})
				// A user grant is DPoP-bound: "dpop" presents it with its key.
				if tokens.DPoP != nil {
					grants[tokens.AccessToken] = tokens.DPoP
				}
				result.Result = tokens
			case "stale-sign-in":
				// A freshly issued/renewed token may carry an older sign-in.
				// Preserve the real session and every authority claim, changing
				// only issuer-owned auth_time at this negative time boundary.
				raw := alice.AccessToken
				if cmd.Account == "bob" {
					raw = bob.AccessToken
				}
				claims := jwt.MapClaims{}
				original, _, err := jwt.NewParser().ParseUnverified(raw, claims)
				require.NoError(t, err)
				claims["auth_time"] = time.Now().Add(-16 * time.Minute).Unix()
				token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
				token.Header = original.Header
				signed, err := token.SignedString(key)
				require.NoError(t, err)
				result.Result = map[string]string{"access_token": signed}
			case "external-user-token":
				scope := billing.ScopeSelf
				if len(cmd.Scopes) > 0 {
					scope = strings.Join(cmd.Scopes, " ")
				}
				claims := jwt.MapClaims{"iss": "https://" + cmd.Merchant + ".critical.invalid", "aud": httpServer.URL, "sub": cmd.ID, "client_id": "critical-directory-client", "scope": scope, "iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(), "jti": uuid.NewString()}
				if cmd.Permissions != nil {
					// A staff member's permissions at the merchant's app (RFC 9068 §2.2.3.1).
					claims["permissions"] = cmd.Permissions
				}
				token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
				token.Header["kid"] = "merchant-key"
				token.Header["typ"] = "at+jwt"
				signed, err := token.SignedString(issuerKeys[cmd.Merchant])
				require.NoError(t, err)
				result.Result = billing.CustomerToken{AccessToken: signed, TokenType: "Bearer", ExpiresAt: time.Now().Add(5 * time.Minute)}
			case "new-user":
				// An account of the server's own, with a password and no
				// second factor yet.
				user := authtest.NewUser(t, ak)
				result.Result = map[string]string{"ID": user.ID, "Email": user.Email, "Password": user.Password}
			case "customer-token":
				id, err := billing.ParseCustomerID(cmd.ID)
				require.NoError(t, err)
				token, err := clients[cmd.Merchant].Customers().CreateToken(t.Context(), billing.CustomerTokenParams{CustomerID: id, Email: cmd.Email, EmailVerified: cmd.Email != ""})
				require.NoError(t, err)
				result.Result = token
			case "soft-delete":
				start()
				rows, err := ak.Users().Delete(t.Context(), iam.SystemIdentity(), []string{cmd.ID})
				require.NoError(t, err)
				for _, row := range rows {
					require.NoError(t, row.Err)
				}
				user, err := ak.Users().GetIncludingDeleted(t.Context(), iam.UserByID(cmd.ID))
				require.NoError(t, err)
				result.Result = user
			case "create-product":
				var p billing.CreateProductParams
				require.NoError(t, json.Unmarshal(cmd.Body, &p))
				var value *billing.Product
				err := internalengine.Send(t.Context(), clients[cmd.Merchant], "POST /v1/products", nil, "", p, &value)
				result.Result = value
				if err != nil {
					result.Error = err.Error()
				}
			default:
				result = hostCommand(t, srv, clock, cmd)
			}
			cmd.reply <- result
		}
	}
}

func merchantCreation(cfg config) *server.MerchantCreationConfig {
	if !cfg.MerchantCreation {
		return nil
	}
	return &server.MerchantCreationConfig{FreeAllowance: cfg.FreeAllowance}
}
