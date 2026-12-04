package ledger

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestLedgerLayerDependencies pins that internal/modules/ledger sits at Layer 1
// with zero imports of payments, paymentmethods, subscriptions, intents,
// custodians, money collection, or external integrations.
func TestLedgerLayerDependencies(t *testing.T) {
	forbidden := []string{
		"github.com/open-rails/openrails/internal/modules/payments",
		"github.com/open-rails/openrails/internal/modules/paymentmethods",
		"github.com/open-rails/openrails/internal/modules/subscriptions",
		"github.com/open-rails/openrails/internal/modules/mandates",
		"github.com/open-rails/openrails/internal/modules/attempts",
		"github.com/open-rails/openrails/internal/modules/entitlements",
		"github.com/open-rails/openrails/internal/modules/money",
		"github.com/open-rails/openrails/internal/modules/payment",
		"github.com/open-rails/openrails/internal/modules/solana",
		"github.com/open-rails/openrails/internal/intents",
		"github.com/open-rails/openrails/internal/custodians",
		"github.com/open-rails/openrails/internal/integrations/",
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read ledger dir: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatalf("unquote import in %s: %v", name, err)
			}
			for _, prefix := range forbidden {
				if path == prefix || strings.HasPrefix(path, prefix+"/") || (strings.HasSuffix(prefix, "/") && strings.HasPrefix(path, prefix)) {
					t.Errorf("%s imports forbidden package %s", name, path)
				}
			}
			if path == "github.com/open-rails/openrails/internal/modules/invoices" {
				t.Errorf("%s imports full invoices package %s", name, path)
			}
		}
	}
}
