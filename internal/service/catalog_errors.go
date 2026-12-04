package service

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Catalog refusals. Status and code are the contract; messages are not.
var (
	ErrProductNotFound  = apperr.New(http.StatusNotFound, billing.CodeProductNotFound, "product not found")
	ErrPriceNotFound    = apperr.New(http.StatusNotFound, billing.CodePriceNotFound, "price not found")
	ErrPriceKeyNotFound = apperr.New(http.StatusNotFound, billing.CodePriceKeyNotFound, "price key not found")
	// ErrPriceKeyCadenceConflict: a defaulted price key is held by a price on
	// another cadence (billing.ErrPriceKeyCadenceConflict).
	ErrPriceKeyCadenceConflict = apperr.New(http.StatusConflict, billing.CodePriceKeyCadenceConflict, "default price key is held by a price on another cadence")
	// ErrCatalogConflict is a unique-constraint collision on a catalog write.
	ErrCatalogConflict = apperr.New(http.StatusConflict, billing.CodeResourceConflict, "a resource with these attributes already exists")
	// ErrCatalogManagedByFile refuses a dashboard catalog write of a merchant
	// whose catalog comes from a file.
	ErrCatalogManagedByFile = apperr.New(http.StatusConflict, billing.CodeCatalogManagedByFile, "the merchant's catalog comes from a file: change the file and apply it, or switch its catalog source to dashboard")
	// ErrCatalogManagedByDashboard refuses a catalog document of a merchant
	// whose catalog the dashboard edits.
	ErrCatalogManagedByDashboard = apperr.New(http.StatusConflict, billing.CodeCatalogManagedByDashboard, "the merchant's catalog is edited in the dashboard: edit it there, or switch its catalog source to file")
)

// refuseOtherWriter refuses a catalog write from the writer the merchant's
// catalog does not come from: a document when the dashboard edits it, any
// other write when a file declares it. Read under the catalog lock.
func (s *Service) refuseOtherWriter() error {
	switch {
	case s.catalog.applying && s.catalog.source == billing.CatalogSourceDashboard:
		return ErrCatalogManagedByDashboard
	case !s.catalog.applying && s.catalog.source == billing.CatalogSourceFile:
		return ErrCatalogManagedByFile
	}
	return nil
}

// isRefusal reports a registered refusal (a 4xx code): one object of a
// document fails on it, not the application.
func isRefusal(err error) bool {
	code, ok := billing.ErrorCodeFrom(err)
	if !ok {
		return false
	}
	info, ok := billing.LookupErrorCode(code)
	return ok && info.Status < http.StatusInternalServerError
}

// CatalogApplyError is a catalog application some of whose objects did not
// apply: Receipt names them in Failed, beside what did.
type CatalogApplyError struct {
	Receipt *billing.CatalogApplicationReceipt
}

func (e *CatalogApplyError) Error() string {
	names := make([]string, len(e.Receipt.Failed))
	for i, f := range e.Receipt.Failed {
		names[i] = f.Name() + ": " + f.Message
	}
	return fmt.Sprintf("%d catalog object(s) did not apply: %s", len(names), strings.Join(names, "; "))
}

// productLookup, priceLookup and catalogWrite translate driver outcomes once,
// at the facade, so handlers classify by type and raw driver text never leaves.
func productLookup(err error) error {
	if db.IsNotFound(err) {
		return ErrProductNotFound
	}
	return catalogWrite(err)
}

func priceLookup(err error) error {
	if db.IsNotFound(err) {
		return ErrPriceNotFound
	}
	return catalogWrite(err)
}

func catalogWrite(err error) error {
	if conflict := listPriceConflict(err); conflict != nil {
		return conflict
	}
	if db.IsUniqueViolation(err) {
		return ErrCatalogConflict
	}
	return err
}

// listPriceConflict is the refusal of a write that would give a unit a
// second live pay-any-amount product in one currency (created, changed or
// unarchived); nil for any other error.
func listPriceConflict(err error) error {
	if constraint, ok := db.UniqueViolation(err); ok && constraint == "products_unit_list_price_key" {
		return apperr.Invalidf("credit_grant: another live product is already this unit's list price in this currency; a unit has one pay-any-amount product per currency").WithParam("credit_grant.unit_price")
	}
	return nil
}

// priceConflict is ErrCatalogConflict naming the price (param: its document
// path) and, for a unique violation, the constraint it hit.
func priceConflict(err error, productKey, key string, w priceWrite) error {
	what := fmt.Sprintf("price %q of product %q", key, productKey)
	section := "prices"
	if w.providerOwned {
		section = "provider_prices"
		for psp, link := range w.links {
			what = fmt.Sprintf("provider price %q of product %q (%s)", key, productKey, providerObject(psp, link))
		}
	}
	if constraint, ok := db.UniqueViolation(err); ok && constraint != "" {
		what += " collides on " + constraint
	}
	return fmt.Errorf("%s: %w", what, ErrCatalogConflict.WithParam(fmt.Sprintf("products.%s.%s.%s", productKey, section, key)))
}

// providerObject names a binding's PSP and provider identifiers.
func providerObject(psp string, link map[string]string) string {
	parts := []string{"psp " + psp}
	refs := providerRefs(link)
	for _, k := range slices.Sorted(maps.Keys(refs)) {
		parts = append(parts, k+" "+refs[k])
	}
	return strings.Join(parts, ", ")
}
