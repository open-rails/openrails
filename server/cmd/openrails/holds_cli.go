package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/server/internal/hostconfig"
	"github.com/spf13/cobra"
)

func newHoldsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "holds", Short: "List the open holds and resolve a breaker trip or erasure hold", Long: `A hold is an open incident that holds a class of work: a merchant's
control, the destructive-action breaker's trip, its erasure budget, a PSP's
credentials, availability or staleness, disagreeing replicas, a Solana plan's
owner. What it holds waits on it and runs when it closes.

The breaker trips when a merchant's or the deployment's destructive actions
pass their hourly or daily quota; while tripped, new ones in its scope are
refused and queued irreversible provider writes held. A trip ends by itself a
day after it tripped. Contact erasures past their budget wait until a person
resolves their hold. Review before resolving either: find what tripped it,
revoke a credential where appropriate, and reconcile held writes ("openrails
intents"). Resolving records the operator and reason, restarts the scope's
windows or budget, and runs what waited. Over HTTP it is ResolveIncident.`}
	list := &cobra.Command{Use: "list", Short: "Print the open holds, every merchant's and the deployment's", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return withCLIDB(cmd, func(ctx context.Context, database *db.DB) error {
			types, _ := incidents.Holding()
			q := database.GenDirectory()
			var rows []gen.BillingIncident
			after := uuid.Nil
			for {
				page, err := q.ListOpenHoldingIncidents(ctx, gen.ListOpenHoldingIncidentsParams{Types: types, AfterID: after, RowLimit: 200})
				if err != nil {
					return err
				}
				rows = append(rows, page...)
				if len(page) < 200 {
					break
				}
				after = page[len(page)-1].ID
			}
			out := make([]billing.Incident, 0, len(rows))
			for _, f := range rows {
				out = append(out, incidents.View(f, gen.TallyIncidentItemsRow{}, time.Now()))
			}
			return printJSON(cmd.OutOrStdout(), out)
		})
	}}
	var issuer, actor, reason string
	resolve := &cobra.Command{Use: "resolve <merchant> <incident-id>", Short: "Resolve a breaker trip or erasure hold, the merchant's or the deployment's, after review", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(issuer) == "" || strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" {
			return fmt.Errorf("operator-issuer, operator and reason are required")
		}
		id, err := billing.ParseIncidentID(args[1])
		if err != nil {
			return err
		}
		return withCLIDB(cmd, func(ctx context.Context, database *db.DB) error {
			mid, err := merchantArg(ctx, database, args[0])
			if err != nil {
				return err
			}
			scope := mid.UUID()
			row, err := database.GenDirectory().GetIncident(ctx, gen.GetIncidentParams{ID: id.UUID(), MerchantID: &scope})
			if errors.Is(err, pgx.ErrNoRows) {
				row, err = database.GenDirectory().GetIncident(ctx, gen.GetIncidentParams{ID: id.UUID()})
			}
			if err != nil {
				return fmt.Errorf("incident %s: %w", id, err)
			}
			runtime := &app.Runtime{DB: database, Config: hostconfig.Engine(ctx), Log: slog.Default()}
			if err := runtime.WireOneOffDestructiveAdmissions(ctx); err != nil {
				return err
			}
			defer runtime.Close(context.WithoutCancel(ctx))
			by := destructive.Actor{Issuer: issuer, ID: actor, Credential: "trusted-operator"}
			reset, err := runtime.DestructiveAdmissions.Reset(ctx, scope, row, by, issuer+":"+actor, reason)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), incidents.View(reset, gen.TallyIncidentItemsRow{}, time.Now()))
		})
	}}
	resolve.Flags().StringVar(&issuer, "operator-issuer", "", "verified operator's identity issuer")
	resolve.Flags().StringVar(&actor, "operator", "", "verified human operator's subject ID")
	resolve.Flags().StringVar(&reason, "reason", "", "reviewed reason for resolving this hold")
	cmd.AddCommand(list, resolve)
	return cmd
}
