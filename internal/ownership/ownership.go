// Package ownership reads what holds a unique product for a customer, who
// keeps one live copy of it, or of one product of its tier group: a live
// subscription or access window owns it. Creating a purchase only reads
// that, without a lock. A payment's start takes the customer lock and also
// refuses while another purchase of it has a payment in progress; settlement
// delivers the lines still free and refunds the rest.
package ownership

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// InProgress is how long, from its binding, a live collection of an open
// purchase counts as a payment in progress, refusing another payment of what
// it buys: a card settles in seconds, a hosted page or wallet within it.
// Money an older or closed one brings is refunded where the customer owns
// what it bought by then.
const InProgress = 15 * time.Minute

// Key is what a unique product's holder holds: its tier group, else the
// product.
func Key(product uuid.UUID, tierGroup *string) string {
	if tierGroup != nil && strings.TrimSpace(*tierGroup) != "" {
		return "tier_group:" + *tierGroup
	}
	return "product:" + product.String()
}

// Line is a unique line to check.
type Line struct {
	Product   uuid.UUID
	TierGroup *string
	Key       string
}

// Holders reads what holds the lines' products and tier groups: owners, and
// payments in progress of purchases other than except. Under the customer
// lock it is current.
func Holders(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, lines []Line, except uuid.UUID, at time.Time) ([]gen.ListOwnershipHoldersRow, error) {
	if len(lines) == 0 {
		return nil, nil
	}
	products, keys := make([]uuid.UUID, 0, len(lines)), make([]string, 0, len(lines))
	var groups []string
	for _, l := range lines {
		products, keys = append(products, l.Product), append(keys, l.Key)
		if l.TierGroup != nil {
			groups = append(groups, *l.TierGroup)
		}
	}
	return q.ListOwnershipHolders(ctx, gen.ListOwnershipHoldersParams{
		MerchantID: merchantID, CustomerID: customerID, ProductIds: products, TierGroups: groups, ClaimKeys: keys,
		Now: at, Since: at.Add(-InProgress), ExceptID: except,
	})
}

// HeldBy is the refusal naming what holds line: an owner first, then, when
// paying, a payment in progress. nil when nothing does.
func HeldBy(line Line, holders []gen.ListOwnershipHoldersRow, paying bool) *billing.LineRefusal {
	sameGroup := func(other *string) bool { return line.TierGroup != nil && other != nil && *line.TierGroup == *other }
	for _, kind := range []string{"subscription", "product_access", "checkout_session", "invoice"} {
		for _, h := range holders {
			if h.HolderType != kind {
				continue
			}
			switch kind {
			case "subscription":
				if h.ProductID != line.Product && !sameGroup(h.TierGroup) {
					continue
				}
				hint := "change"
				if h.Status == string(models.StatusCanceled) {
					hint = "resume"
				}
				return held(billing.SubscriptionID(h.HolderID).String(), &hint, "The customer already has this subscription.")
			case "product_access":
				if h.ProductID != line.Product && !sameGroup(h.TierGroup) {
					continue
				}
				return held(billing.EntitlementGrantID(h.HolderID).String(), nil, "The customer already owns this product.")
			}
			if !paying || h.ClaimKey == nil || *h.ClaimKey != line.Key {
				continue
			}
			hint := "resume"
			if kind == "checkout_session" {
				return held(billing.CheckoutSessionID(h.HolderID).String(), &hint, "Another checkout of the customer is paying for this.")
			}
			return held(billing.InvoiceID(h.HolderID).String(), &hint, "An invoice of the customer that buys this is being paid.")
		}
	}
	return nil
}

func held(by string, hint *string, message string) *billing.LineRefusal {
	return &billing.LineRefusal{Code: string(billing.CodeAlreadyOwned), Message: message, OwnedBy: &by, Hint: hint}
}
