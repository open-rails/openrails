package webhooks

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/signals"
)

// Liveness records what verifying a webhook found about its source, the PSP
// or card vault the webhook plane pinned on ctx: each delivery is counted
// (signals.WebhookAccepted or WebhookRejected), and a verified one is the
// source's last webhook, which a PSP's freshness reads. It never fails a
// webhook.
type Liveness struct {
	DB      *db.DB
	Signals *signals.Counter
	Clock   clockwork.Clock
	Log     *slog.Logger

	// known are the sources this process saw a sync state row for.
	known sync.Map
}

// Accepted records a delivery that passed verification (CCBill: its
// address allowlist and payload gate).
func (l *Liveness) Accepted(ctx context.Context) {
	if l == nil {
		return
	}
	mid, err := merchant.Require(ctx)
	psp, custodian, subject := source(ctx)
	if err != nil || subject == "" {
		return
	}
	l.Signals.Count(ctx, signals.WebhookAccepted, subject, 1)
	err = l.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return gen.New(tx).RecordWebhookAccepted(ctx, gen.RecordWebhookAcceptedParams{
			MerchantID: mid.UUID(), PspID: psp, CustodianID: custodian, At: timeutil.FirstClock(l.Clock).Now(),
		})
	})
	if err != nil {
		l.Log.WarnContext(ctx, "webhook: recording its last webhook failed (processing unaffected)", logx.Err(err))
		return
	}
	l.known.Store(subject, true)
}

// Rejected counts a delivery that failed verification. A source's first
// refusal in a process also gives it a sync state row, if it has none, so a
// source whose deliveries only ever fail is measured silent; after that a
// refusal is only a counter, so a flood of forgeries costs no write each.
func (l *Liveness) Rejected(ctx context.Context) {
	if l == nil {
		return
	}
	mid, err := merchant.Require(ctx)
	psp, custodian, subject := source(ctx)
	if err != nil || subject == "" {
		return
	}
	l.Signals.Count(ctx, signals.WebhookRejected, subject, 1)
	if _, seen := l.known.LoadOrStore(subject, true); seen {
		return
	}
	err = l.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return gen.New(tx).EnsureWebhookSource(ctx, gen.EnsureWebhookSourceParams{MerchantID: mid.UUID(), PspID: psp, CustodianID: custodian})
	})
	if err != nil {
		l.known.Delete(subject)
		l.Log.WarnContext(ctx, "webhook: recording its source failed (processing unaffected)", logx.Err(err))
	}
}

// Unresolved counts a delivery to a rail naming no account OpenRails knows:
// the deployment's.
func (l *Liveness) Unresolved(ctx context.Context, rail string) {
	if l != nil && rail != "" {
		l.Signals.Count(ctx, signals.WebhookUnresolved, rail, 1)
	}
}

// source is the event source pinned on ctx: a PSP, else a custodian, with
// its signal subject.
func source(ctx context.Context) (psp, custodian *uuid.UUID, subject string) {
	if id := db.PSPIDFromContext(ctx); id != uuid.Nil {
		return &id, nil, signals.PSP(id)
	}
	if id := db.CustodianIDFromContext(ctx); id != uuid.Nil {
		return nil, &id, signals.Custodian(id)
	}
	return nil, nil, ""
}

// Drift counts n changes a read of the PSP applied as drift when no webhook
// was accepted since its previous pull. The merchant is ctx's.
func Drift(ctx context.Context, d *db.DB, counter *signals.Counter, psp uuid.UUID, n int) error {
	mid, err := merchant.Require(ctx)
	if err != nil || n <= 0 {
		return err
	}
	missed, err := d.Gen(ctx).PSPMissedWebhooks(ctx, gen.PSPMissedWebhooksParams{MerchantID: mid.UUID(), PspID: psp})
	if err != nil || !missed {
		return err
	}
	counter.Count(ctx, signals.WebhookDrift, signals.PSP(psp), int64(n))
	return nil
}

// StampPull moves the PSP's pull watermark after a completed refresh pass,
// so the next pass's Drift compares against it. The merchant is ctx's.
func StampPull(ctx context.Context, d *db.DB, psp uuid.UUID, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return gen.New(tx).StampWebhookPull(ctx, gen.StampWebhookPullParams{MerchantID: mid.UUID(), PspID: psp, At: at.UTC()})
	})
}
