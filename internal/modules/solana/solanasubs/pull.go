package solanasubs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
)

// PullType is the recurring on-chain pull: one durable operation per
// (subscription, due time).
const PullType = "solana_pull"

// PullMargin is how long after its due time a pull is due: the period end is
// the chain's clock, which may run behind ours.
const PullMargin = time.Minute

// PullKey addresses one pull episode: the subscription and when it falls due
// (its period end, or its dunning retry), which moves only when the period
// resolves.
func PullKey(subscriptionID uuid.UUID, due time.Time) string {
	return fmt.Sprintf("%s:%s:%d", PullType, subscriptionID, due.UTC().Unix())
}

// PullEpisode is the payload a pull episode is scheduled with; the
// operation names its subscription.
type PullEpisode struct {
	SubscriptionPDA string    `json:"subscription_pda"`
	NextPullAt      time.Time `json:"next_pull_at"`
}

// SchedulePull queues the subscription's due pull, in the caller's
// transaction (or its own): a solana_pull operation due PullMargin after its
// due time, with its wake. A canceled subscription has none; an episode whose
// operation already ended is left to it.
func SchedulePull(ctx context.Context, d *db.DB, subscriptionID uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		td := d.NewWithPgxTx(tx)
		q := td.Gen(ctx)
		episode, err := q.GetSolanaPullDue(ctx, gen.GetSolanaPullDueParams{MerchantID: mid.UUID(), ID: subscriptionID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		payload, err := json.Marshal(PullEpisode{SubscriptionPDA: episode.SubscriptionPda, NextPullAt: episode.DueAt.UTC()})
		if err != nil {
			return err
		}
		reason := "solana recurring pull"
		op, err := q.EnqueueProviderIntent(ctx, gen.EnqueueProviderIntentParams{
			MerchantID: mid.UUID(), Rail: "solana", IntentType: PullType, SubscriptionID: &episode.ID,
			Payload: payload, IdempotencyKey: PullKey(episode.ID, episode.DueAt), NextAttemptAt: episode.DueAt.Add(PullMargin).UTC(),
			Origin: "system", OriginReason: &reason, PspID: &episode.PspID,
		})
		if err != nil {
			return fmt.Errorf("schedule solana pull: %w", err)
		}
		if op.Status != "pending" {
			// A claimed or unresolved attempt has its wake; a final one is its
			// operator's.
			return nil
		}
		return jobargs.QueueProviderOperation(ctx, td, tx, op)
	})
}
