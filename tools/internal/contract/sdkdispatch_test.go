package contract

import (
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/routes"
	catalogmanage "github.com/open-rails/openrails/internal/modules/catalog/manage"
)

func TestSDKDispatchGeneration(t *testing.T) {
	fsys := os.DirFS("../../..")
	catalog := routes.Catalog()

	got, err := sdkDispatchGo(fsys, catalog)
	if err != nil {
		t.Fatalf("sdkDispatchGo: %v", err)
	}

	formatted, err := format.Source(got)
	if err != nil {
		t.Fatalf("format generated source: %v", err)
	}
	if string(got) != string(formatted) {
		t.Fatalf("generated sdkdispatch_gen.go is not gofmt-formatted")
	}

	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, SDKDispatchFile, got, parser.AllErrors); err != nil {
		t.Fatalf("parse generated source: %v", err)
	}

	src := string(got)
	count := 0
	for _, r := range catalog {
		if r.Service == nil {
			continue
		}
		count++
		if !strings.Contains(src, `"`+r.Key()+`":`) {
			t.Errorf("generated source missing route %q", r.Key())
		}
	}
	if count == 0 {
		t.Fatal("expected at least one route with Route.Service")
	}

	if err := Verify(fsys); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestSDKDispatchRefusesUnboundRoute(t *testing.T) {
	fsys := os.DirFS("../../..")
	bad := []routes.Route{
		{
			Method:    "GET",
			Path:      "/v1/products/{id}/{extra}",
			Responses: []routes.Reply{{Status: 200, Body: billing.Product{}}},
			Service:   (*catalogmanage.Service).GetProduct,
		},
	}
	if _, err := sdkDispatchGo(fsys, bad); err == nil {
		t.Fatal("expected error when route path wildcard is unbound, got nil")
	}
}
