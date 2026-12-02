package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

// newIntentsCmd wires the provider-intent-ledger CLI:
//
//	openrails intents [--status=pending|all|...] [--rail=...] [--type=...] [--merchant=...]
//
// For a merchant whose write posture is limited or readonly this is the
// dry-run view: the pending rows are exactly the provider writes the executor
// will drain when the posture lifts — user/admin-origin intents under
// limited, system-origin only under full, nothing under readonly.
func newIntentsCmd() *cobra.Command {
	var (
		status       string
		provider     string
		intentType   string
		format       string
		merchantSlug string
		limit        int
	)
	cmd := &cobra.Command{
		Use:   "intents",
		Short: "List the provider intent ledger: queued outbound provider mutations and which mode executes them",
		Long: `Every outbound provider mutation is first a row in billing.provider_intents,
executed by its own River job. This command lists them for one merchant and
writes nothing; "openrails intents cancel" cancels queued ones that never ran.

EXECUTES UNDER is the lowest merchant writes control that runs a row: limited
for user- and admin-origin rows, full for system-origin ones; nothing runs
under readonly. Under limited or readonly the pending rows, and the drain
forecast printed after them, are exactly what "openrails merchant writes full"
will send. Read it before restoring the merchant's writes, and resolve
anything you did not expect first.

Statuses: pending (waiting; LAST FAILURE names a blocker such as the posture, an
unarmed PSP or a provider outage, and the row drains when it lifts),
in_flight, succeeded, failed_retryable, failed (terminal), unknown (the
provider may have executed it), superseded and expired (past their relevance
window, never fired).

An unknown row is never resent. The verifier keeps reading the provider; when
reads cannot settle it, close it with "openrails intents resolve" from an exact
provider receipt or provider-confirmed non-execution. "openrails intents-log"
shows each attempt. A healthy deployment shows few active rows.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runIntentsList(c, status, provider, intentType, format, merchantSlug, limit)
		},
	}
	cmd.Flags().StringVar(&status, "status", "active", "Status filter: active (the live working set: pending, in_flight, failed_retryable, unknown), pending, in_flight, succeeded, failed_retryable, failed (terminal), unknown, superseded, expired, all")
	cmd.Flags().StringVar(&provider, "rail", "", "Rail filter (e.g. nmi, stripe)")
	cmd.Flags().StringVar(&intentType, "type", "", "Intent type filter (e.g. nmi_delete_subscription, manual_rebill, stripe_refund)")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table, json")
	cmd.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	cmd.Flags().IntVar(&limit, "limit", 500, "Maximum rows to list")

	cmd.AddCommand(newIntentsResolveCmd(), newIntentsCancelCmd())
	return cmd
}

// newIntentsCancelCmd cancels a merchant's queued provider intents that
// never ran, by id, type or origin reason, each recorded in the operations
// history with who and why.
func newIntentsCancelCmd() *cobra.Command {
	var (
		merchantSlug, intentType, originReason, by, reason, format string
		ids                                                        []string
		dryRun                                                     bool
	)
	cmd := &cobra.Command{
		Use:   "cancel",
		Short: "Cancel a merchant's queued provider intents that never ran, by id, type or origin reason",
		Long: `Cancels the merchant's pending and retry-waiting provider intents that
--intent, --type and --origin-reason name together (at least one): each becomes
superseded, never sent, and the operations history records who canceled it and
why ("openrails intents-log --phase canceled"). An intent in flight, unknown or
past its submission may have reached its provider: it is left and reported as
skipped. A later producer of the same intent may queue it again.

--dry-run reports what would be canceled and writes nothing.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if strings.TrimSpace(by) == "" {
				return fmt.Errorf("--by is required")
			}
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason is required")
			}
			filter := intents.CancelFilter{Type: intentType, OriginReason: originReason}
			for _, raw := range ids {
				id, err := uuid.Parse(strings.TrimPrefix(strings.TrimSpace(raw), "pin_"))
				if err != nil {
					return fmt.Errorf("--intent %q: %w", raw, err)
				}
				filter.IDs = append(filter.IDs, id)
			}
			format = strings.ToLower(strings.TrimSpace(format))
			if format != "table" && format != "json" {
				return fmt.Errorf("invalid --format %q", format)
			}
			return withIntentsListDB(c, merchantSlug, func(ctx context.Context, database *db.DB) error {
				ctx = history.WithSource(destructive.BindAdmissions(ctx, destructive.NewAdmissions(database, nil, nil, intents.BreakerOperations())), billing.LogSourceCLI)
				out, err := intents.NewStore(database).Cancel(ctx, intents.CancelRequest{Filter: filter, By: by, Reason: reason, DryRun: dryRun})
				if err != nil {
					return err
				}
				return printIntentsCancel(c.OutOrStdout(), out.View(dryRun), format)
			})
		},
	}
	cmd.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	cmd.Flags().StringArrayVar(&ids, "intent", nil, "Intent id to cancel; repeat for several")
	cmd.Flags().StringVar(&intentType, "type", "", "Intent type, e.g. nmi_delete_subscription")
	cmd.Flags().StringVar(&originReason, "origin-reason", "", "Origin reason, exactly as \"openrails intents --format json\" shows it")
	cmd.Flags().StringVar(&by, "by", "", "Who cancels (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "Why (required)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report what would be canceled; write nothing")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table, json")
	return cmd
}

func printIntentsCancel(out io.Writer, res billing.ProviderIntentCancelResult, format string) error {
	if format == "json" {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	verb := "Canceled"
	if res.DryRun {
		verb = "Would cancel"
	}
	fmt.Fprintf(out, "%s %d provider intents; %d skipped (in flight, unknown or past submission)\n\n", verb, len(res.Canceled), len(res.Skipped))
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "INTENT\tTYPE\tWAS\tNOW\tSUBSCRIPTION\tORIGIN REASON")
	row := func(in billing.ProviderIntent, was billing.ProviderIntentStatus) {
		sub, origin := "", ""
		if in.SubscriptionID != nil {
			sub = in.SubscriptionID.String()
		}
		if in.OriginReason != nil {
			origin = *in.OriginReason
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", in.ID, in.Type, was, in.Status, sub, origin)
	}
	for _, c := range res.Canceled {
		row(c.ProviderIntent, c.WasStatus)
	}
	for _, s := range res.Skipped {
		row(s, s.Status)
	}
	return w.Flush()
}

// newIntentsResolveCmd applies operator evidence to one unknown provider
// operation. A provider reference is read back by its exact id and matched to
// the frozen operation before local effects commit; --not-executed records
// provider-confirmed non-execution. Neither resends the unresolved mutation.
func newIntentsResolveCmd() *cobra.Command {
	var (
		merchantSlug string
		intentID     string
		step         string
		reference    string
		notExecuted  bool
		actor        string
		reason       string
	)
	cmd := &cobra.Command{
		Use:   "resolve",
		Short: "Resolve an unknown provider operation with an exact provider receipt or non-execution evidence or an attested empty NMI sale order",
		Long: `Closes one unknown operation from provider evidence; it never resends.

--receipt names the exact provider object (transaction, subscription,
schedule or refund id). It is read back through the merchant's PSP and must
match the frozen operation (a sale: the approved sale of its amount on its
vault; an enrollment: a live, locally unowned subscription on its vault and
plan; a refund: the approved refund of the reserved amount on the original
sale) before the normal receipt path commits its local effects.

--not-executed needs the operation type's own proof. For an NMI or custodian
sale or engine renewal (subscription_collection), that is NMI showing one
definitive decline under the order, or zero transactions with the operator
attesting release without proof of nonexecution. A renewal decline enters
dunning; an empty-order release permits the next attempt under the same order,
read before submission to catch late money. Renewals never release automatically.
Stripe engine renewals refuse operator resolution. A submitted invoice
collection, manual rebill or tier-change proration refuses --not-executed.
An operation that never crossed its submission fence is released on that alone.

--step selects the step of a multi-step operation (nmi_upgrade: successor or
proration; stripe_tier_change: update, schedule or phases). --actor and
--reason are recorded on the operation and in the mutation log.

An NMI refund accepts --not-executed when NMI's transaction report shows no
refund of the original sale since the refund was requested that OpenRails has
not recorded, with --actor and --reason attesting release. A refund NMI refused
outright is released automatically. A Stripe refund still unseen past Stripe's
idempotency window accepts --receipt naming a succeeded refund (re_...) of the
charge for the reserved amount, and --not-executed when Stripe lists no refund
of the charge that OpenRails has not recorded.

An NMI card removal NMI cannot confirm (the customer's removal reference,
pin_<id>, is its --intent) accepts --receipt naming the card's NMI vault id,
with --actor and --reason attesting that the PSP's current key is the card's
NMI account. The current key must read the vault as no longer holding the
card; nothing is sent to NMI.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			id, err := uuid.Parse(strings.TrimPrefix(strings.TrimSpace(intentID), "pin_"))
			if err != nil {
				return fmt.Errorf("--intent must be an operation id: %w", err)
			}
			resolution := intents.Resolution{Step: step, ProviderReference: reference, NotExecuted: notExecuted, Actor: actor, Reason: reason}
			cfg := hostconfig.Engine(c.Context())
			return runIntentsResolve(c.Context(), cfg, merchantSlug, id, resolution)
		},
	}
	cmd.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	cmd.Flags().StringVar(&intentID, "intent", "", "Unknown operation id (required)")
	cmd.Flags().StringVar(&step, "step", "", "Provider step of a multi-step operation (nmi_upgrade: successor or proration; stripe_tier_change: update, schedule or phases)")
	cmd.Flags().StringVar(&reference, "receipt", "", "Exact provider object id: transaction, subscription, schedule, refund or (card removal) vault id")
	cmd.Flags().BoolVar(&notExecuted, "not-executed", false, "Record non-execution or attest release of an empty NMI sale order or a refund with no unrecorded NMI refunds")
	cmd.Flags().StringVar(&actor, "actor", cliActor(), "Operator recorded with the resolution")
	cmd.Flags().StringVar(&reason, "reason", "", "Evidence source, e.g. provider ticket or dashboard record (required)")
	return cmd
}

func runIntentsResolve(ctx context.Context, cfg *billing.Config, merchantSlug string, id uuid.UUID, resolution intents.Resolution) error {
	if cfg == nil {
		return fmt.Errorf("config not loaded")
	}
	if strings.TrimSpace(resolution.Actor) == "" || resolution.Actor == "unknown" {
		return fmt.Errorf("--actor is required")
	}
	pool, vault, err := cliDeps(ctx)
	if err != nil {
		return err
	}
	application, err := app.BootstrapWithOptions(ctx, cfg, &app.BootstrapOptions{Logger: slog.Default(), PGXPool: pool, Vault: vault})
	if err != nil {
		return fmt.Errorf("bootstrap application: %w", err)
	}
	defer func() { _ = application.Close(context.Background()) }()
	// A receipt is confirmed by reading the provider through the merchant's
	// store-armed credentials; without the merchants service every rail
	// reports "no armed provider read" and no resolution can be accepted.
	if err := application.Runtime.EnsureMerchantsService(ctx); err != nil {
		return fmt.Errorf("arm merchant credentials: %w", err)
	}
	mid, err := resolveCLIMerchant(ctx, application.Runtime.DB, merchantSlug)
	if err != nil {
		return err
	}
	ctx = merchant.WithID(ctx, mid)
	return application.Runtime.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		row, err := application.Runtime.IntentRunner().Resolve(ctx, id, resolution)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		out := map[string]any{"id": row.ID, "type": row.IntentType, "status": row.Status, "failure_reason": row.LastFailureReason}
		if len(row.ResultEvidence) > 0 {
			out["result_evidence"] = json.RawMessage(row.ResultEvidence)
		}
		return enc.Encode(out)
	})
}

func newIntentsLogCmd() *cobra.Command {
	var (
		provider string
		intent   string
		psp      string
		phase    string
		format   string
		merchant string
		limit    int
	)
	cmd := &cobra.Command{
		Use:   "intents-log",
		Short: "List the operations history: provider operation attempts, results and holds",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runIntentsMutationLog(c, provider, intent, psp, phase, format, merchant, limit)
		},
	}
	cmd.Flags().StringVar(&provider, "rail", "", "Rail filter (e.g. nmi, stripe)")
	cmd.Flags().StringVar(&intent, "intent", "", "Provider intent id filter")
	cmd.Flags().StringVar(&psp, "psp", "", "PSP id filter")
	cmd.Flags().StringVar(&phase, "phase", "", "Phase filter: attempting, succeeded, failed, unknown, parked, canceled")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table, json")
	cmd.Flags().StringVar(&merchant, "merchant", "", "Merchant public name or id:<uuid> (required)")
	cmd.Flags().IntVar(&limit, "limit", 500, "Maximum rows to list")
	return cmd
}

// activeStatuses is the live working set — the statuses the executor/verifier
// can still act on (mirrors the provider_intents_next_attempt_at_idx partial index). This
// is the default `openrails intents` view (#607): succeeded tombstones,
// terminal/superseded/expired rows are queryable via --status but stay out of
// the everyday "what's queued" picture.
var activeStatuses = []string{
	intents.StatusPending,
	intents.StatusInFlight,
	intents.StatusFailedRetryable,
	intents.StatusUnknownNeedsVerify,
}

// intentsStatusFilters maps CLI vocabulary onto ledger statuses.
var intentsStatusFilters = map[string]string{
	"pending":                        intents.StatusPending,
	"succeeded":                      intents.StatusSucceeded,
	"failed":                         intents.StatusFailedTerminal,
	"unknown":                        intents.StatusUnknownNeedsVerify,
	intents.StatusInFlight:           intents.StatusInFlight,
	intents.StatusFailedRetryable:    intents.StatusFailedRetryable,
	intents.StatusFailedTerminal:     intents.StatusFailedTerminal,
	intents.StatusUnknownNeedsVerify: intents.StatusUnknownNeedsVerify,
	intents.StatusSuperseded:         intents.StatusSuperseded,
	intents.StatusExpired:            intents.StatusExpired,
}

// executesUnder reports the weakest write posture that lets an intent attempt
// its provider write (the GateExecution matrix, for its acting origin: a
// person's approval makes a system intent theirs).
func executesUnder(row gen.BillingProviderIntent) string {
	if intents.ActingOrigin(row) == intents.OriginSystem {
		return "full"
	}
	return "limited"
}

func runIntentsList(cmd *cobra.Command, status, provider, intentType, format, merchantSlug string, limit int) error {
	// statusFilters is the set of status predicates to union over. A single nil
	// entry means "no status predicate" (--status=all). The default "active"
	// view unions the live working set; any concrete status is a single filter.
	var statusFilters []*string
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case "all":
		statusFilters = []*string{nil}
	case "active":
		for _, s := range activeStatuses {
			s := s
			statusFilters = append(statusFilters, &s)
		}
	default:
		mapped, ok := intentsStatusFilters[status]
		if !ok {
			return fmt.Errorf("invalid --status %q", status)
		}
		statusFilters = []*string{&mapped}
	}
	var providerFilter *string
	if p := strings.ToLower(strings.TrimSpace(provider)); p != "" {
		providerFilter = &p
	}
	var typeFilter *string
	if t := strings.ToLower(strings.TrimSpace(intentType)); t != "" {
		typeFilter = &t
	}
	if limit <= 0 {
		limit = 500
	}

	return withIntentsListDB(cmd, merchantSlug, func(ctx context.Context, database *db.DB) error {
		merchantID, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		q := database.Gen(ctx)
		// Union over statusFilters: one count+list per status predicate (the
		// generated query takes a single optional status), then merge, sort by
		// created_at DESC and cap at limit. For a single concrete status (or
		// --status=all) this is exactly one round trip.
		var total int64
		var rows []gen.BillingProviderIntent
		for _, statusFilter := range statusFilters {
			n, err := q.CountProviderIntents(ctx, gen.CountProviderIntentsParams{
				MerchantID: merchantID.UUID(),
				Status:     statusFilter, Rail: providerFilter, IntentType: typeFilter,
			})
			if err != nil {
				return fmt.Errorf("count provider intents: %w", err)
			}
			total += n
			part, err := q.ListProviderIntents(ctx, gen.ListProviderIntentsParams{
				MerchantID: merchantID.UUID(),
				Status:     statusFilter, Rail: providerFilter, IntentType: typeFilter,
				PageLimit: int64(limit), PageOffset: 0,
			})
			if err != nil {
				return fmt.Errorf("list provider intents: %w", err)
			}
			rows = append(rows, part...)
		}
		if len(statusFilters) > 1 {
			sort.SliceStable(rows, func(i, j int) bool {
				return rows[i].CreatedAt.After(rows[j].CreatedAt)
			})
			if len(rows) > limit {
				rows = rows[:limit]
			}
		}

		if format == "json" {
			items := make([]map[string]any, 0, len(rows))
			for _, row := range rows {
				item := map[string]any{
					"id":              row.ID,
					"type":            row.IntentType,
					"origin":          row.Origin,
					"executes_under":  executesUnder(row),
					"rail":            row.Rail,
					"subscription_id": row.SubscriptionID,
					"payment_id":      row.PaymentID,
					"status":          row.Status,
					"attempts":        row.Attempts,
					"next_attempt_at": row.NextAttemptAt,
					"failure_reason":  row.LastFailureReason,
					"origin_reason":   row.OriginReason,
					"expires_at":      row.ExpiresAt,
					"executed_at":     row.ExecutedAt,
					"created_at":      row.CreatedAt,
					"psp_id":          row.PspID,
				}
				if len(row.Payload) > 0 {
					item["payload"] = json.RawMessage(row.Payload)
				}
				if len(row.ResultEvidence) > 0 {
					item["result_evidence"] = json.RawMessage(row.ResultEvidence)
				}
				items = append(items, item)
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(map[string]any{"total": total, "intents": items})
		}

		fmt.Printf("Provider intents (status=%s): %d total, showing %d\n\n", status, total, len(rows))
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "CREATED\tTYPE\tORIGIN\tEXECUTES UNDER\tPROVIDER\tACCOUNT\tSTATUS\tATTEMPTS\tSUBSCRIPTION\tLAST FAILURE")
		byMode := map[string]int{}
		for _, row := range rows {
			sub := ""
			if row.SubscriptionID != nil {
				sub = row.SubscriptionID.String()
			}
			reason := ""
			if row.LastFailureReason != nil {
				reason = *row.LastFailureReason
			}
			// or#893/or#795: an intent is addressed to a PSP or to a custodian.
			account := intentAddress(row.PspID, row.CustodianID)
			if row.Status == intents.StatusPending {
				byMode[executesUnder(row)]++
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
				row.CreatedAt.Format("2006-01-02 15:04"),
				row.IntentType, row.Origin, executesUnder(row),
				row.Rail, account, row.Status, row.Attempts, sub, reason)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		if byMode["limited"] > 0 || byMode["full"] > 0 {
			fmt.Printf("\nPending drain forecast: %d execute under a limited (or full) write posture, %d require full; nothing executes under readonly.\n",
				byMode["limited"], byMode["full"])
		}
		return nil
	})
}

func runIntentsMutationLog(cmd *cobra.Command, provider, intentID, pspID, phase, format, merchantSlug string, limit int) error {
	var providerFilter *string
	if p := strings.ToLower(strings.TrimSpace(provider)); p != "" {
		providerFilter = &p
	}
	var intentFilter *uuid.UUID
	if raw := strings.TrimSpace(intentID); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return fmt.Errorf("invalid --intent %q: %w", raw, err)
		}
		intentFilter = &id
	}
	var accountFilter *uuid.UUID
	if raw := strings.TrimSpace(pspID); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return fmt.Errorf("invalid --psp %q: %w", raw, err)
		}
		accountFilter = &id
	}
	var phaseFilter *string
	if p := strings.ToLower(strings.TrimSpace(phase)); p != "" {
		if !slices.Contains(intents.OperationPhases(), intents.OperationPhase(p)) {
			return fmt.Errorf("invalid --phase %q", phase)
		}
		phaseFilter = &p
	}
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		format = "table"
	}
	if format != "table" && format != "json" {
		return fmt.Errorf("invalid --format %q", format)
	}
	if limit <= 0 {
		limit = 500
	}

	return withIntentsListDB(cmd, merchantSlug, func(ctx context.Context, database *db.DB) error {
		merchantID, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		total, err := database.Gen(ctx).CountOperationLog(ctx, gen.CountOperationLogParams{
			MerchantID:  merchantID.UUID(),
			Rail:        providerFilter,
			OperationID: intentFilter,
			PspID:       accountFilter,
			Action:      phaseFilter,
		})
		if err != nil {
			return fmt.Errorf("count operation log: %w", err)
		}
		rows, err := database.Gen(ctx).ListOperationLog(ctx, gen.ListOperationLogParams{
			MerchantID:  merchantID.UUID(),
			Rail:        providerFilter,
			OperationID: intentFilter,
			PspID:       accountFilter,
			Action:      phaseFilter,
			RowLimit:    int32(min(limit, math.MaxInt32)), // #nosec G115 -- bounded above
		})
		if err != nil {
			return fmt.Errorf("list operation log: %w", err)
		}
		operations := make([]history.Operation, len(rows))
		for i, row := range rows {
			if err := json.Unmarshal(row.Changes, &operations[i]); err != nil {
				return fmt.Errorf("operation log entry %s: %w", row.ID, err)
			}
		}

		if format == "json" {
			items := make([]map[string]any, 0, len(rows))
			for i, row := range rows {
				items = append(items, map[string]any{
					"id":              row.ID,
					"occurred_at":     row.OccurredAt,
					"actor":           row.Actor,
					"source":          row.Source,
					"rail":            row.Rail,
					"psp_id":          row.PspID,
					"custodian_id":    row.CustodianID,
					"subscription_id": row.SubscriptionID,
					"operation_id":    row.OperationID,
					"phase":           row.Action,
					"request_id":      row.RequestID,
					"operation":       operations[i],
				})
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(map[string]any{"total": total, "operations": items})
		}

		fmt.Printf("Provider operations: %d entries, showing %d\n\n", total, len(rows))
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "OCCURRED\tPROVIDER\tACCOUNT\tINTENT\tTYPE\tATTEMPT\tPHASE\tACTOR\tREASON")
		for i, row := range rows {
			// An intent is addressed to a PSP or to a custodian.
			account := intentAddress(row.PspID, row.CustodianID)
			intent := ""
			if row.OperationID != nil {
				intent = row.OperationID.String()
			}
			op := operations[i]
			reason := op.Reason
			if reason == "" {
				reason = op.ReasonCode
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
				row.OccurredAt.Format("2006-01-02 15:04"),
				row.Rail, account, intent, op.Kind, op.Attempt, row.Action, row.Actor, reason)
		}
		return w.Flush()
	})
}

func withIntentsListDB(cmd *cobra.Command, merchantSlug string, fn func(ctx context.Context, database *db.DB) error) error {
	database, err := openCLIDB(cmd.Context())
	if err != nil {
		return err
	}
	defer func() {
		_ = database.Close()
	}()

	tid, err := resolveCLIMerchant(cmd.Context(), database, merchantSlug)
	if err != nil {
		return err
	}
	ctx := merchant.WithID(cmd.Context(), tid)
	return database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return fn(ctx, database)
	})
}

// intentAddress renders whichever account an intent or mutation log names.
func intentAddress(psp, custodian *uuid.UUID) string {
	if psp != nil {
		return psp.String()
	}
	if custodian != nil {
		return "custodian:" + custodian.String()
	}
	return ""
}
