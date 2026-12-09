package embedded

import (
	"context"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	vaultapi "github.com/hashicorp/vault/api"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/userinfo"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/notify"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/mirror"
	"github.com/open-rails/openrails/network"
)

const (
	rootPkg     = "github.com/open-rails/openrails"
	embeddedPkg = "github.com/open-rails/openrails/embedded"
	configPkg   = "github.com/open-rails/openrails/internal/config"
)

// The values Config's fields take are the engine's.
func TestConfigValuesAreTheEngines(t *testing.T) {
	for public, engine := range map[string]string{
		string(billing.EnvironmentLive): config.EnvironmentLive, string(billing.EnvironmentTest): config.EnvironmentTest, string(billing.EnvironmentSandbox): config.EnvironmentSandbox,
		string(billing.EnvironmentMainnet): config.EnvironmentMainnet, string(billing.EnvironmentDevnet): config.EnvironmentDevnet, string(billing.EnvironmentTestnet): config.EnvironmentTestnet,
	} {
		if public != engine {
			t.Errorf("%q is %q in the engine", public, engine)
		}
	}
}

type stub struct {
	userinfo.Lookup
	notify.Publisher
}

type clickHouseStub struct{ driver.Conn }

type emailCapture struct{}

func (emailCapture) Send(context.Context, message.Message) error { return nil }
func (emailCapture) CheckHealth(context.Context) error           { return nil }

type taxCalculatorStub struct{}

func (taxCalculatorStub) Calculate(context.Context, billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	return billing.TaxCalculationResult{}, nil
}
func (taxCalculatorStub) Commit(context.Context, billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	return billing.TaxCommitResult{}, nil
}
func (taxCalculatorStub) Reverse(context.Context, billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	return billing.TaxReversalResult{}, nil
}

type shippingCalculatorStub struct{}

func (shippingCalculatorStub) Quote(context.Context, billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
	return billing.ShippingQuoteResult{}, nil
}

type networkVaultStub struct{}

func (networkVaultStub) Namespace() string { return "stub" }
func (networkVaultStub) AuthorizeCheckout(context.Context, network.AuthorizeCheckoutRequest) (network.AuthorizeCheckoutResult, error) {
	return network.AuthorizeCheckoutResult{}, nil
}
func (networkVaultStub) RemoveMethod(context.Context, network.RemoveMethodRequest) error { return nil }

type networkTermsStub struct{}

func (networkTermsStub) Accepted(context.Context, network.Actor, string) (bool, error) {
	return true, nil
}

// Every Deps field reaches the engine, and the host's hooks see every field
// the engine hands them.
func TestEngineDepsCopiesEveryField(t *testing.T) {
	redisClient := redis.NewClient(&redis.Options{})
	defer redisClient.Close()
	merchant := billing.MerchantID(uuid.New())
	deps := Deps{
		Postgres: &pgxpool.Pool{}, PostgresSession: &pgxpool.Config{}, Redis: redisClient, Vault: &vaultapi.Client{}, ClickHouse: clickHouseStub{},
		Email: emailCapture{}, Logger: slog.New(slog.DiscardHandler), UserInfo: stub{},
		Contacts:                message.ContactsFunc(func(context.Context, message.Scope, []string) (map[string]message.Recipient, error) { return nil, nil }),
		Notifications:           Notifications(stub{}, merchant, "https://accounts.example"),
		DeploymentNotifications: &DeploymentNotifications{Publisher: stub{}, Operators: []string{"operator-1"}},
		CheckoutAssets:          fstest.MapFS{"index.html": {}},
		TaxCalculator:           taxCalculatorStub{},
		DeploymentConfigPins:    map[string]string{"pci_compliance": "env"},
		ShippingCalculator:      shippingCalculatorStub{},
		Network:                 NetworkDeps{Auth: struct{ auth.Authenticator }{}, Vault: networkVaultStub{}, Terms: networkTermsStub{}},
		StripeTransport:         http.DefaultTransport, BasisTheoryTransport: http.DefaultTransport, NMITransport: http.DefaultTransport, FXTransport: http.DefaultTransport,
		Clock: clockwork.NewFakeClock(), Meter: noop.NewMeterProvider(),
		ProviderEndpoints: ProviderEndpoints{NMIGatewayURL: "http://127.0.0.1:1", StripeAPIURL: "http://127.0.0.1:2", SolanaRPCURL: "http://127.0.0.1:3",
			CCBillDataLinkURL: "http://127.0.0.1:4", SphereAPIURL: "http://127.0.0.1:5", AnrokAPIURL: "http://127.0.0.1:6", NumeralAPIURL: "http://127.0.0.1:7", AvalaraAPIURL: "http://127.0.0.1:8", EasyPostAPIURL: "http://127.0.0.1:9", CCBillWebhookSources: []string{"127.0.0.1/32"}},
	}
	for _, field := range mirror.Zero(deps, embeddedPkg) {
		t.Fatalf("the test leaves %s zero", field)
	}
	out := engineDeps(deps)
	for _, field := range mirror.Zero(out, rootPkg+"/internal/engine", rootPkg+"/internal/app", configPkg) {
		if field != "Deps.BootstrapOptions.Migrations" && field != "Deps.BootstrapOptions.DeploymentNotifications.Digest" && field != "Deps.BootstrapOptions.OutboundIPDetector" { // engine-internal / remote-endpoint-only fields
			t.Errorf("engineDeps leaves %s zero", field)
		}
	}
	if c := out.Notifications.Channel(merchant); c == nil || c.Publisher == nil || !c.Addresses("https://accounts.example") {
		t.Errorf("the host's channel reaches the engine as %+v", c)
	}
	if c := out.DeploymentNotifications; c == nil || c.Publisher == nil || !slices.Equal(c.Operators, []string{"operator-1"}) {
		t.Errorf("the deployment's channel reaches the engine as %+v", c)
	}
	if none := engineDeps(Deps{}); none.Email != nil || none.Notifications != nil || none.DeploymentNotifications != nil {
		t.Error("an unset hook must stay nil")
	}
}

// Routes and CustomerRoutes reach the engine whole.
func TestEngineRoutesCopiesEveryField(t *testing.T) {
	routes := Routes{Auth: struct{ auth.Authenticator }{}, Prefix: "/billing"}
	mirror.Fill(&routes.RouteGroups)
	for _, field := range mirror.Zero(engineRoutes(routes), configPkg) {
		t.Errorf("engineRoutes leaves %s zero", field)
	}
	want := CustomerBinding{MerchantID: billing.MerchantID{1}, CustomerID: billing.CustomerID{2}}
	customer := engineCustomerRoutes(CustomerRoutes{Prefix: "/me", Auth: routes.Auth, Resolve: func(*http.Request, auth.Verified) (CustomerBinding, error) { return want, nil }})
	for _, field := range mirror.Zero(customer, configPkg) {
		t.Errorf("engineCustomerRoutes leaves %s zero", field)
	}
	if got, _ := customer.Resolve(nil, nil); CustomerBinding(got) != want {
		t.Errorf("Resolve answered %+v", got)
	}
	missing := append(mirror.Missing(reflect.TypeFor[Routes](), reflect.TypeFor[config.Routes]()),
		mirror.Missing(reflect.TypeFor[CustomerRoutes](), reflect.TypeFor[config.CustomerRoutes]())...)
	for _, field := range missing {
		t.Errorf("%s has no field in the engine's", field)
	}
}
