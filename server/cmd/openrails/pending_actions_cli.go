package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/service"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

// newMerchantPendingActionsCmd inspects, approves, or discards a merchant's
// concrete staged/held actions queue.
func newMerchantPendingActionsCmd() *cobra.Command {
	var slug, format, category, source, by, reason, cursor string
	var approveIDs, discardIDs []string
	var limit int
	var destructiveConfirmed bool

	cmd := &cobra.Command{
		Use:   "pending-actions --merchant NAME [--format table|json] [--category CAT] [--limit N] [--cursor CUR] [--approve id1,id2] [--discard id1,id2]",
		Short: "Inspect, approve, or discard a merchant's staged pending actions",
		Long: "Reads the merchant's concrete staged/held action queue directly from billing.actions. " +
			"Use --approve to pre-approve or wake selected system actions (never bypasses readonly or a disarmed book) " +
			"or --discard to permanently discard unsubmitted actions under any posture.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "table" && format != "json" {
				return fmt.Errorf("--format must be table or json, got %q", format)
			}
			if len(approveIDs) > 0 && len(discardIDs) > 0 {
				return fmt.Errorf("--approve and --discard cannot be combined in one call")
			}

			database, err := openCLIDB(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = database.Close() }()

			mid, err := resolveCLIMerchant(cmd.Context(), database, slug)
			if err != nil {
				return err
			}

			ctx := history.WithSource(merchant.WithID(cmd.Context(), mid), billing.LogSourceCLI)
			if actor := strings.TrimSpace(by); actor != "" {
				ctx = billingauth.BindStaff(ctx, billingauth.Staff{
					Merchant: mid,
					Identity: billingauth.Identity{
						Subject: actor,
						Invoker: billingauth.Invoker{ID: actor},
					},
				})
				ctx = history.WithAttribution(ctx, history.Attribution{
					Origin:   "admin",
					Actor:    actor,
					Executor: "cli",
				})
			}

			clk := clockwork.NewRealClock()
			svc, err := service.New(slog.Default(), &app.Runtime{
				DB:                    database,
				Clock:                 clk,
				Collector:             checkout.NewCollector(checkout.Deps{DB: database}),
				EntitlementService:    entitlements.NewEntitlementService(database, clk),
				DestructiveAdmissions: destructive.NewAdmissions(database, clk, intents.BreakerOperations()),
			})
			if err != nil {
				return err
			}

			if len(approveIDs) > 0 {
				if strings.TrimSpace(by) == "" {
					return fmt.Errorf("--approve requires --by NAME")
				}
				if strings.TrimSpace(reason) == "" {
					return fmt.Errorf("--approve requires --reason TEXT")
				}
				rawIDs := cleanIDList(approveIDs)
				parsed := make([]billing.ProviderOperationID, 0, len(rawIDs))
				for _, raw := range rawIDs {
					id, err := billing.ParseProviderOperationID(raw)
					if err != nil {
						return fmt.Errorf("invalid action id %q: %w", raw, err)
					}
					parsed = append(parsed, id)
				}
				if err := bindCLIRiverProducer(ctx, hostconfig.Engine(ctx), database); err != nil {
					return err
				}
				res, err := svc.ApprovePendingActions(ctx, billing.ApprovePendingActionsParams{
					IDs:                  parsed,
					Reason:               reason,
					DestructiveConfirmed: destructiveConfirmed,
				})
				if err != nil {
					return err
				}
				approved := make([]string, 0, len(res.Approved))
				for _, id := range res.Approved {
					approved = append(approved, id.String())
				}
				return printPendingActionOutcome(cmd.OutOrStdout(), format, "approved", approved, res.Skipped)
			}

			if len(discardIDs) > 0 {
				if strings.TrimSpace(by) == "" {
					return fmt.Errorf("--discard requires --by NAME")
				}
				if strings.TrimSpace(reason) == "" {
					return fmt.Errorf("--discard requires --reason TEXT")
				}
				src := billing.PendingActionSource(strings.TrimSpace(source))
				res, err := svc.DiscardPendingActions(ctx, billing.DiscardPendingActionsParams{
					IDs:    cleanIDList(discardIDs),
					Source: src,
					Reason: reason,
				})
				if err != nil {
					return err
				}
				discarded := make([]string, 0, len(res.Discarded))
				for _, ref := range res.Discarded {
					discarded = append(discarded, fmt.Sprintf("%s (%s)", ref.ID, ref.Source))
				}
				return printPendingActionOutcome(cmd.OutOrStdout(), format, "discarded", discarded, res.Skipped)
			}

			params := billing.PendingActionsParams{
				PageRequest: billing.PageRequest{
					Limit:  limit,
					Cursor: strings.TrimSpace(cursor),
				},
			}
			if strings.TrimSpace(category) != "" {
				cat := billing.PendingActionCategory(strings.TrimSpace(category))
				params.Category = &cat
			}
			out, err := svc.ListPendingActions(ctx, params)
			if err != nil {
				return err
			}
			if format == "json" {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}
			return writePendingActionsTable(cmd.OutOrStdout(), out)
		},
	}

	cmd.Flags().StringVar(&slug, "merchant", "", "merchant public name or id:<uuid> (required)")
	_ = cmd.MarkFlagRequired("merchant")
	cmd.Flags().StringVar(&format, "format", "table", "output format: table or json")
	cmd.Flags().StringVar(&category, "category", "", "filter by category: charge, reconcile, provider_write")
	cmd.Flags().IntVar(&limit, "limit", 0, fmt.Sprintf("max items per page (default %d, max %d)", billing.PendingActionsDefaultLimit, billing.PendingActionsMaxLimit))
	cmd.Flags().StringVar(&cursor, "cursor", "", "cursor from a previous page's next_cursor")
	cmd.Flags().StringSliceVar(&approveIDs, "approve", nil, "comma-separated pending action IDs to approve")
	cmd.Flags().StringSliceVar(&discardIDs, "discard", nil, "comma-separated pending action IDs to discard")
	cmd.Flags().StringVar(&source, "source", "action", "item source for --discard: action")
	cmd.Flags().BoolVar(&destructiveConfirmed, "destructive-confirmed", false, "with --approve: record single-action destructive admission to clear disarmed for approved items")
	cmd.Flags().StringVar(&by, "by", "", "who approves or discards (required with --approve or --discard)")
	cmd.Flags().StringVar(&reason, "reason", "", "why these actions are approved or discarded (required with --approve or --discard)")
	return cmd
}

func cleanIDList(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		for _, part := range strings.Split(entry, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func printPendingActionOutcome(w io.Writer, format, verb string, ids []string, skipped []billing.PendingActionSkip) error {
	if format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{verb: ids, "skipped": skipped})
	}
	fmt.Fprintf(w, "%s: %d\n", verb, len(ids))
	for _, id := range ids {
		fmt.Fprintf(w, "  %s\n", id)
	}
	if len(skipped) > 0 {
		fmt.Fprintf(w, "skipped: %d\n", len(skipped))
		for _, sk := range skipped {
			fmt.Fprintf(w, "  %s (%s): %s\n", sk.ID, sk.Source, sk.Reason)
		}
	}
	return nil
}

func writePendingActionsTable(w io.Writer, out *billing.PendingActions) error {
	c := out.Controls
	book := "armed"
	if !c.BookArmed {
		book = "disarmed"
	}
	fmt.Fprintf(w, "Pending actions at %s\n", out.At.UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "Controls: writes=%s  destructive=%s  book=%s\n",
		c.Writes, armedWord(c.DestructiveArmed), book)
	if len(out.Items) == 0 {
		fmt.Fprintln(w, "\nNothing pending.")
		return nil
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSOURCE\tCATEGORY\tKIND\tSTATUS\tAPPROVED\tAMOUNT\tCUSTOMER\tSUBSCRIPTION\tBLOCKERS\tREASON")
	for _, it := range out.Items {
		amt := "-"
		if it.Amount != nil {
			amt = it.Amount.String()
			if it.Currency != nil && string(*it.Currency) != "" {
				amt += " " + string(*it.Currency)
			}
		}
		cust := "-"
		if it.CustomerID != nil {
			cust = it.CustomerID.String()
		}
		sub := "-"
		if it.SubscriptionID != nil {
			sub = it.SubscriptionID.String()
		}
		approved := "no"
		if it.Approved {
			approved = "yes"
		}
		blockers := make([]string, 0, len(it.Blockers))
		for _, b := range it.Blockers {
			blockers = append(blockers, string(b))
		}
		blockerStr := "-"
		if len(blockers) > 0 {
			blockerStr = strings.Join(blockers, ",")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			it.ID, it.Source, it.Category, it.Kind, it.Status, approved, amt, cust, sub, blockerStr, it.Reason)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(out.Totals) > 0 {
		fmt.Fprintln(w, "\nTotals:")
		ttw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(ttw, "CATEGORY\tCURRENCY\tCOUNT\tAMOUNT")
		for _, t := range out.Totals {
			cur := "-"
			if t.Currency != nil && string(*t.Currency) != "" {
				cur = string(*t.Currency)
			}
			amt := "-"
			if t.Amount != nil {
				amt = t.Amount.String()
			}
			fmt.Fprintf(ttw, "%s\t%s\t%d\t%s\n", t.Category, cur, t.Count, amt)
		}
		if err := ttw.Flush(); err != nil {
			return err
		}
	}
	if out.HasMore && out.NextCursor != nil && *out.NextCursor != "" {
		fmt.Fprintf(w, "\nNext cursor: %s\n", *out.NextCursor)
	}
	return nil
}
