package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

func newDisputesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "disputes", Short: "Resolve unmatched provider disputes"}
	var merchantSlug, dispute, payment, transaction, actor, reason string
	attach := &cobra.Command{
		Use: "attach", Short: "Book an unmatched NMI chargeback against the charge it disputes", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			disputeID, err := billing.ParseDisputeID(strings.TrimSpace(dispute))
			if err != nil {
				return fmt.Errorf("invalid --dispute: %w", err)
			}
			if c.Flags().Changed("payment") == c.Flags().Changed("transaction-id") {
				return fmt.Errorf("specify exactly one of --payment or --transaction-id")
			}
			var paymentID uuid.UUID
			transactionID := strings.TrimSpace(transaction)
			if c.Flags().Changed("payment") {
				id, err := billing.ParsePaymentID(strings.TrimSpace(payment))
				if err != nil {
					return fmt.Errorf("invalid --payment: %w", err)
				}
				paymentID = id.UUID()
			} else if transactionID == "" {
				return fmt.Errorf("--transaction-id must name the original NMI sale")
			}
			return runDisputesAttach(c.Context(), hostconfig.Engine(c.Context()), merchantSlug, disputeID.UUID(), paymentID, transactionID, actor, reason)
		},
	}
	attach.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	attach.Flags().StringVar(&dispute, "dispute", "", "Unmatched dispute id (dsp_..., required)")
	attach.Flags().StringVar(&payment, "payment", "", "Disputed charge ID (pay_...), exclusive with --transaction-id")
	attach.Flags().StringVar(&transaction, "transaction-id", "", "Verified original NMI sale transaction ID, exclusive with --payment")
	attach.Flags().StringVar(&actor, "actor", "", "Operator recorded with the resolution (required)")
	attach.Flags().StringVar(&reason, "reason", "", "Evidence identifying the charge (required)")
	cmd.AddCommand(attach)
	return cmd
}

func runDisputesAttach(ctx context.Context, cfg *billing.Config, merchantSlug string, disputeID, paymentID uuid.UUID, transactionID, actor, reason string) error {
	if cfg == nil {
		return fmt.Errorf("config not loaded")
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
	if err := application.Runtime.EnsureMerchantsService(ctx); err != nil {
		return fmt.Errorf("arm merchant credentials: %w", err)
	}
	rt := application.Runtime
	mid, err := resolveCLIMerchant(ctx, rt.DB, merchantSlug)
	if err != nil {
		return err
	}
	ctx = merchant.WithID(ctx, mid)
	return rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := rt.DB.Gen(ctx)
		if transactionID != "" {
			charge, err := findDisputedNMIPayment(ctx, q, mid, disputeID, transactionID)
			if err != nil {
				return err
			}
			paymentID = charge
		}
		if err := rt.WebhookDispatcher.AttachNMIChargeback(ctx, disputeID, paymentID, actor, reason); err != nil {
			return err
		}
		row, err := q.GetDispute(ctx, gen.GetDisputeParams{MerchantID: mid.UUID(), ID: disputeID})
		if err != nil {
			return err
		}
		out := map[string]any{"dispute": billing.DisputeID(disputeID), "payment": billing.PaymentID(paymentID), "reversal": nil}
		if row.ReversalPaymentID != nil {
			out["reversal"] = billing.PaymentID(*row.ReversalPaymentID)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	})
}

func findDisputedNMIPayment(ctx context.Context, q *gen.Queries, mid billing.MerchantID, disputeID uuid.UUID, transactionID string) (uuid.UUID, error) {
	dispute, err := q.GetDispute(ctx, gen.GetDisputeParams{MerchantID: mid.UUID(), ID: disputeID})
	if err != nil {
		return uuid.Nil, fmt.Errorf("load dispute: %w", err)
	}
	if dispute.Kind != string(billing.DisputeChargeback) || dispute.Rail != string(billing.RailNMI) {
		return uuid.Nil, fmt.Errorf("dispute must be an NMI chargeback")
	}
	charge, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{
		MerchantID: mid.UUID(), PspID: &dispute.PspID, Channel: string(models.ChannelRail), Rail: &dispute.Rail, TransactionID: transactionID,
	})
	if db.IsNotFound(err) {
		return uuid.Nil, fmt.Errorf("no NMI sale on the dispute's PSP matches the original transaction ID")
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("look up original NMI sale: %w", err)
	}
	return charge.ID, nil
}
