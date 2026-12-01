package hosttools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	delivery "github.com/open-rails/user-intelligence/delivery/postgres"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
)

// ResendMessagesOptions selects one merchant's messages to send again.
type ResendMessagesOptions struct {
	Config     *billing.Config
	PGXPool    *pgxpool.Pool
	MerchantID billing.MerchantID
	Statuses   []string
	Since      time.Time
	Until      time.Time
	Apply      bool
	Out        io.Writer
}

// ResendMessages requeues the selected messages with a new send job each,
// in one transaction; without Apply it rolls that transaction back.
func ResendMessages(ctx context.Context, logger *slog.Logger, opts ResendMessagesOptions) error {
	for _, status := range opts.Statuses {
		switch status {
		case "failed", "queued", "sending":
		default:
			return fmt.Errorf("messages resend: status %q cannot be resent; use failed, queued or sending", status)
		}
	}
	if !opts.Since.Before(opts.Until) {
		return fmt.Errorf("messages resend: --since must be before --until")
	}
	database, err := openEmbeddedDB(logger, opts.Config, opts.PGXPool)
	if err != nil {
		return err
	}
	defer database.Close()
	if err := database.RequireMerchantID(ctx, opts.MerchantID); err != nil {
		return err
	}
	if err := bindRiverProducer(ctx, opts.Config, database); err != nil {
		return err
	}
	ctx = merchant.WithID(ctx, opts.MerchantID)
	now := time.Now().UTC()
	dryRun := errors.New("messages resend dry run")
	var receipts []delivery.Receipt
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		var err error
		receipts, err = db.MessageReceipts(q).Requeue(ctx, q.DBTX(), delivery.Requeue{
			ScopeID: opts.MerchantID.UUID(), Statuses: opts.Statuses, From: opts.Since, Until: opts.Until,
			IdleBefore: now.Add(-time.Hour), Now: now,
		})
		if err != nil {
			return err
		}
		for _, receipt := range receipts {
			if _, err := db.InsertRiverJobWith(ctx, q, billingfact.SendArgs{
				MerchantID: opts.MerchantID.UUID(), MessageID: receipt.ID, Resend: now,
			}, nil); err != nil {
				return err
			}
		}
		if !opts.Apply {
			return dryRun
		}
		return nil
	})
	if err != nil && !errors.Is(err, dryRun) {
		return err
	}
	if opts.Apply {
		fmt.Fprintf(opts.Out, "requeued %d message(s)\n", len(receipts))
	} else {
		fmt.Fprintf(opts.Out, "DRY RUN: nothing has been changed.\nwould requeue %d message(s)\n", len(receipts))
	}
	for _, receipt := range receipts {
		fmt.Fprintf(opts.Out, "%s event=%s last_error_code=%s\n",
			billing.CustomerMessageID(receipt.ID), receipt.Category, models.DerefStr(receipt.LastErrorCode))
	}
	return nil
}
