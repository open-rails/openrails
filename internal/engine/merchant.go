package engine

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	boot "github.com/open-rails/openrails/internal/merchantbootstrap"
)

// prePairDeclared registers and pairs live/test merchant rows that share a
// slug before SyncConfig reconciles their PSPs and custodians, so a merchant's
// live and test books can claim the same provider account across classes on
// first boot.
func prePairDeclared(ctx context.Context, a *app.App, declarations []billing.MerchantDeclaration) {
	if a == nil || a.Runtime == nil || a.Runtime.DB == nil || a.Runtime.Merchants == nil {
		return
	}
	type pair struct{ hasLive, hasTest bool }
	bySlug := map[string]pair{}
	for _, m := range declarations {
		env, err := billing.NormalizeMerchantEnvironment(m.Environment)
		if err != nil {
			continue
		}
		p := bySlug[m.Slug]
		if env == billing.MerchantEnvironmentTest {
			p.hasTest = true
		} else {
			p.hasLive = true
		}
		bySlug[m.Slug] = p
	}
	for slug, p := range bySlug {
		if !p.hasLive || !p.hasTest {
			continue
		}
		liveID, err := db.RegisterUnboundMerchant(ctx, a.Runtime.DB.Qx(ctx), db.RegisterUnboundMerchantOptions{Slug: slug, Environment: billing.MerchantEnvironmentLive})
		if err != nil {
			continue
		}
		testID, err := db.RegisterUnboundMerchant(ctx, a.Runtime.DB.Qx(ctx), db.RegisterUnboundMerchantOptions{Slug: slug, Environment: billing.MerchantEnvironmentTest})
		if err != nil {
			continue
		}
		_ = a.Runtime.Merchants.Pair(ctx, liveID, testID)
	}
}

// upsertMerchantConfig provisions one declared merchant before HTTP routes or
// workers can observe a partially configured runtime. A document it cannot
// serve is refused alone (the cache reports it).
func upsertMerchantConfig(ctx context.Context, a *app.App, m billing.MerchantDeclaration) (billing.MerchantID, error) {
	if a == nil || a.Runtime == nil || a.Runtime.DB == nil {
		return billing.MerchantID{}, fmt.Errorf("openrails: app database not initialized")
	}
	directory := a.Runtime.Merchants
	if directory == nil {
		return billing.MerchantID{}, fmt.Errorf("openrails: merchant configuration is not wired")
	}
	// The same provisioning embedded.New and the server use: with a file the
	// declaration is the configuration; with Vault it seeds Vault once.
	tn, _, err := boot.ProvisionMerchant(ctx, boot.ProvisionMerchantParams{
		Config:    a.Config,
		Database:  a.Runtime.DB,
		Merchants: directory,
		Slug:      m.Slug,
		Merchant:  m.MerchantDocument,
		Insert:    true,
	})
	if err != nil {
		return billing.MerchantID{}, fmt.Errorf("openrails: upsert merchant config: %w", err)
	}
	return tn.ID, nil
}
