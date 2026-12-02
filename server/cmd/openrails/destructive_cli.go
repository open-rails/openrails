package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/server/internal/hostconfig"
	"github.com/spf13/cobra"
)

func newDestructiveHoldsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "destructive-holds", Short: "Inspect and reset the destructive-action breaker's trips", Long: `The destructive-action breaker trips when a merchant's or the deployment's
destructive actions pass their hourly or daily quota: customers' own cancels
and card removals, staff, host and automation commands, and irreversible
provider writes. While tripped, new destructive actions in its scope are
refused and queued irreversible provider writes held; reads and effects
already started continue.

A trip holds for a day from when it tripped, then ends by itself. Review
before resetting it sooner: find what tripped it in the findings queue, revoke a
credential where appropriate, and reconcile held writes ("openrails intents").
A reset records the operator and reason and restarts the scope's windows. Over
HTTP a merchant trip takes merchant:config:manage, a deployment trip
root:admin-rate-limits:unlock, from a self-acting person other than the
triggering actor. Contact-erasure holds are listed and cleared here too.`}
	var limit int
	var after string
	list := &cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var id billing.DestructiveHoldID
		if after != "" {
			var err error
			id, err = billing.ParseDestructiveHoldID(after)
			if err != nil {
				return err
			}
		}
		return withCLIDB(cmd, func(ctx context.Context, database *db.DB) error {
			gate := destructive.NewAdmissions(database, nil, nil, intents.BreakerOperations())
			var cursor *uuid.UUID
			if !id.IsZero() {
				value := id.UUID()
				cursor = &value
			}
			addresses, err := gate.ListOpenHoldsDirectory(ctx, limit, cursor)
			if err != nil {
				return err
			}
			items := make([]billing.DestructiveHoldReview, 0, len(addresses))
			for _, address := range addresses {
				hold, err := gate.GetHold(ctx, address.MerchantID, address.ID)
				if err != nil {
					return err
				}
				items = append(items, hold.Review())
			}
			return printJSON(cmd.OutOrStdout(), items)
		})
	}}
	list.Flags().IntVar(&limit, "limit", 100, "maximum incidents, 1 to 100")
	list.Flags().StringVar(&after, "after", "", "last incident ID from the preceding page")
	var issuer, actor, reason string
	clear := &cobra.Command{Use: "clear <merchant> <hold-id>", Short: "Reset one breaker trip, or clear an erasure hold, after review", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(issuer) == "" || strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" {
			return fmt.Errorf("operator-issuer, operator and reason are required")
		}
		id, err := billing.ParseDestructiveHoldID(args[1])
		if err != nil {
			return err
		}
		return withCLIDB(cmd, func(ctx context.Context, database *db.DB) error {
			mid, err := merchantArg(ctx, database, args[0])
			if err != nil {
				return err
			}
			cfg := hostconfig.Engine(ctx)
			runtime := &app.Runtime{DB: database, Config: cfg, Log: slog.Default()}
			if err := runtime.WireOneOffDestructiveAdmissions(ctx); err != nil {
				return err
			}
			defer runtime.Close(context.WithoutCancel(ctx))
			hold, err := runtime.DestructiveAdmissions.Clear(ctx, mid.UUID(), id.UUID(), destructive.Actor{Issuer: issuer, ID: actor, Credential: "trusted-operator"}, reason)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), hold.View())
		})
	}}
	clear.Flags().StringVar(&issuer, "operator-issuer", "", "verified operator's identity issuer")
	clear.Flags().StringVar(&actor, "operator", "", "verified human operator's subject ID")
	clear.Flags().StringVar(&reason, "reason", "", "reviewed reason for clearing this incident")
	cmd.AddCommand(list, clear)
	return cmd
}
