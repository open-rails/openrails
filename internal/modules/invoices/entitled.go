package invoices

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/entitlements"
)

// RefusalEntitlementRequired is also the line's error code.
const RefusalEntitlementRequired = string(billing.CodeEntitlementRequired)

// refuseUnentitled refuses each buyable line whose product requires keys the
// customer does not hold at at.
func refuseUnentitled(ctx context.Context, d *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, lines []QuotedLine, at time.Time, applyDunning bool) error {
	var keys []string
	for _, l := range lines {
		if l.Refusal == nil && l.Product != nil {
			keys = append(keys, l.Product.RequiredEntitlements...)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	var policy entitlements.DunningAccessPolicy
	if applyDunning {
		var err error
		policy, err = entitlements.LoadDunningAccessPolicy(ctx, d)
		if err != nil {
			return err
		}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	held, err := q.CheckDerivedEntitlements(ctx, gen.CheckDerivedEntitlementsParams{
		MerchantID: merchantID, CustomerIds: []uuid.UUID{customerID},
		Entitlements: keys, AtTime: at,
		SuspendDuringDunning: policy.SuspendDuringDunning, SuspendWhenHeld: policy.SuspendWhenHeld,
		RowLimit: int32(len(keys)), // #nosec G115 -- at most billing.MaxLines × syntax.MaxRequiredEntitlements
	})
	if err != nil {
		return err
	}
	holds := make(map[string]bool, len(held))
	for _, h := range held {
		holds[h.Entitlement] = true
	}
	for i := range lines {
		l := &lines[i]
		if l.Refusal != nil || l.Product == nil {
			continue
		}
		var missing []string
		for _, key := range l.Product.RequiredEntitlements {
			if !holds[key] {
				missing = append(missing, key)
			}
		}
		if len(missing) > 0 {
			l.Refusal = &billing.LineRefusal{Code: RefusalEntitlementRequired, Missing: missing,
				Message: "The product sells only to customers who hold " + strings.Join(missing, ", ") + "."}
		}
	}
	return nil
}

// MissingEntitlements are the required entitlements of product the customer
// does not hold at at: what refuses a purchase of it, and a change into it.
func MissingEntitlements(ctx context.Context, d *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, product *models.Product, at time.Time) ([]string, error) {
	lines := []QuotedLine{{Product: product}}
	if err := refuseUnentitled(ctx, d, q, merchantID, customerID, lines, at, true); err != nil || lines[0].Refusal == nil {
		return nil, err
	}
	return lines[0].Refusal.Missing, nil
}

// entitled refuses a sale's line whose product requires keys the customer no
// longer holds at at.
func entitled(ctx context.Context, d *db.DB, q *gen.Queries, merchantID, customerID uuid.UUID, lines []gen.BillingInvoiceLine, at time.Time, applyDunning bool) error {
	ids := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		if l.ProductID != nil {
			ids = append(ids, *l.ProductID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: merchantID, Ids: ids})
	if err != nil {
		return err
	}
	products := make(map[uuid.UUID]*models.Product, len(rows))
	for _, row := range rows {
		p, err := models.ProductFromGen(row)
		if err != nil {
			return err
		}
		products[p.ID] = p
	}
	quoted := make([]QuotedLine, len(lines))
	for i, l := range lines {
		if l.ProductID != nil {
			quoted[i].Product = products[*l.ProductID]
		}
	}
	if err := refuseUnentitled(ctx, d, q, merchantID, customerID, quoted, at, applyDunning); err != nil {
		return err
	}
	for i, l := range quoted {
		if l.Refusal != nil {
			return &LineError{Index: int(lines[i].Position), Refusal: *l.Refusal}
		}
	}
	return nil
}
