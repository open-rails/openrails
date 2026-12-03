package billing

import (
	"fmt"
	"strconv"
	"strings"
)

// CatalogApplicationReceipt is the result of applying a catalog document:
// the revisions before and after, and how many products and prices changed.
// ApplicationID is the document's canonical SHA-256, which the history
// entries of the apply carry. EntitlementChanges lists how the edit changed
// existing products' keys; Changes lists every object the document changed
// and Conflicts every object it skipped. Warnings lists what it could not do.
// Applying a document again reconciles it with the catalog as it is then:
// what differs applies, and an unchanged catalog reports no changes.
type CatalogApplicationReceipt struct {
	ApplicationID      string              `json:"application_id"`
	BaseRevision       int64               `json:"base_revision"`
	AppliedRevision    int64               `json:"applied_revision"`
	ProductsChanged    int                 `json:"products_changed"`
	PricesChanged      int                 `json:"prices_changed"`
	EntitlementChanges []EntitlementChange `json:"entitlement_changes"`
	Changes            []CatalogChange     `json:"changes"`
	Conflicts          []CatalogConflict   `json:"conflicts"`
	Warnings           []CatalogWarning    `json:"warnings"`
}

// String is the receipt for a person, as openrails catalog apply prints it:
// the revisions, each object changed and each one skipped, with why.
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
	for _, c := range r.Conflicts {
		fmt.Fprintf(&b, "  %s\n", c)
	}
	var refused int
	for _, w := range r.Warnings {
		name := catalogObjectName(CatalogObjectPrice, w.Key, &w.ProductKey)
		if w.Refused {
			refused++
			fmt.Fprintf(&b, "  refused %s: %s\n", name, w.Message)
		} else {
			fmt.Fprintf(&b, "  applied %s with warning: %s\n", name, w.Message)
		}
	}
	if len(r.Conflicts) > 0 {
		fmt.Fprintf(&b, "%d object(s) skipped: revisions differ. Read the live catalog and reapply the intended changes.\n", len(r.Conflicts))
	}
	if refused > 0 {
		fmt.Fprintf(&b, "%d price(s) refused and left out; the rest of the document applied. Fix the file and apply it again.\n", refused)
	}
	return b.String()
}

// CatalogWarning is something a document could not do for one price: Refused
// when the price was left out (none of its methods can sell it, or its
// provider did not answer for a new provider price), otherwise the price
// applied without it (a Solana plan not published, a provider's terms not
// read and the cached ones kept).
type CatalogWarning struct {
	Key        string `json:"key"`
	ProductKey string `json:"product_key"`
	Refused    bool   `json:"refused"`
	Message    string `json:"message"`
}

// CatalogObjectKind is a catalog object a document declares: a product, one
// of its price keys, a meter, a limit, or the keys granted every customer
// (a grant keyed "") or a trust tier's (keyed by the tier). Each applies whole
// or not at all.
type CatalogObjectKind string

const (
	CatalogObjectProduct                 CatalogObjectKind = "product"
	CatalogObjectPrice                   CatalogObjectKind = "price"
	CatalogObjectMeter                   CatalogObjectKind = "meter"
	CatalogObjectLimit                   CatalogObjectKind = "limit"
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

// CatalogConflict is one rejected object or entitlement replacement group.
// A missing ExpectedRevision means the document omitted the precondition.
// A missing CurrentRevision means the catalog has no live object at that key.
type CatalogConflict struct {
	Object           CatalogObjectKind `json:"object"`
	Key              string            `json:"key"`
	ProductKey       *string           `json:"product_key"`
	ExpectedRevision *int64            `json:"expected_revision"`
	CurrentRevision  *int64            `json:"current_revision"`
}

func (c CatalogConflict) String() string {
	requested, current := "omitted", "absent"
	if c.ExpectedRevision != nil {
		requested = strconv.FormatInt(*c.ExpectedRevision, 10)
	}
	if c.CurrentRevision != nil {
		current = strconv.FormatInt(*c.CurrentRevision, 10)
	}
	return fmt.Sprintf("%s skipped (expected revision %s, current revision %s)", catalogObjectName(c.Object, c.Key, c.ProductKey), requested, current)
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
