package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchantbootstrap"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/server/internal/controlplane"
	"github.com/open-rails/openrails/server/internal/hostconfig"
	"github.com/open-rails/openrails/server/internal/hostdeps"
	"github.com/open-rails/openrails/server/internal/operator"
	"github.com/spf13/cobra"
)

// commandControlPlane owns only the account/directory resources an operator
// command needs. It never constructs an engine, HTTP surface or worker fleet.
type commandControlPlane struct {
	db        *db.DB
	cp        *controlplane.ControlPlane
	directory *merchants.Service
	cleanups  []func()
}

func (c *commandControlPlane) close() {
	for i := len(c.cleanups) - 1; i >= 0; i-- {
		c.cleanups[i]()
	}
}

func openCLIControlPlane(ctx context.Context) (_ *commandControlPlane, err error) {
	h := hostconfig.FromContext(ctx)
	if h == nil {
		return nil, fmt.Errorf("config not loaded")
	}
	c := &commandControlPlane{}
	defer func() {
		if err != nil {
			c.close()
		}
	}()
	c.db, err = openCLIDB(ctx)
	if err != nil {
		return nil, err
	}
	c.cleanups = append(c.cleanups, func() { _ = c.db.Close() })
	c.directory, err = merchants.NewDirectoryService(slog.Default(), c.db.DataPool())
	if err != nil {
		return nil, err
	}
	opts := controlplane.Options{Naming: h.Server.Naming, Console: !h.Server.AdminConsole.Disabled, SessionConfig: c.db.SessionConfig()}
	akCfg, err := controlplane.AuthKit(&h.Server.Engine, opts)
	if err != nil {
		return nil, err
	}
	// AuthKit requires its HTTP configuration while the merchant persona can
	// register OAuth clients. Retain that policy, but never mount its handler.
	// Keep AuthKit's pool independent: its authority reads may run inside a
	// merchant transaction even when the configured billing pool has one slot.
	pool, err := pgxpool.NewWithConfig(ctx, c.db.Pool().Config())
	if err != nil {
		return nil, err
	}
	c.cleanups = append(c.cleanups, pool.Close)
	source, closeKeys, err := hostdeps.AuthKeys(slog.Default(), h)
	if err != nil {
		return nil, err
	}
	c.cleanups = append(c.cleanups, closeKeys)
	deps := authkit.Deps{Postgres: pool, Logger: slog.Default(), KeySource: source}
	if h.SMTP != nil {
		sender, err := hostdeps.NewEmailSender(*h.SMTP)
		if err != nil {
			slog.WarnContext(ctx, "SMTP email disabled", "error", err)
		} else {
			deps.Email = sender
		}
	}
	ak, err := authkit.New(ctx, akCfg, deps)
	if err != nil {
		return nil, err
	}
	c.cleanups = append(c.cleanups, func() { _ = ak.Close(context.WithoutCancel(ctx)) })
	c.cp, err = controlplane.New(slog.Default(), ak, &h.Server.Engine, akCfg, pool, opts)
	if err != nil {
		return nil, err
	}
	c.cp.BindMerchants(c.directory)
	return c, nil
}

func (c *commandControlPlane) loadMerchants(ctx context.Context) error {
	rt, closeMerchants, err := openCLIMerchants(ctx, c.db, billing.MerchantID{})
	if err != nil {
		return err
	}
	c.cleanups = append(c.cleanups, closeMerchants)
	c.directory = rt.Merchants
	c.cp.BindMerchants(c.directory)
	return nil
}

// openCLIMerchants is every command's merchant configuration: Vault's, else a
// file source, which a merchant's manifest entry fills when one is named. Its
// writes are armed as a server's are: the admission owner, the River producer
// its incident alerts need and Vault's fingerprint key.
func openCLIMerchants(ctx context.Context, database *db.DB, merchant billing.MerchantID) (*app.Runtime, func(), error) {
	cfg := hostconfig.Engine(ctx)
	vault, err := cliVault(ctx)
	if err != nil {
		return nil, nil, err
	}
	var opened *merchantbootstrap.Merchants
	if merchant.IsZero() {
		opened, err = merchantbootstrap.OpenMerchants(ctx, cfg, database, vault, nil)
	} else {
		opened, err = merchantbootstrap.OneOffMerchants(ctx, cfg, database, vault, nil, merchant, nil, "")
	}
	if err != nil {
		return nil, nil, err
	}
	rt := &app.Runtime{DB: database, Config: cfg, Merchants: opened.Service, MerchantConfig: opened.Service.Config(), Log: slog.Default()}
	closeAll := func() { _ = rt.Close(context.WithoutCancel(ctx)); opened.Close() }
	if err := rt.WireOneOffDestructiveAdmissions(ctx); err != nil {
		closeAll()
		return nil, nil, err
	}
	return rt, closeAll, nil
}

func (c *commandControlPlane) ProvisionMerchant(ctx context.Context, req billing.ProvisionMerchantParams) (*billing.ProvisionMerchantResult, error) {
	return operator.ProvisionMerchant(ctx, c.cp, req)
}

func (c *commandControlPlane) GetMerchant(ctx context.Context, id billing.MerchantID) (*billing.Merchant, error) {
	return c.directory.DirectoryEntry(ctx, id)
}

func (c *commandControlPlane) RenameMerchant(ctx context.Context, id billing.MerchantID, req billing.RenameMerchantParams) (*billing.MerchantName, error) {
	m, err := c.cp.RenameMerchant(ctx, id, req.Name, "", true)
	if err != nil {
		return nil, err
	}
	return &billing.MerchantName{ID: m.ID, Name: m.Slug}, nil
}

func (c *commandControlPlane) DeleteMerchant(ctx context.Context, id billing.MerchantID) (*billing.Merchant, error) {
	return c.directory.SoftDelete(ctx, id)
}

func (c *commandControlPlane) RestoreMerchant(ctx context.Context, id billing.MerchantID) (*billing.Merchant, error) {
	return c.directory.Restore(ctx, id)
}

// Directory reads retain config-backed display names, but need no AuthKit.
func withCLIDirectory(cmd *cobra.Command, run func(context.Context, *db.DB, *merchants.Service) error) error {
	return withCLIDB(cmd, func(ctx context.Context, database *db.DB) error {
		rt, closeMerchants, err := openCLIMerchants(ctx, database, billing.MerchantID{})
		if err != nil {
			return err
		}
		defer closeMerchants()
		return run(ctx, database, rt.Merchants)
	})
}
