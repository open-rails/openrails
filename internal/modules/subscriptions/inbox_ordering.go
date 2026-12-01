package subscriptions

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notificationinbox"
)

// ExportNotificationOrdering snapshots the merchant's notification ordering
// for a billing-archive move. It holds the merchant's ordering alone, so no
// publication or withdrawal of the merchant interleaves and no other merchant
// waits, and refuses while a restore awaits its own snapshot.
func ExportNotificationOrdering(ctx context.Context, d *db.DB, id billing.MerchantID) (billing.NotificationOrderingSnapshot, error) {
	out := billing.NotificationOrderingSnapshot{MerchantID: id}
	ctx = merchant.WithID(ctx, id)
	err := d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := notificationinbox.LockOrdering(ctx, tx, id.UUID()); err != nil {
			return err
		}
		if err := notificationinbox.RequireOrdering(ctx, tx, id.UUID()); err != nil {
			return err
		}
		var err error
		out.Ordering, err = notificationOrdering(ctx, tx, id)
		return err
	})
	return out, err
}

func notificationOrdering(ctx context.Context, tx pgx.Tx, id billing.MerchantID) ([]billing.NotificationOrdering, error) {
	rows, err := gen.New(tx).ListNotificationOrdering(ctx, id.UUID())
	if err != nil {
		return nil, err
	}
	out := make([]billing.NotificationOrdering, 0, len(rows))
	for _, r := range rows {
		out = append(out, billing.NotificationOrdering{CustomerID: billing.CustomerID(r.CustomerID), Key: r.IssueKey, Revision: r.Revision, Withdrawn: r.Withdrawn, SourceEvent: r.SourceEvent})
	}
	return out, nil
}

// RestoreNotificationOrdering merges an explicit source snapshot without ever
// decreasing a known revision. It is required after a financial archive restore
// before the same inbox can receive new messages from the relocated producer.
func RestoreNotificationOrdering(ctx context.Context, d *db.DB, id billing.MerchantID, snapshot billing.NotificationOrderingSnapshot) error {
	if snapshot.MerchantID != id {
		return errors.New("notification ordering snapshot belongs to another merchant")
	}
	ctx = merchant.WithID(ctx, id)
	return d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := notificationinbox.LockOrdering(ctx, tx, id.UUID()); err != nil {
			return err
		}
		for _, item := range snapshot.Ordering {
			if item.CustomerID.IsZero() || item.Key == "" || item.Revision < 1 {
				return errors.New("invalid notification ordering record")
			}
			_, err := gen.New(tx).RestoreNotificationIssue(ctx, gen.RestoreNotificationIssueParams{
				MerchantID: id.UUID(), CustomerID: item.CustomerID.UUID(), IssueKey: item.Key, Revision: item.Revision, Withdrawn: item.Withdrawn, SourceEvent: item.SourceEvent,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("notification ordering snapshot conflicts with newer source state for %s", item.Key)
			}
			if err != nil {
				return err
			}
		}
		return gen.New(tx).ClearInboxRestore(ctx, id.UUID())
	})
}
