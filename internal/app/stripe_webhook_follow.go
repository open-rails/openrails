package app

import (
	"context"
	"errors"
	"reflect"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/booktag"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
	riverjobs "github.com/open-rails/openrails/internal/river"
)

// followStripeWebhooks queues the webhook endpoint pass of each Stripe PSP a
// configuration change declared or changed, so Stripe reaches it at once. A
// PSP this process loads for the first time is queued only when its endpoint
// was not settled at this boot's configuration, database and document
// (StripeWebhookDigest).
func (r *Runtime) followStripeWebhooks(mid billing.MerchantID, previous, current merchantdocs.Set) {
	if r.DB == nil {
		return
	}
	type document struct {
		account, environment string
		revision             int64
	}
	var changed []uuid.UUID
	loaded := map[uuid.UUID]document{}
	for key, doc := range current.PSPs {
		p := doc.Value
		if p.Rail != string(models.RailStripe) || p.Archived {
			continue
		}
		if _, rejected := current.Rejected[merchantdocs.PSPDoc(key)]; rejected {
			continue
		}
		id := merchants.PspID(p.Rail, p.Environment, p.AccountID)
		before, ok := previous.PSPs[key]
		switch {
		case !ok:
			loaded[id] = document{p.AccountID, p.Environment, doc.Revision}
		case !reflect.DeepEqual(before.Value, p):
			changed = append(changed, id)
		}
	}
	if len(changed)+len(loaded) == 0 {
		return
	}
	r.Go("stripe webhook registration", func(ctx context.Context) {
		ctx = merchant.WithID(ctx, mid)
		err := r.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if len(loaded) > 0 {
				q := r.DB.NewWithPgxTx(tx).Gen(ctx)
				database, err := booktag.Database(ctx, q)
				if err != nil {
					return err
				}
				settled, err := q.ListPSPWebhookDigests(ctx, gen.ListPSPWebhookDigestsParams{MerchantID: mid.UUID(), Rail: string(models.RailStripe)})
				if err != nil {
					return err
				}
				at := map[uuid.UUID]string{}
				for _, s := range settled {
					if s.WebhookDigest != nil {
						at[s.ID] = *s.WebhookDigest
					}
				}
				for id, doc := range loaded {
					if at[id] != striperail.WebhookDigest(r.Config, database, doc.account, doc.environment, doc.revision) {
						changed = append(changed, id)
					}
				}
			}
			return riverjobs.QueueStripeWebhooks(ctx, r.DB, tx, mid, changed)
		})
		if err != nil && !errors.Is(err, db.ErrNoRiverProducer) && ctx.Err() == nil {
			r.Log.WarnContext(ctx, "stripe webhook: cannot queue the endpoint pass; the daily pass registers it", logx.Err(err), "merchant_id", mid.String())
		}
	})
}
