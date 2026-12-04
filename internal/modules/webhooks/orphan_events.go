package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

// KeepEvent keeps a provider event about an object OpenRails has no record
// of as an orphan of cause (blocks.ChargeUnknown, blocks.SubscriptionUnknown),
// racing its object: it applies again once the object is recorded
// (blocks.Charged, blocks.Landed), and a person is asked to find the object
// only if it has not appeared by its race's end (RaceWindow from now). The
// delivery is answered: nothing waits on the provider's redelivery. key names
// the event; a later event of one key (a dispute's next update) replaces it.
// body is what the event's handler reads of it, never a person's details. An
// object recorded meanwhile is a retryable error, so the redelivery applies
// the event.
func KeepEvent(ctx context.Context, database *db.DB, cause blocks.Cause, rail, eventType, key string, body any, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return blocks.Keep(ctx, gen.New(tx), mid.UUID(), blocks.Orphan{Cause: cause, Kind: blocks.OrphanEvent, Ref: key, Rail: rail,
			RaceEnds: now.Add(blocks.RaceWindow), Facts: map[string]any{"event_type": eventType, "event": body}})
	})
	if errors.Is(err, blocks.ErrCauseFixed) {
		return fmt.Errorf("%s %s: its object was recorded meanwhile; apply it again", rail, eventType)
	}
	if err != nil {
		return fmt.Errorf("keep %s %s for its object: %w", rail, eventType, err)
	}
	database.Log.InfoContext(ctx, "webhook names an object not recorded yet; kept until it is", "rail", rail, "event_type", eventType, "cause", cause)
	return nil
}

// Replay applies a kept provider event (blocks.OrphanEvent) named key again
// once its object is recorded, as its webhook would: verified and
// deduplicated when it arrived, it is neither again. The PSP is on ctx.
func (d *WebhookDispatcher) Replay(ctx context.Context, rail, eventType, key string, body json.RawMessage) error {
	replayer, ok := rails.As[rails.OrphanEventReplayer](d.Rails, models.Rail(rail))
	if !ok {
		return fmt.Errorf("replay %s %s: no such kept event", rail, eventType)
	}
	return replayer.ReplayOrphan(ctx, d, eventType, key, body)
}

// PickedFields is the fields of a provider's JSON object an event's handler
// reads: what a kept event stores of it.
func PickedFields(raw json.RawMessage, fields ...string) map[string]json.RawMessage {
	var all map[string]json.RawMessage
	_ = json.Unmarshal(raw, &all)
	out := make(map[string]json.RawMessage, len(fields))
	for _, f := range fields {
		if v, ok := all[f]; ok {
			out[f] = v
		}
	}
	return out
}

// PSPAccount is the account id of the PSP on ctx, as its webhooks route.
func (d *WebhookDispatcher) PSPAccount(ctx context.Context) (string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return "", err
	}
	row, err := d.DB.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: mid.UUID(), ID: psp})
	if err != nil {
		return "", fmt.Errorf("read the PSP's account: %w", err)
	}
	return row.AccountID, nil
}
