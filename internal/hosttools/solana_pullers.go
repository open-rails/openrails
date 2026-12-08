package hosttools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	vaultapi "github.com/hashicorp/vault/api"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/deploymentdocs"
	boot "github.com/open-rails/openrails/internal/merchantbootstrap"
	"github.com/open-rails/openrails/internal/merchants"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/vaultconn"
)

// SolanaPullerSyncOptions configures an operator run of SyncSolanaPlanPullers.
type SolanaPullerSyncOptions struct {
	Config               *billing.Config
	DeploymentConfigPins map[string]config.LockSource
	PGXPool              *pgxpool.Pool
	Vault                *vaultapi.Client
	// Merchant selects one merchant by slug or id:<uuid>; empty syncs every
	// active merchant in the directory.
	Merchant             string
	MerchantManifest     *boot.BillingConfig
	MerchantManifestPath string
	// DryRun reads live on-chain Plan accounts and reports planned Pullers[4]
	// changes without signing or submitting update_plan transactions.
	DryRun bool
}

// SolanaPlanPullerSyncReport is the JSON-friendly outcome for one Plan PDA.
type SolanaPlanPullerSyncReport struct {
	MerchantID   string   `json:"merchant_id"`
	MerchantSlug string   `json:"merchant_slug,omitempty"`
	PSPID        string   `json:"psp_id"`
	PlanPDA      string   `json:"plan_pda"`
	Owner        string   `json:"owner"`
	Before       []string `json:"before"`
	After        []string `json:"after"`
	Changed      bool     `json:"changed"`
	DryRun       bool     `json:"dry_run,omitempty"`
	Signature    string   `json:"signature,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// SolanaPullerSyncReceipt summarizes a sync-pullers run across all targeted
// active Solana plans.
type SolanaPullerSyncReceipt struct {
	DryRun  bool                         `json:"dry_run,omitempty"`
	Checked int                          `json:"checked"`
	Updated int                          `json:"updated"`
	Failed  int                          `json:"failed"`
	Plans   []SolanaPlanPullerSyncReport `json:"plans"`
}

// SyncSolanaPlanPullers loads the effective deployment configuration (including
// Vault deployment overrides, if writable) and reconciles on-chain Pullers[4]
// via update_plan across every active Solana plan for the selected merchant(s).
func SyncSolanaPlanPullers(ctx context.Context, logger *slog.Logger, opts SolanaPullerSyncOptions) (*SolanaPullerSyncReceipt, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if opts.Config == nil {
		return nil, errors.New("solana sync-pullers: configuration is required")
	}
	effectiveCfg, err := effectiveSolanaDeploymentConfig(ctx, logger, *opts.Config, opts.DeploymentConfigPins, opts.Vault)
	if err != nil {
		return nil, err
	}
	database, err := openEmbeddedDB(logger, effectiveCfg, opts.PGXPool)
	if err != nil {
		return nil, err
	}
	defer func() { _ = database.Close() }()

	directory, err := merchants.NewDirectoryService(logger, database.DataPool())
	if err != nil {
		return nil, err
	}
	targets, err := resolveSyncMerchants(ctx, database.Gen(ctx), directory, opts.Merchant)
	if err != nil {
		return nil, err
	}

	receipt := &SolanaPullerSyncReceipt{
		DryRun: opts.DryRun,
		Plans:  []SolanaPlanPullerSyncReport{},
	}
	var errs []error
	for _, target := range targets {
		opened, err := boot.OneOffMerchants(ctx, effectiveCfg, database, opts.Vault, nil, target.ID, opts.MerchantManifest, opts.MerchantManifestPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("merchant %s configuration: %w", target.Slug, err))
			continue
		}
		crankers, cerr := recurring.BuildCrankers(effectiveCfg.Solana, opened.SolanaTransit, controls.View{DB: database})
		if cerr != nil {
			opened.Close()
			errs = append(errs, fmt.Errorf("merchant %s crankers: %w", target.Slug, cerr))
			continue
		}
		resolver := &solanamodule.MerchantRPCBuilder{
			MerchantsFn: func() *merchants.Service { return opened.Service },
			Postures:    controls.View{DB: database},
			Log:         logger,
		}
		submitter := recurring.NewSignerSubmitter(crankers, resolver.Resolve)
		planSvc := recurring.NewPlanServiceWithReader(submitter, resolver.ChainReader(), resolver.RecurringTokens, resolver.Treasury)
		rt := &app.Runtime{
			DB:                database,
			Config:            effectiveCfg,
			SolanaCrankers:    crankers,
			SolanaPlanService: planSvc,
			SolanaRPCResolver: resolver,
			Log:               logger,
		}
		items, serr := rt.SyncSolanaPlanPullers(ctx, target.ID, opts.DryRun)
		opened.Close()
		if serr != nil {
			errs = append(errs, fmt.Errorf("merchant %s: %w", target.Slug, serr))
		}
		for _, item := range items {
			receipt.Checked++
			rep := SolanaPlanPullerSyncReport{
				MerchantID:   item.MerchantID.String(),
				MerchantSlug: target.Slug,
				PSPID:        item.PSPID.String(),
				PlanPDA:      item.PlanPDA,
				Owner:        item.Owner,
				Before:       nonNilStrings(item.Before),
				After:        nonNilStrings(item.After),
				Changed:      item.Changed,
				DryRun:       item.DryRun,
				Signature:    item.Signature,
			}
			if item.Err != nil {
				rep.Error = item.Err.Error()
				receipt.Failed++
			} else if item.Changed {
				receipt.Updated++
			}
			receipt.Plans = append(receipt.Plans, rep)
		}
	}
	return receipt, errors.Join(errs...)
}

func effectiveSolanaDeploymentConfig(ctx context.Context, logger *slog.Logger, base billing.Config, pins map[string]config.LockSource, client *vaultapi.Client) (*billing.Config, error) {
	conn, err := vaultconn.Open(ctx, logger, &base, client)
	if err != nil {
		return nil, fmt.Errorf("solana sync-pullers: open Vault: %w", err)
	}
	defer conn.Close()
	if conn.KV == nil {
		cfg := base.WithDefaults()
		return &cfg, nil
	}
	src, err := deploymentdocs.NewVaultSource(conn.KV, base.Vault.ScopePrefix)
	if err != nil {
		return nil, fmt.Errorf("solana sync-pullers: open Vault deployment config: %w", err)
	}
	cache := deploymentdocs.NewCache(logger, base, pins, src)
	defer cache.Close()
	if err := cache.Reload(ctx); err != nil {
		return nil, fmt.Errorf("solana sync-pullers: reload Vault deployment config: %w", err)
	}
	eff := *cache.Effective()
	return &eff, nil
}

type syncMerchantTarget struct {
	ID   billing.MerchantID
	Slug string
}

type activeMerchantLister interface {
	ListActiveMerchantIDs(ctx context.Context) ([]uuid.UUID, error)
}

func resolveSyncMerchants(ctx context.Context, q activeMerchantLister, directory *merchants.Service, selector string) ([]syncMerchantTarget, error) {
	selector = strings.TrimSpace(selector)
	if selector != "" {
		if rawID, ok := strings.CutPrefix(selector, "id:"); ok {
			id, err := billing.ParseMerchantID(strings.TrimSpace(rawID))
			if err != nil {
				return nil, fmt.Errorf("invalid merchant id %q: %w", selector, err)
			}
			m, err := directory.Get(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("resolve merchant %q: %w", selector, err)
			}
			return []syncMerchantTarget{{ID: m.ID, Slug: m.Slug}}, nil
		}
		m, err := directory.GetBySlug(ctx, selector)
		if err != nil {
			return nil, fmt.Errorf("resolve merchant %q: %w", selector, err)
		}
		return []syncMerchantTarget{{ID: m.ID, Slug: m.Slug}}, nil
	}
	ids, err := q.ListActiveMerchantIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list active merchants: %w", err)
	}
	out := make([]syncMerchantTarget, 0, len(ids))
	for _, raw := range ids {
		id := billing.MerchantID(raw)
		slug := id.String()
		if m, err := directory.Get(ctx, id); err == nil && m != nil {
			slug = m.Slug
		}
		out = append(out, syncMerchantTarget{ID: id, Slug: slug})
	}
	return out, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
