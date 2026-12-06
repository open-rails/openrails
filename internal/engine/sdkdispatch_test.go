package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/open-rails/openrails/internal/sdktransport"
)

func TestSDKDispatchCoversAllOperationsRoutes(t *testing.T) {
	fset := token.NewFileSet()
	opsPath := filepath.Join("..", "..", "operations.go")
	file, err := parser.ParseFile(fset, opsPath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", opsPath, err)
	}

	knownConsts := map[string]string{
		"RouteProducts":      sdktransport.RouteProducts,
		"RoutePrices":        sdktransport.RoutePrices,
		"RouteCheck":         sdktransport.RouteCheck,
		"RouteConfiguration": sdktransport.RouteConfiguration,
		"RouteStartCharge":   sdktransport.RouteStartCharge,
		"RouteStopCharge":    sdktransport.RouteStopCharge,
	}

	used := map[string]bool{
		// Cached reads routed via internal/clientcache.
		sdktransport.RouteProducts:      true,
		sdktransport.RoutePrices:        true,
		sdktransport.RouteConfiguration: true,
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BasicLit:
			if node.Kind == token.STRING {
				s, err := strconv.Unquote(node.Value)
				if err == nil && isRouteLiteral(s) {
					used[s] = true
				}
			}
		case *ast.SelectorExpr:
			if id, ok := node.X.(*ast.Ident); ok && id.Name == "sdktransport" {
				if route, ok := knownConsts[node.Sel.Name]; ok {
					used[route] = true
				}
			}
		}
		return true
	})

	if len(used) == 0 {
		t.Fatal("found no routes in operations.go")
	}

	registered := map[string]bool{}
	for _, route := range SDKDispatchRoutes() {
		registered[route] = true
	}

	var missing, extra []string
	for route := range used {
		if !registered[route] {
			missing = append(missing, route)
		}
	}
	for route := range registered {
		if !used[route] {
			extra = append(extra, route)
		}
	}
	slices.Sort(missing)
	slices.Sort(extra)

	if len(missing) > 0 {
		t.Fatalf("routes in operations.go missing from sdkDispatchTable: %v", missing)
	}
	if len(extra) > 0 {
		t.Fatalf("routes in sdkDispatchTable unused by operations.go: %v", extra)
	}
}

func isRouteLiteral(s string) bool {
	method, path, ok := strings.Cut(s, " ")
	if !ok || !strings.HasPrefix(path, "/v1/") {
		return false
	}
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE":
		return true
	default:
		return false
	}
}
