package billing

import (
	"fmt"
	"strings"
)

// CatalogSource is where a merchant's catalog comes from: one writer, a file
// its operator applies or the dashboard. The other's writes are refused.
type CatalogSource string

const (
	// CatalogSourceFile: catalog documents apply (the default); the
	// dashboard's catalog writes are refused with catalog_managed_by_file.
	CatalogSourceFile CatalogSource = "file"
	// CatalogSourceDashboard: the catalog routes edit it; applying a
	// document is refused with catalog_managed_by_dashboard.
	CatalogSourceDashboard CatalogSource = "dashboard"
)

// CatalogApplicationReceipt is the result of applying a catalog document:
// the revisions before and after, and how many products and prices changed.
// ApplicationID is the document's canonical SHA-256, which the history
// entries of the apply carry. EntitlementChanges lists how the edit changed
// existing products' keys; Changes lists every object the document changed,
// Failed every object that did not apply and Warnings what applied with a
// caveat. A document applied again changes nothing.
type CatalogApplicationReceipt struct {
	ApplicationID      string              `json:"application_id"`
	BaseRevision       int64               `json:"base_revision"`
	AppliedRevision    int64               `json:"applied_revision"`
	ProductsChanged    int                 `json:"products_changed"`
	PricesChanged      int                 `json:"prices_changed"`
	EntitlementChanges []EntitlementChange `json:"entitlement_changes"`
	Changes            []CatalogChange     `json:"changes"`
	Failed             []CatalogFailure    `json:"failed"`
	Warnings           []CatalogWarning    `json:"warnings"`
}

// String is the receipt for a person, as openrails catalog apply prints it:
// the revisions, each object changed and each one that failed, with why.
func (r *CatalogApplicationReceipt) String() string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	if r.AppliedRevision == r.BaseRevision && len(r.Changes) == 0 {
		fmt.Fprintf(&b, "%s: catalog revision %d, nothing changed\n", r.ApplicationID, r.BaseRevision)
	} else {
		fmt.Fprintf(&b, "%s: catalog revision %d -> %d\n", r.ApplicationID, r.BaseRevision, r.AppliedRevision)
	}
	for _, c := range r.Changes {
		fmt.Fprintf(&b, "  changed %s (%s), now revision %d\n", catalogObjectName(c.Object, c.Key, c.ProductKey), strings.Join(c.Fields, ", "), c.Revision)
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "  applied %s with warning: %s\n", catalogObjectName(CatalogObjectPrice, w.Key, &w.ProductKey), w.Message)
	}
	for _, f := range r.Failed {
		fmt.Fprintf(&b, "  failed %s: %s\n", catalogObjectName(f.Object, f.Key, f.ProductKey), f.Message)
	}
	if len(r.Failed) > 0 {
		fmt.Fprintf(&b, "%d object(s) did not apply; the rest of the document did. Fix the file and apply it again.\n", len(r.Failed))
	}
	return b.String()
}

// CatalogWarning is a price that applied without something: a Solana plan
// not published, or a provider's terms not read and the cached ones kept.
type CatalogWarning struct {
	Key        string `json:"key"`
	ProductKey string `json:"product_key"`
	Message    string `json:"message"`
}

// CatalogFailure is an object of a document that did not apply, and why:
// none of a price's methods can sell it, its provider did not answer, or a
// write refused it. The document's other objects applied without it.
type CatalogFailure struct {
	Object     CatalogObjectKind `json:"object"`
	Key        string            `json:"key"`
	ProductKey *string           `json:"product_key"`
	Message    string            `json:"message"`
}

// Name is the object as a person reads it: "price monthly of product gold".
func (f CatalogFailure) Name() string { return catalogObjectName(f.Object, f.Key, f.ProductKey) }

// CatalogObjectKind is a catalog object a document declares: a product, one
// of its price keys, a meter, an allowance, or the keys granted every customer
// (a grant keyed "") or a trust tier's (keyed by the tier). Each applies whole
// or not at all, independently of the others.
type CatalogObjectKind string

const (
	CatalogObjectProduct                 CatalogObjectKind = "product"
	CatalogObjectPrice                   CatalogObjectKind = "price"
	CatalogObjectMeter                   CatalogObjectKind = "meter"
	CatalogObjectAllowance               CatalogObjectKind = "allowance"
	CatalogObjectGrant                   CatalogObjectKind = "grant"
	CatalogObjectEntitlementReplacements CatalogObjectKind = "entitlement_replacements"
)

// CatalogChange is one object a document changed: the fields it set and the
// object's revision after. ProductKey names a price's product.
type CatalogChange struct {
	Object     CatalogObjectKind `json:"object"`
	Key        string            `json:"key"`
	ProductKey *string           `json:"product_key"`
	Fields     []string          `json:"fields"`
	Revision   int64             `json:"revision"`
}

func catalogObjectName(object CatalogObjectKind, key string, productKey *string) string {
	if productKey != nil {
		return fmt.Sprintf("price %s of product %s", key, *productKey)
	}
	switch {
	case object == CatalogObjectEntitlementReplacements:
		return "entitlement replacements"
	case object == CatalogObjectGrant && key == "":
		return "default entitlements"
	case object == CatalogObjectGrant:
		return fmt.Sprintf("tier %s entitlements", key)
	}
	return fmt.Sprintf("%s %s", object, key)
}

// EntitlementChange is how one catalog edit changed an existing product's
// keys. Holders of the product gain Added and lose Removed at once, unless
// another product they hold grants a removed key.
type EntitlementChange struct {
	ProductID  ProductID `json:"product_id"`
	ProductKey string    `json:"product_key"`
	Added      []string  `json:"added"`
	Removed    []string  `json:"removed"`
	// Holders is how many customers held the product when it changed: whose
	// access the edit changed.
	Holders int64 `json:"holders"`
}
