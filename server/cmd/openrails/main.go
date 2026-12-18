package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/open-rails/authkit"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
	"github.com/open-rails/user-intelligence/outbox"
	"github.com/redis/go-redis/v9"
	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/buildinfo"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/server/internal/bootstrap"
	"github.com/open-rails/openrails/server/internal/controlplane"
	"github.com/open-rails/openrails/server/internal/hostconfig"
	"github.com/open-rails/openrails/server/internal/hostdeps"
	"github.com/open-rails/openrails/server/internal/lifecycle"
)

func main() {
	err := newRootCmd().Execute()
	closeCLI()
	if err != nil {
		os.Exit(1)
	}
}

type redisLogger struct{ log *slog.Logger }

func (l redisLogger) Printf(ctx context.Context, format string, v ...interface{}) {
	l.log.WarnContext(ctx, fmt.Sprintf(format, v...))
}

func newRootCmd() *cobra.Command {
	build := buildinfo.Get()
	rootCmd := &cobra.Command{
		Use:   "openrails",
		Short: "OpenRails server",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			// The arguments parsed; a failure from here on is not about usage.
			cmd.SilenceUsage = true
			configPath, err := cmd.Flags().GetString("config")
			if err != nil {
				return fmt.Errorf("failed to get config flag: %w", err)
			}

			cfg, err := hostconfig.Load(configPath)
			if err != nil {
				return fmt.Errorf("failed to load config: %w", err)
			}
			handler, err := cfg.Logger.Handler(os.Stderr)
			if err != nil {
				return err
			}
			slog.SetDefault(slog.New(handler))
			redis.SetLogger(redisLogger{slog.Default()})
			if cfg.EnvFile != "" {
				slog.Info("config: loaded environment overrides", "path", cfg.EnvFile)
			}
			cfg.WarnIgnored(slog.Default())

			cmd.SetContext(hostconfig.NewContext(cmd.Context(), cfg))
			return nil
		},
		Long:    "Standalone OpenRails server for payments, credits, usage, and subscriptions",
		Version: build.Version,
	}
	rootCmd.SetVersionTemplate(build.String() + "\n")

	rootCmd.PersistentFlags().
		StringP("config", "c", "", "Path to config file (default: OPENRAILS_CONFIG, else config.yaml)")

	serverCmd := &cobra.Command{
		Use:   "run-server",
		RunE:  servingCommand(runServer),
		Short: "Start the OpenRails server",
	}
	serverCmd.Flags().Bool("no-workers", false, "Only serve: run-worker processes work the jobs")
	serverCmd.Flags().String("merchant-manifest", "", "MODE-1 merchant manifest converged at boot (default: the conventional "+bootstrap.DefaultMerchantConfigManifestPath+" when present; an explicit path must exist)")

	workerCmd := &cobra.Command{
		Use:   "run-worker",
		RunE:  servingCommand(runWorker),
		Short: "Start OpenRails background workers",
	}
	workerCmd.Flags().String("merchant-manifest", "", "Merchant manifest converged before starting workers (default: the conventional "+bootstrap.DefaultMerchantConfigManifestPath+" when present; an explicit path must exist)")

	// migrate opens its own handle; every other command that touches merchant
	// rows goes through openCLIDB.
	migrateCmd := &cobra.Command{
		Use:   "migrate",
		Short: "Manage all database tables",
	}

	migrateUpCmd := &cobra.Command{
		Use:   "up",
		Short: "Apply OpenRails, AuthKit and River migrations, and the event store's with clickhouse",
		RunE: func(cmd *cobra.Command, args []string) error {
			return applyStandaloneMigrations(cmd.Context(), hostconfig.FromContext(cmd.Context()))
		},
	}

	migratePgCmd := &cobra.Command{
		Use:   "pg",
		Short: "Apply OpenRails, AuthKit and River migrations, and the event store's with clickhouse",
		RunE: func(cmd *cobra.Command, args []string) error {
			return applyStandaloneMigrations(cmd.Context(), hostconfig.FromContext(cmd.Context()))
		},
	}

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print the version, commit and build date",
		Args:  cobra.NoArgs,
		// Needs no config file.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintln(cmd.OutOrStdout(), build)
		},
	}

	migrateCmd.AddCommand(migrateUpCmd, migratePgCmd, newMigrateStatusCmd())
	// Drop cobra's auto-generated `completion` subcommand.
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	rootCmd.AddCommand(serverCmd, workerCmd, migrateCmd, newPushAuthBootstrapCmd(), newSetupLinkCmd(), newPushMerchantConfigCmd(), newDumpMerchantConfigCmd(), newMerchantConfigurationCmd(false), newMerchantConfigurationCmd(true), newDeploymentConfigCmd(), newCatalogCmd(), newSolanaCmd(), newPruneCmd(), newIntentsCmd(), newDisputesCmd(), newAuditCmd(), newBalanceAuditCmd(), newBillingCmd(), newBookCmd(), newMerchantCmd(), newMerchantsCmd(), newSubscriptionsCmd(), newWorkersCmd(), newProviderRefreshCmd(), newAdminLockoutsCmd(), newHoldsCmd(), newUsageCmd(), newCardRetentionCmd())
	rootCmd.AddCommand(versionCmd, &cobra.Command{
		Use:   "healthcheck",
		Short: "Check readiness on the configured HTTP listener",
		Args:  cobra.NoArgs,
		RunE:  checkHealth,
	})
	return rootCmd
}

func checkHealth(cmd *cobra.Command, _ []string) error {
	cfg := hostconfig.FromContext(cmd.Context()).Server
	if ip := net.ParseIP(cfg.Host); ip.IsUnspecified() {
		cfg.Host = "::1"
		if ip.To4() != nil {
			cfg.Host = "127.0.0.1"
		}
	}
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, "http://"+cfg.Addr()+"/health/ready", nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Transport: &http.Transport{},
		Timeout:   2500 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("readiness returned %s", resp.Status)
	}
	return nil
}

// servingCommand also bounds startup interrupted by a signal and cleanup of
// the dependencies the command opened.
func servingCommand(run func(*cobra.Command) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		ctx, shutdownStarted := lifecycle.WithShutdownDeadline(ctx)
		cmd.SetContext(ctx)
		done := make(chan error, 1)
		go func() { done <- run(cmd) }()
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
		case <-shutdownStarted:
		}
		closeCtx, cancel := lifecycle.ShutdownContext(ctx)
		defer cancel()
		select {
		case err := <-done:
			return err
		case <-closeCtx.Done():
			return fmt.Errorf("server: shutdown: %w", closeCtx.Err())
		}
	}
}

func runServer(cmd *cobra.Command) error {
	noWorkers, err := cmd.Flags().GetBool("no-workers")
	if err != nil {
		return fmt.Errorf("failed to read no-workers flag: %w", err)
	}
	manifestPath, err := cmd.Flags().GetString("merchant-manifest")
	if err != nil {
		return fmt.Errorf("failed to read merchant-manifest flag: %w", err)
	}
	slog.Default().Info(buildinfo.Get().String())

	// The boot waits through a failover or slow database start; refused
	// credentials or a missing database fail it. Meanwhile the process is
	// not listening, which is what "not ready" means to a probe.
	ctx := cmd.Context()
	srv, graph, cp, closeDeps, err := openServer(ctx)
	if err != nil {
		if ctx.Err() != nil {
			slog.Default().InfoContext(ctx, "Shutdown requested while booting; exiting", logx.Err(err))
			return nil
		}
		return err
	}
	defer closeDeps()
	closeOnError := func(err error) error {
		closeCtx, cancel := lifecycle.ShutdownContext(ctx)
		defer cancel()
		return errors.Join(err, srv.Close(closeCtx))
	}

	// A mounted bootstrap manifest applies AuthKit authority on first run
	// only. Catalog reconciliation stays an explicit CLI/init-job operation.
	if err := applyStartupBootstrap(ctx, cp); err != nil {
		return closeOnError(fmt.Errorf("startup bootstrap: %w", err))
	}
	if err := refuseExposedDevOperator(ctx, cp, hostconfig.FromContext(ctx).Server.Host); err != nil {
		return closeOnError(err)
	}
	// Provision the manifest's merchants; without Vault the manifest is their
	// configuration. The conventional file is optional; an explicit manifest
	// path must exist.
	if err := bootstrap.ReconcileBootMerchantManifest(ctx, graph.Runtime, cp, manifestPath); err != nil {
		return closeOnError(err)
	}
	// HTTP never serves webhook and async billing APIs when the workers
	// cannot start.
	if noWorkers {
		err = srv.Serve(ctx)
	} else {
		err = srv.Run(ctx)
	}
	if err != nil {
		return err
	}
	slog.Default().InfoContext(ctx, "Billing service shutdown complete")
	return nil
}

func runWorker(cmd *cobra.Command) error {
	manifestPath, err := cmd.Flags().GetString("merchant-manifest")
	if err != nil {
		return fmt.Errorf("failed to read merchant-manifest flag: %w", err)
	}
	// As in runServer, the database wait ends on a stop signal.
	ctx := cmd.Context()
	// The same background work as run-server, without a listener.
	srv, graph, cp, closeDeps, err := openServer(ctx)
	if err != nil {
		if ctx.Err() != nil {
			slog.Default().InfoContext(ctx, "Shutdown requested while booting; exiting", logx.Err(err))
			return nil
		}
		return err
	}
	defer closeDeps()
	if err := bootstrap.ReconcileBootMerchantManifest(ctx, graph.Runtime, cp, manifestPath); err != nil {
		closeCtx, cancel := lifecycle.ShutdownContext(ctx)
		defer cancel()
		return errors.Join(err, srv.Close(closeCtx))
	}
	return srv.RunWorkers(ctx)
}

// applyStandaloneMigrations prepares both schemas without constructing a
// server. Existing single-directory accounts adopt only the explicit platform
// tenant in configuration, never a generated or inferred merchant identity.
func applyStandaloneMigrations(ctx context.Context, host *hostconfig.Config) error {
	if host == nil {
		return errors.New("standalone config is required")
	}
	database, err := openCLIDB(ctx)
	if err != nil {
		return fmt.Errorf("standalone migration pool: %w", err)
	}
	defer database.Close()
	if err := engine.Migrate(ctx, database.Pool(), host.Server.Engine); err != nil {
		return err
	}
	if host.ClickHouse != nil {
		conn, err := hostdeps.ClickHouse(ctx, slog.Default(), host.ClickHouse)
		if err != nil {
			return err
		}
		if conn != nil {
			defer conn.Close()
			chdb := config.ClickHouseDatabase(&host.Server.Engine)
			if err := eventstore.Migrate(ctx, conn, chdb, eventstore.Options{Logger: slog.Default(), EventsKeptDays: config.EventsKeptDays(&host.Server.Engine),
				Serialize: migrate.ClickHouseLock(database.Pool().Config(), chdb)}); err != nil {
				return err
			}
		}
	}
	// The control plane owns the AuthKit/River schema selection. Preserve its
	// configuration without building its roles, HTTP handler or job workers.
	auth, err := controlplane.AuthKit(&host.Server.Engine, controlplane.Options{})
	if err != nil {
		return err
	}
	if err := authkit.Migrate(ctx, database.Pool(), auth.Database, authkit.MigrationOptions{Tenancy: auth.Tenancy, Logger: slog.Default()}); err != nil {
		return err
	}
	msgSchema := config.SchemaName(&host.Server.Engine) + "_messages"
	if err := notifypg.Migrate(ctx, database.Pool(), msgSchema); err != nil {
		return err
	}
	return outbox.Migrate(ctx, database.Pool(), msgSchema)
}
