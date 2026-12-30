package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/server/internal/heldmail"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

func newCLIHeldMail(ctx context.Context, database *db.DB) (*heldmail.Service, error) {
	return heldmail.New(heldmail.Config{
		DB:     database,
		Pool:   database.Pool(),
		Schema: config.SchemaName(hostconfig.Engine(ctx)) + "_messages",
		Now:    time.Now,
		Logger: slog.Default(),
	})
}

func printHeldMailOffer(w io.Writer, slug string, sum heldmail.Summary) {
	if sum.Count <= 0 {
		return
	}
	noun := "customer emails remain"
	if sum.Count == 1 {
		noun = "customer email remains"
	}
	span := ""
	if sum.OldestAt != nil && sum.NewestAt != nil {
		span = fmt.Sprintf(" (oldest %s, newest %s)", sum.OldestAt.UTC().Format(time.RFC3339), sum.NewestAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(w, "merchant %s: %d %s held from read-only mode%s; none were sent automatically.\n", slug, sum.Count, noun, span)
	fmt.Fprintf(w, "  inspect: openrails merchant held-mail list --merchant %s\n", slug)
	fmt.Fprintf(w, "  release: openrails merchant held-mail release --merchant %s --all --by NAME --reason TEXT\n", slug)
	fmt.Fprintf(w, "  discard: openrails merchant held-mail discard --merchant %s --all --by NAME --reason TEXT\n", slug)
}

// newMerchantHeldMailCmd inspects, releases, or discards customer emails held
// while a merchant was read-only.
func newMerchantHeldMailCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "held-mail",
		Short: "Inspect, release, or discard customer emails held while a merchant is read-only",
		Long: "Customer emails produced while a merchant is read-only wait in the direct-email outbox and are never sent " +
			"automatically when writes are raised. List them first, then release selected rows (once writes are limited or full) " +
			"or discard stale rows under any posture.",
	}
	cmd.AddCommand(newMerchantHeldMailListCmd(), newMerchantHeldMailReleaseCmd(), newMerchantHeldMailDiscardCmd())
	return cmd
}

func newMerchantHeldMailListCmd() *cobra.Command {
	var slug, customerRaw, category, sinceRaw, beforeRaw, cursor, format string
	var limit int

	cmd := &cobra.Command{
		Use:   "list --merchant NAME [--customer ID] [--category CAT] [--since RFC3339] [--before RFC3339] [--limit N] [--cursor CUR] [--format table|json]",
		Short: "List customer emails currently held for a merchant",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "table" && format != "json" {
				return fmt.Errorf("--format must be table or json, got %q", format)
			}
			cust, since, before, err := parseHeldMailFilters(customerRaw, sinceRaw, beforeRaw)
			if err != nil {
				return err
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
			hm, err := newCLIHeldMail(cmd.Context(), database)
			if err != nil {
				return err
			}
			page, err := hm.List(cmd.Context(), mid, heldmail.ListParams{
				CustomerID: cust,
				Category:   category,
				Since:      since,
				Before:     before,
				Limit:      limit,
				Cursor:     cursor,
			})
			if err != nil {
				return err
			}
			if format == "json" {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(page)
			}
			return writeHeldMailTable(cmd.OutOrStdout(), page)
		},
	}

	cmd.Flags().StringVar(&slug, "merchant", "", "merchant public name or id:<uuid> (required)")
	_ = cmd.MarkFlagRequired("merchant")
	cmd.Flags().StringVar(&customerRaw, "customer", "", "filter by customer UUID")
	cmd.Flags().StringVar(&category, "category", "", "filter by message category")
	cmd.Flags().StringVar(&sinceRaw, "since", "", "include emails created at or after this RFC 3339 timestamp")
	cmd.Flags().StringVar(&beforeRaw, "before", "", "include emails created before this RFC 3339 timestamp")
	cmd.Flags().IntVar(&limit, "limit", 0, "max items per page (default 20, max 100)")
	cmd.Flags().StringVar(&cursor, "cursor", "", "cursor from a previous page's next_cursor")
	cmd.Flags().StringVar(&format, "format", "table", "output format: table or json")
	return cmd
}

func newMerchantHeldMailReleaseCmd() *cobra.Command {
	return newMerchantHeldMailMutationCmd(
		"release",
		"Release held customer emails for delivery",
		"Transitions matching held customer emails to queued so the mail worker delivers them, recording who released them and why. "+
			"Refused while the merchant is read-only or the billing book is disarmed.",
		false,
	)
}

func newMerchantHeldMailDiscardCmd() *cobra.Command {
	return newMerchantHeldMailMutationCmd(
		"discard",
		"Permanently discard held customer emails",
		"Transitions matching held customer emails to discarded under any write posture, recording who discarded them and why.",
		true,
	)
}

func newMerchantHeldMailMutationCmd(verb, short, long string, discard bool) *cobra.Command {
	var slug, customerRaw, category, sinceRaw, beforeRaw, by, reason, format string
	var ids []string
	var all bool
	var limit int

	cmd := &cobra.Command{
		Use:   verb + " --merchant NAME (--ids id1,id2 | --all [--customer ID] [--category CAT] [--since RFC3339] [--before RFC3339] [--limit N]) --by NAME --reason TEXT [--format table|json]",
		Short: short,
		Long:  long,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "table" && format != "json" {
				return fmt.Errorf("--format must be table or json, got %q", format)
			}
			idsChanged := cmd.Flags().Changed("ids")
			if idsChanged && all {
				return fmt.Errorf("--ids and --all are mutually exclusive")
			}
			cleanedIDs := cleanIDList(ids)
			if idsChanged && len(cleanedIDs) == 0 {
				return fmt.Errorf("--ids must name at least one delivery UUID")
			}
			cust, since, before, err := parseHeldMailFilters(customerRaw, sinceRaw, beforeRaw)
			if err != nil {
				return err
			}
			ctx := history.WithSource(cmd.Context(), billing.LogSourceCLI)
			database, err := openCLIDB(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = database.Close() }()
			mid, err := resolveCLIMerchant(ctx, database, slug)
			if err != nil {
				return err
			}
			hm, err := newCLIHeldMail(ctx, database)
			if err != nil {
				return err
			}
			params := heldmail.MutationParams{
				IDs:        cleanedIDs,
				All:        all,
				CustomerID: cust,
				Category:   category,
				Since:      since,
				Before:     before,
				Limit:      limit,
				By:         by,
				Reason:     reason,
			}
			var count int64
			if discard {
				count, err = hm.Discard(ctx, mid, params)
			} else {
				count, err = hm.Release(ctx, mid, params)
			}
			if err != nil {
				return err
			}
			key := "released"
			if discard {
				key = "discarded"
			}
			if format == "json" {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]int64{key: count})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: %d\n", key, count)
			return nil
		},
	}

	cmd.Flags().StringVar(&slug, "merchant", "", "merchant public name or id:<uuid> (required)")
	_ = cmd.MarkFlagRequired("merchant")
	cmd.Flags().StringSliceVar(&ids, "ids", nil, "comma-separated held delivery UUIDs")
	cmd.Flags().BoolVar(&all, "all", false, "select all held emails matching optional filters")
	cmd.Flags().StringVar(&customerRaw, "customer", "", "with --all: filter by customer UUID")
	cmd.Flags().StringVar(&category, "category", "", "with --all: filter by message category")
	cmd.Flags().StringVar(&sinceRaw, "since", "", "with --all: include emails created at or after this RFC 3339 timestamp")
	cmd.Flags().StringVar(&beforeRaw, "before", "", "with --all: include emails created before this RFC 3339 timestamp")
	cmd.Flags().IntVar(&limit, "limit", 0, "with --all: cap how many held emails to act on (oldest first)")
	cmd.Flags().StringVar(&by, "by", "", "who authorizes this action (required)")
	_ = cmd.MarkFlagRequired("by")
	cmd.Flags().StringVar(&reason, "reason", "", "why these emails are acted on (required)")
	_ = cmd.MarkFlagRequired("reason")
	cmd.Flags().StringVar(&format, "format", "table", "output format: table or json")
	return cmd
}

func parseHeldMailFilters(customerRaw, sinceRaw, beforeRaw string) (billing.CustomerID, time.Time, time.Time, error) {
	var cust billing.CustomerID
	var since, before time.Time
	if raw := strings.TrimSpace(customerRaw); raw != "" {
		parsed, err := billing.ParseCustomerID(raw)
		if err != nil {
			return cust, since, before, fmt.Errorf("invalid --customer %q: %w", raw, err)
		}
		cust = parsed
	}
	if raw := strings.TrimSpace(sinceRaw); raw != "" {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return cust, since, before, fmt.Errorf("invalid --since %q (want RFC 3339): %w", raw, err)
		}
		since = t.UTC()
	}
	if raw := strings.TrimSpace(beforeRaw); raw != "" {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return cust, since, before, fmt.Errorf("invalid --before %q (want RFC 3339): %w", raw, err)
		}
		before = t.UTC()
	}
	return cust, since, before, nil
}

func writeHeldMailTable(w io.Writer, page heldmail.Page) error {
	if len(page.Items) == 0 {
		fmt.Fprintln(w, "No held customer mail.")
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tCREATED AT\tCATEGORY\tCUSTOMER\tADDRESS\tTITLE")
	for _, it := range page.Items {
		cust := "-"
		if it.CustomerID != nil {
			cust = it.CustomerID.String()
		}
		addr := it.Address
		if addr == "" {
			addr = "-"
		}
		title := it.Title
		if title == "" {
			title = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			it.ID, it.CreatedAt.UTC().Format(time.RFC3339), it.Category, cust, addr, title)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if page.HasMore && page.NextCursor != "" {
		fmt.Fprintf(w, "\nNext cursor: %s\n", page.NextCursor)
	}
	return nil
}
