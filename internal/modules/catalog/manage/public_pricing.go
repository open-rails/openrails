package manage

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
)

const publicPricingCacheTTL = 45 * time.Second

type publicPricingKey struct {
	merchantID billing.MerchantID
	slug       string
}

type publicPricingEntry struct {
	table     *billing.PublicPricingTable
	expiresAt time.Time
}

type publicPricingCache struct {
	mu      sync.RWMutex
	entries map[publicPricingKey]publicPricingEntry
	now     func() time.Time
}

func newPublicPricingCache() *publicPricingCache {
	return &publicPricingCache{
		entries: make(map[publicPricingKey]publicPricingEntry),
		now:     time.Now, //openrails:clock in-memory cache TTL uses physical wall clock
	}
}

func (c *publicPricingCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now() //openrails:clock in-memory cache TTL uses physical wall clock
}

func (c *publicPricingCache) get(mid billing.MerchantID, slug string) (*billing.PublicPricingTable, bool) {
	if c == nil {
		return nil, false
	}
	now := c.currentTime()
	c.mu.RLock()
	entry, ok := c.entries[publicPricingKey{merchantID: mid, slug: slug}]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return nil, false
	}
	return clonePublicPricingTable(entry.table), true
}

func (c *publicPricingCache) set(mid billing.MerchantID, slug string, table *billing.PublicPricingTable) {
	if c == nil || table == nil {
		return
	}
	entry := publicPricingEntry{
		table:     clonePublicPricingTable(table),
		expiresAt: c.currentTime().Add(publicPricingCacheTTL),
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[publicPricingKey]publicPricingEntry)
	}
	c.entries[publicPricingKey{merchantID: mid, slug: slug}] = entry
	c.mu.Unlock()
}

func (c *publicPricingCache) invalidate(mid billing.MerchantID) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if mid.IsZero() {
		clear(c.entries)
		return
	}
	for k := range c.entries {
		if k.merchantID == mid {
			delete(c.entries, k)
		}
	}
}

func clonePublicPricingTable(in *billing.PublicPricingTable) *billing.PublicPricingTable {
	if in == nil {
		return nil
	}
	out := *in
	out.Products = make([]billing.PublicPricingProduct, len(in.Products))
	for i, p := range in.Products {
		p.Entitlements = slices.Clone(p.Entitlements)
		p.Prices = slices.Clone(p.Prices)
		out.Products[i] = p
	}
	return &out
}

// InvalidatePublicPricing drops cached buyer pricing projections for mid (or
// for all merchants when mid is zero).
func (s *Service) InvalidatePublicPricing(mid billing.MerchantID) {
	if s == nil {
		return
	}
	s.publicPricing.invalidate(mid)
}

// GetPublicPricing projects the bound merchant's active, non-archived catalog
// onto the unauthenticated buyer pricing-table response. Internal PSP bindings,
// provider identifiers, archived items, merchant configuration, and secrets
// are structurally omitted.
func (s *Service) GetPublicPricing(ctx context.Context, slug string) (*billing.PublicPricingTable, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if s != nil && s.catalog.tx == nil {
		if cached, ok := s.publicPricing.get(mid, slug); ok {
			return cached, nil
		}
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	merchantName := slug
	if s != nil && s.rt.Merchants != nil {
		if name, _, nameErr := s.rt.Merchants.MerchantSettings(ctx, mid); nameErr == nil && strings.TrimSpace(name) != "" {
			merchantName = strings.TrimSpace(name)
		}
	}

	products := []billing.PublicPricingProduct{}
	for page := (billing.PageRequest{Limit: billing.MaxPageLimit}); ; {
		res, err := s.listProductsWithPrices(ctx, billing.ProductListParams{
			PageRequest: page,
			Archived:    new(false),
			ForSale:     new(true),
		}, false)
		if err != nil {
			return nil, err
		}
		for _, p := range res.Items {
			if p.Archived {
				continue
			}
			if projected, ok := ProjectPublicPricingProduct(p); ok {
				products = append(products, projected)
			}
		}
		if res.Next == "" {
			break
		}
		page.Cursor = res.Next
	}

	slices.SortFunc(products, comparePublicPricingProducts)
	table := &billing.PublicPricingTable{
		MerchantSlug: slug,
		MerchantName: merchantName,
		Products:     products,
	}
	if s != nil && s.catalog.tx == nil {
		s.publicPricing.set(mid, slug, table)
	}
	return table, nil
}

// ProjectPublicPricingProduct converts an active catalog product into its
// buyer-safe public pricing-table representation. Returns false if the product
// is archived or has no active buyer-facing fixed prices.
func ProjectPublicPricingProduct(p billing.Product) (billing.PublicPricingProduct, bool) {
	if p.Archived {
		return billing.PublicPricingProduct{}, false
	}
	activePrices := make([]billing.Price, 0, len(p.Prices))
	for _, pr := range p.Prices {
		if pr.Archived || (pr.Provider != nil && pr.Provider.Retired) {
			continue
		}
		activePrices = append(activePrices, pr)
	}
	buyerPrices := billing.BuyerPrices(activePrices)
	prices := make([]billing.PublicPricingPrice, 0, len(buyerPrices))
	for _, pr := range buyerPrices {
		if pr.Archived || pr.FixedPriceTerms == nil {
			continue
		}
		billingType := billing.PublicPriceOneTime
		if pr.BillingIntervalHours != nil || pr.BillingIntervalMonths != nil {
			billingType = billing.PublicPriceRecurring
		}
		prices = append(prices, billing.PublicPricingPrice{
			ID:                    pr.ID,
			Key:                   pr.Key,
			BillingType:           billingType,
			Amount:                pr.UnitAmount,
			Currency:              pr.Currency,
			CustomerAmount:        pr.CustomerAmount,
			Quantity:              pr.Quantity,
			AccessDurationHours:   pr.AccessDurationHours,
			BillingIntervalHours:  pr.BillingIntervalHours,
			BillingIntervalMonths: pr.BillingIntervalMonths,
		})
	}
	if len(prices) == 0 {
		return billing.PublicPricingProduct{}, false
	}
	slices.SortFunc(prices, comparePublicPricingPrices)

	entitlements := slices.Clone(p.Entitlements)
	if entitlements == nil {
		entitlements = []string{}
	}
	return billing.PublicPricingProduct{
		ID:           p.ID,
		Key:          p.Key,
		DisplayName:  p.DisplayName,
		Description:  p.Description,
		TierGroup:    p.TierGroup,
		TierRank:     p.TierRank,
		Entitlements: entitlements,
		CreditGrant:  p.CreditGrant,
		Prices:       prices,
	}, true
}

func comparePublicPricingProducts(a, b billing.PublicPricingProduct) int {
	aHasGroup, bHasGroup := a.TierGroup != nil && *a.TierGroup != "", b.TierGroup != nil && *b.TierGroup != ""
	if aHasGroup != bHasGroup {
		if aHasGroup {
			return -1
		}
		return 1
	}
	if aHasGroup && *a.TierGroup != *b.TierGroup {
		return cmp.Compare(*a.TierGroup, *b.TierGroup)
	}
	if a.TierRank != b.TierRank {
		return cmp.Compare(a.TierRank, b.TierRank)
	}
	if a.Key != b.Key {
		return cmp.Compare(a.Key, b.Key)
	}
	return cmp.Compare(a.ID.String(), b.ID.String())
}

func comparePublicPricingPrices(a, b billing.PublicPricingPrice) int {
	if a.Currency != b.Currency {
		return cmp.Compare(string(a.Currency), string(b.Currency))
	}
	if a.BillingType != b.BillingType {
		return cmp.Compare(string(a.BillingType), string(b.BillingType))
	}
	if c := compareOptInt(a.BillingIntervalMonths, b.BillingIntervalMonths); c != 0 {
		return c
	}
	if c := compareOptInt(a.BillingIntervalHours, b.BillingIntervalHours); c != 0 {
		return c
	}
	if a.Key != b.Key {
		return cmp.Compare(a.Key, b.Key)
	}
	return cmp.Compare(string(a.ID), string(b.ID))
}

func compareOptInt(a, b *int) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	default:
		return cmp.Compare(*a, *b)
	}
}
