package notificationinbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/user-intelligence/notify"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/notice"
)

// ErrReadOnly holds a publication while its merchant's writes are readonly: a
// readonly merchant tells its customers nothing new. Its job waits, and
// delivers once writes are back (blocks.Release wakes it). A withdrawal only
// removes stale content and is never held: the inbox ignores the held,
// older publication when it arrives.
var ErrReadOnly = errors.New("notice: the merchant's writes are readonly")

// Deliver applies one fact's change to its notice through the merchant's
// channel: its content published, or the notice withdrawn, at the fact's
// recorded_at in microseconds. A fact pruned, erased or changing no notice, a
// merchant without a channel and a customer it does not address deliver
// nothing; a readonly merchant's publication is held (ErrReadOnly). The inbox's refusal of
// the change itself cancels the job; any other failure is retried with
// River's backoff.
func Deliver(ctx context.Context, d *db.DB, channels *Channels, args notice.Args) error {
	mid := billing.MerchantID(args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	q := d.Gen(ctx)
	fact, err := q.GetNoticeFact(ctx, gen.GetNoticeFactParams{MerchantID: args.MerchantID, ID: args.EventID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var data billing.NotificationData
	if err := json.Unmarshal(fact.Data, &data); err != nil {
		return river.JobCancel(fmt.Errorf("notice of %s: %w", args.EventID, err))
	}
	change, ok := notice.Of(fact.EventType, data, args.EventID)
	if !ok {
		return nil
	}
	if !change.Withdrawn {
		c, err := controls.Load(ctx, q, args.MerchantID)
		if err != nil {
			return err
		}
		if c.Posture().ReadOnly() {
			return ErrReadOnly
		}
	}
	channel, err := channels.Channel(ctx, mid)
	if err != nil || channel == nil {
		return err
	}
	customer, err := uuid.Parse(fact.CustomerID)
	if err != nil {
		return river.JobCancel(fmt.Errorf("notice of %s: customer: %w", args.EventID, err))
	}
	row, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: args.MerchantID, ID: customer})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	issuer := ""
	if row.Issuer != nil {
		issuer = *row.Issuer
	}
	if !channel.Addresses(issuer) {
		return nil
	}
	sequence := fact.RecordedAt.UnixMicro()
	if change.Withdrawn {
		err = channel.Publisher.Withdraw(ctx, []notify.Withdrawal{{RecipientID: customer.String(), ID: change.Key, Sequence: sequence}})
	} else {
		data.NoticeKind = ""
		var raw []byte
		if raw, err = json.Marshal(data); err != nil {
			return err
		}
		err = channel.Publisher.Publish(ctx, []notify.Publication{{RecipientID: customer.String(), ID: change.Key, Sequence: sequence,
			Kind: change.Kind, Data: raw, CreatedAt: fact.OccurredAt, ActionRequested: billing.CustomerNotificationActionRequested(change.Kind)}})
	}
	if errors.Is(err, notify.ErrInvalid) || errors.Is(err, notify.ErrConflict) {
		return river.JobCancel(err)
	}
	return err
}
