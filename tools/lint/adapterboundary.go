package main

import (
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// adapterboundary enforces two strict import boundaries:
//
//  1. Concrete rail and custodian adapters under internal/rails/<concrete> and
//     internal/custodians/<concrete> are imported only by the composition roots
//     (internal/app, internal/merchantbootstrap), critical integration suites,
//     tests, and the adapter package itself.
//  2. Vendor integration clients under internal/integrations/<vendor> (nmi,
//     stripeapi, ccbill, basistheory, hyperswitch, solana) are imported only by
//     their owning adapter/mock packages (and explicit documented NMI-proxy and
//     Vault-Transit edges), composition roots, critical integration suites,
//     tests, and the integration package itself.
//
// Core internal/rails, internal/custodians, and shared non-vendor integrations
// (fx, pyth, vault) remain freely importable everywhere. This rule is strict:
// no //openrails: exception is accepted.
var adapterboundary = &analysis.Analyzer{
	Name: "adapterboundary",
	Doc:  "concrete adapters and vendor integration clients are imported only by their owners, composition roots, critical, or tests",
	Run:  runAdapterBoundary,
}

// vendorIntegrationOwners maps each restricted vendor integration under
// internal/integrations/<vendor> to the package roots allowed to import it
// outside composition roots, critical, tests, and the integration package
// itself.
var vendorIntegrationOwners = map[string][]string{
	"nmi": {
		"internal/rails/nmi",
		"internal/nmimock",
		// Neutral card custodians forward tokenized card charges to NMI's
		// Direct Post gateway and parse sanitized NMI proxy responses.
		"internal/custodians/basistheory",
		"internal/custodians/hyperswitch",
		"internal/integrations/hyperswitch",
	},
	"stripeapi": {
		"internal/rails/stripe",
		"internal/stripemock",
	},
	"ccbill": {
		"internal/rails/ccbill",
		"internal/ccbillmock",
	},
	"basistheory": {
		"internal/custodians/basistheory",
	},
	"hyperswitch": {
		"internal/custodians/hyperswitch",
	},
	"solana": {
		"internal/rails/solana",
		"internal/modules/solana",
		"internal/solanafake",
		// HashiCorp Vault Transit signing implements solana.TransitClient.
		"internal/vaultconn",
		"internal/integrations/vault",
	},
}

func runAdapterBoundary(pass *analysis.Pass) (any, error) {
	if strings.HasSuffix(pass.Pkg.Path(), ".test") || under(pass, "internal/app", "internal/merchantbootstrap", "critical") {
		return nil, nil
	}
	pkg := strings.TrimSuffix(pass.Pkg.Path(), "_test")
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, spec := range f.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			if root := concreteAdapterRoot(path); root != "" {
				if pkg == root || strings.HasPrefix(pkg, root+"/") {
					continue
				}
				pass.Reportf(spec.Pos(), "imports concrete adapter %s: dispatch through internal/rails or internal/custodians capabilities instead", path)
				continue
			}
			if vendor, root := vendorIntegrationRoot(path); vendor != "" {
				if pkg == root || strings.HasPrefix(pkg, root+"/") || under(pass, vendorIntegrationOwners[vendor]...) {
					continue
				}
				pass.Reportf(spec.Pos(), "imports vendor integration %s: go through the owning adapter in internal/rails or internal/custodians instead", path)
			}
		}
	}
	return nil, nil
}

// concreteAdapterRoot returns the root package path of a concrete rail or
// custodian adapter (repo/internal/rails/<name> or
// repo/internal/custodians/<name>), or "" for core internal/rails,
// internal/custodians, or any other import path.
func concreteAdapterRoot(path string) string {
	for _, prefix := range []string{repo + "/internal/rails/", repo + "/internal/custodians/"} {
		rest, ok := strings.CutPrefix(path, prefix)
		if !ok || rest == "" {
			continue
		}
		name, _, _ := strings.Cut(rest, "/")
		if name == "" {
			continue
		}
		return prefix + name
	}
	return ""
}

// vendorIntegrationRoot returns the vendor name and root package path for a
// restricted vendor integration (repo/internal/integrations/<vendor>[/...]),
// or ("", "") for shared non-vendor integrations and all other import paths.
func vendorIntegrationRoot(path string) (string, string) {
	const prefix = repo + "/internal/integrations/"
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok || rest == "" {
		return "", ""
	}
	vendor, _, _ := strings.Cut(rest, "/")
	if _, restricted := vendorIntegrationOwners[vendor]; !restricted {
		return "", ""
	}
	return vendor, prefix + vendor
}
