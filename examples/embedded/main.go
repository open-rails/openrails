// Command embedded is the README's "How to Install (Embedded)" program: a
// creator site where users sign in with AuthKit, buy courses individually or
// as a bundle, and buy a monthly or yearly channel membership. newBilling and
// the mount are the README's code; newAuth is a development AuthKit. The
// server lists its courses with prices from OpenRails, gates them by
// entitlement (content.go) and serves the React app in web/, which sells
// with billing-ui.
//
// Run it from this directory with DATABASE_URL, after building the app
// (cd web && pnpm install && pnpm build). It reads merchant.yaml: copy
// merchant.example.yaml to merchant.yaml and fill in your NMI gateway's IDs
// and keys (merchant.yaml is git-ignored). `go run . catalog apply
// catalog.yaml` applies the catalog and `go run . writes full REASON` lets
// OpenRails write to the PSPs; starting the site does neither. ADDR is
// the listen address (default :8080); EXAMPLE_CHECK_ONLY=1 boots, checks
// readiness and exits.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	authkitgin "github.com/open-rails/authkit/adapters/gin"
	"github.com/open-rails/authkit/adapters/logsender"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails"
	openrailsgin "github.com/open-rails/openrails/adapters/gin"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
)

// issuer is your AuthKit's: the tokens it issues act at your merchant.
const issuer = "http://localhost:8080"

// newAuth is a development AuthKit with the README's roles: open
// registration, development signing keys AuthKit generates for a loopback
// issuer, sign-up codes in the log, and its own River client (ak.Start runs
// it).
func newAuth(ctx context.Context, db *pgxpool.Pool, rbac *authkit.Roles) (*authkit.Client, error) {
	return authkit.New(ctx, authkit.Config{
		Database:  authkit.DatabaseConfig{Schema: "profiles"}, // AuthKit's tables, beside OpenRails' "billing"
		Issuer:    issuer,
		Roles:     rbac,
		HTTP:      &authkit.HTTPConfig{DirectPeerIP: true}, // the API at /auth/v1
		TwoFactor: iam.TwoFactorDisabled,
	}, authkit.Deps{Postgres: db, Email: logsender.Sender{}}) // the same pool OpenRails uses
}

// newBilling builds the billing engine and the handle of your merchant: the
// engine runs and mounts, the handle has every billing operation.
func newBilling(ctx context.Context, db *pgxpool.Pool, ak *authkit.Client) (*embedded.Engine, *openrails.Client, error) {
	// guide:embedded-new
	// You, the seller, and your payment processor accounts (PSPs), declared in
	// merchant.yaml. It carries PSP credentials: keep it out of version control.
	raw, err := os.ReadFile("merchant.yaml")
	if err != nil {
		return nil, nil, err
	}
	merchant, ignored, err := embedded.ParseMerchantDocument(raw)
	if err != nil {
		return nil, nil, err // a field that looks like a typo refuses the file
	}
	for _, field := range ignored {
		log.Printf("merchant.yaml: ignoring a field OpenRails does not read: %s", field)
	}

	cfg := embedded.Config{
		Database: billing.DatabaseConfig{Schema: "billing"}, // the Postgres schema OpenRails' tables go in
		Merchants: []billing.MerchantDeclaration{{
			MerchantDocument: merchant,
			Issuer:           issuer, // your users, signed in at your AuthKit, are this merchant's customers and staff
		}},
	}

	// Build the billing engine; it creates or upgrades its own tables. It has no logins
	// of its own: your auth guards its routes when you mount them.
	bill, err := embedded.New(ctx, cfg, embedded.Deps{
		Postgres: db,            // the same pool your app uses
		UserInfo: ak.UserInfo(), // AuthKit's user lookup: each answer is the user's current email, name and username
	})
	if err != nil {
		return nil, nil, err
	}
	// Your merchant's handle: the Go client your own code calls, in process.
	id, err := bill.DeclaredMerchant(merchant.Slug)
	if err != nil {
		_ = bill.Close(context.WithoutCancel(ctx))
		return nil, nil, err
	}
	shop, err := bill.Merchant(id)
	if err != nil {
		_ = bill.Close(context.WithoutCancel(ctx))
		return nil, nil, err
	}
	// guide:end
	return bill, shop, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	db, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	defer db.Close()

	rbac := authkit.NewRoles()

	// guide:embedded-roles
	// OpenRails' permissions, by its own names. Held on root, they reach every
	// merchant you serve.
	perm := func(p billing.Permission) iam.Perm { return rbac.Root.Permission(p.Resource(), p.Action()) }
	billingRead, billingManage := perm(billing.RootCustomerRead), perm(billing.RootCustomerManage)
	catalogManage, configManage, metricsRead := perm(billing.RootCatalogManage), perm(billing.RootConfigManage), perm(billing.RootMetricsRead)

	rbac.Root.Role("support", billingRead, billingManage)
	rbac.Root.Role("operator", billingRead, billingManage, catalogManage, configManage, metricsRead)
	// guide:end

	ak, err := newAuth(ctx, db, rbac) // see AuthKit's README
	if err != nil {
		return err
	}
	defer func() { _ = ak.Close(context.WithoutCancel(ctx)) }()
	bill, shop, err := newBilling(ctx, db, ak)
	if err != nil {
		return err
	}
	defer bill.Close(context.WithoutCancel(ctx))
	if len(os.Args) == 4 && os.Args[1] == "catalog" && os.Args[2] == "apply" {
		return applyCatalog(ctx, shop, os.Args[3], os.Stdout)
	}
	if len(os.Args) == 4 && os.Args[1] == "writes" && os.Args[2] == "full" {
		return turnOnWrites(ctx, shop, os.Args[3], os.Stdout)
	}

	// guide:embedded-start
	// Background work. OpenRails runs its own River workers: rebills, retries of
	// failed payments, invoices.
	if err := ak.Start(ctx); err != nil {
		return err
	}
	if err := bill.Start(ctx); err != nil {
		return err
	}
	// guide:end

	r := gin.Default()
	if err := authkitgin.Mount(r, ak); err != nil { // sign-up and sign-in under /auth/v1
		return err
	}
	// guide:embedded-mount
	// Billing. Public, customer (/me) and webhook routes are always mounted.
	err = openrailsgin.Mount(r, bill, embedded.Routes{
		Auth:        ak.Authenticator(), // says who a request is; OpenRails decides what to admit
		Prefix:      "/billing",         // the API is served at /billing/v1/*
		RouteGroups: embedded.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true},
	})
	if err != nil {
		return err
	}
	// guide:end

	// The key media URLs are signed with: MEDIA_KEY in production, else one per run.
	media := mediaKey(os.Getenv("MEDIA_KEY"))
	if len(media) == 0 {
		media = make(mediaKey, 32)
		_, _ = rand.Read(media)
	}
	courseRoutes(r, ak, shop, media) // the course list, the gate on each course and its media
	serveApp(r, "web/dist")          // the React app: its pages, the buy page among them

	if os.Getenv("EXAMPLE_CHECK_ONLY") != "" {
		return bill.Ready(ctx)
	}
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":8080"
	}
	server := &http.Server{Addr: addr, Handler: r, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = server.Shutdown(context.WithoutCancel(ctx))
	}()
	return server.ListenAndServe()
}
