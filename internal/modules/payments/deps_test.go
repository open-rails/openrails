package payments

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestPaymentsLayerDependencies pins that internal/modules/payments sits at
// Layer 2 with zero imports of higher-level billing workflows, HTTP handlers,
// runtime assembly, or concrete rail/custodian adapter subpackages.
func TestPaymentsLayerDependencies(t *testing.T) {
	forbidden := []string{
		"github.com/open-rails/openrails/internal/modules/subscriptions",
		"github.com/open-rails/openrails/internal/intents",
		"github.com/open-rails/openrails/internal/modules/invoices",
		"github.com/open-rails/openrails/internal/modules/money",
		"github.com/open-rails/openrails/internal/modules/payment",
		"github.com/open-rails/openrails/internal/modules/webhooks",
		"github.com/open-rails/openrails/internal/reconcile",
		"github.com/open-rails/openrails/internal/merchantarchive",
		"github.com/open-rails/openrails/internal/app",
		"github.com/open-rails/openrails/internal/service",
		"github.com/open-rails/openrails/internal/http/handlers",
		"github.com/open-rails/openrails/internal/rails/",
		"github.com/open-rails/openrails/internal/custodians/",
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read payments dir: %v", err)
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
				if strings.HasSuffix(prefix, "/") {
					if strings.HasPrefix(path, prefix) {
						t.Errorf("%s imports forbidden package %s", name, path)
					}
				} else if path == prefix || strings.HasPrefix(path, prefix+"/") {
					t.Errorf("%s imports forbidden package %s", name, path)
				}
			}
		}
	}
}
