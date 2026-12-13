package manage

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
)

func entitlementChange(p *models.Product, change catalog.KeyChange) billing.EntitlementChange {
	return billing.EntitlementChange{
		ProductID: billing.ProductID(p.ID), ProductKey: p.Key,
		Added: nonNil(change.Added), Removed: nonNil(change.Removed),
	}
}

func nonNil(keys []string) []string {
	if keys == nil {
		return []string{}
	}
	return keys
}

// replaceEntitlements moves every product granting each From key to its To
// key, or removes From where To is empty, inside a catalog application.
// Holders follow the products, so they lose From and gain To at once.
func (s *Service) replaceEntitlements(ctx context.Context, pairs []catalogwire.EntitlementReplacement, receipt *billing.CatalogApplicationReceipt) error {
	if len(pairs) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	q := s.catalogDatabase().Gen(ctx)
	changes := map[uuid.UUID]*billing.EntitlementChange{}
	var order []uuid.UUID
	for _, pair := range pairs {
		var to *string
		if pair.To != "" {
			to = &pair.To
		}
		rows, err := q.ReplaceEntitlement(ctx, gen.ReplaceEntitlementParams{MerchantID: mid.UUID(), FromKey: pair.From, ToKey: to})
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			if err := catalog.Authored(ctx, q, mid.UUID()); err != nil {
				return err
			}
		}
		for _, row := range rows {
			change := changes[row.ProductID]
			if change == nil {
				change = &billing.EntitlementChange{ProductID: billing.ProductID(row.ProductID), ProductKey: row.ProductKey, Added: []string{}, Removed: []string{}}
				changes[row.ProductID] = change
				order = append(order, row.ProductID)
			}
			change.Removed = append(change.Removed, pair.From)
			if row.Opened {
				change.Added = append(change.Added, pair.To)
				s.catalog.renames = append(s.catalog.renames, catalogKeyRename{product: row.ProductKey, from: pair.From, to: pair.To})
			}
		}
	}
	if len(order) > 0 {
		if _, err := q.StepProductRevisions(ctx, gen.StepProductRevisionsParams{MerchantID: mid.UUID(), ProductIds: order}); err != nil {
			return err
		}
	}
	announced := make([]*billing.EntitlementChange, len(order))
	for i, id := range order {
		slices.Sort(changes[id].Added)
		slices.Sort(changes[id].Removed)
		announced[i] = changes[id]
	}
	if err := announceKeyChanges(ctx, s.catalogDatabase(), q, mid.UUID(), s.now(), announced); err != nil {
		return err
	}
	slices.SortFunc(announced, func(a, b *billing.EntitlementChange) int { return strings.Compare(a.ProductKey, b.ProductKey) })
	for _, change := range announced {
		receipt.EntitlementChanges = append(receipt.EntitlementChanges, *change)
	}
	receipt.ProductsChanged += len(order)
	return nil
}

// announceKeyChanges counts each changed product's holders into its change
// and tells the host, in the edit's transaction.
func announceKeyChanges(ctx context.Context, database *db.DB, q *gen.Queries, merchantID uuid.UUID, at time.Time, changes []*billing.EntitlementChange) error {
	if len(changes) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(changes))
	for i, c := range changes {
		ids[i] = c.ProductID.UUID()
	}
	policy, err := entitlements.LoadDunningAccessPolicy(ctx, database)
	if err != nil {
		return err
	}
	rows, err := q.CountLiveProductHolders(ctx, gen.CountLiveProductHoldersParams{
		MerchantID:           merchantID,
		ProductIds:           ids,
		At:                   at,
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
	})
	if err != nil {
		return err
	}
	holders := make(map[uuid.UUID]int64, len(rows))
	for _, row := range rows {
		holders[row.ProductID] = row.Holders
	}
	products, err := q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: merchantID, Ids: ids})
	if err != nil {
		return err
	}
	revisions := make(map[uuid.UUID]int64, len(products))
	for _, p := range products {
		revisions[p.ID] = p.Revision
	}
	for _, c := range changes {
		c.Holders = holders[c.ProductID.UUID()]
		data, err := json.Marshal(billing.ProductEntitlementsChangedEvent{ProductID: c.ProductID, ProductKey: c.ProductKey, Added: nonNil(c.Added), Removed: nonNil(c.Removed), Holders: c.Holders})
		if err != nil {
			return err
		}
		revision, ok := revisions[c.ProductID.UUID()]
		if !ok {
			continue
		}
		// Keyed by the revision the edit produced: announcing it again collapses.
		if err := hostevents.Record(ctx, q, hostevents.Fact{MerchantID: merchantID, EventType: string(billing.HostEventProductEntitlementsChanged), SubjectType: "product",
			SubjectID: c.ProductID.UUID(), OccurredAt: at, Data: data, DedupeKey: fmt.Sprintf("product.entitlements_changed:%s:%d", c.ProductID.UUID(), revision)}); err != nil {
			return err
		}
	}
	return nil
}
