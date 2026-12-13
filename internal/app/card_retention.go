package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	btcust "github.com/open-rails/openrails/internal/custodians/basistheory"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// CardRetentionWorker constructs the hourly dead-card vault retention worker
// wired against this runtime's unified Erase producer and durable
// retired-credential outbox producer.
func (r *Runtime) CardRetentionWorker(clock clockwork.Clock) *riverjobs.CardRetentionWorker {
	clock = timeutil.FirstClock(clock, r.Clock)
	runner := r.intentRunner(r.buildIntentRegistry(clock), clock)
	return &riverjobs.CardRetentionWorker{
		DB:         r.DB,
		Clock:      clock,
		Controls:   r.Posture(),
		Admissions: r.DestructiveAdmissions,
		Eraser:     &intents.PaymentMethodDeleteThrough{Runner: runner},
		Retired:    &intents.RetiredCredentialDeleteThrough{DB: r.DB, Clock: clock, By: payments.ErasureByRetention},
		Log:        r.Log,
	}
}

// PlatformCredentialEraser returns a merchant-purge hook that erases only
// platform-held credentials (`custodian = 'platform'`) via the unified Erase
// producer (Inline: false, By: ErasureByPurge, Reason: ErasureReasonMerchantPurge)
// and stages platform retired credentials through billing.actions, leaving
// merchant-owned vaults untouched.
func (r *Runtime) PlatformCredentialEraser() func(context.Context, billing.MerchantID) (int, error) {
	return func(ctx context.Context, id billing.MerchantID) (int, error) {
		if r == nil || r.DB == nil {
			return 0, errors.New("platform credential eraser: runtime database not wired")
		}
		clock := timeutil.FirstClock(r.Clock)
		methods := r.RailPaymentMethodService
		if methods == nil {
			methods = payments.NewRailPaymentMethodService(r.DB, clock)
		}
		btAdapter := btcust.NewMethodDeleteAdapter(r.DB, methods, clock)
		var eraser payments.PaymentMethodDeleteExecutor
		if r.RailPaymentMethodService != nil && r.RailPaymentMethodService.DeleteIntents != nil {
			eraser = r.RailPaymentMethodService.DeleteIntents
		} else {
			reg := intents.NewRegistry(intents.NewMethodDeleteHandler(btAdapter))
			eraser = &intents.PaymentMethodDeleteThrough{Runner: r.intentRunner(reg, clock)}
		}
		var queued int
		err := r.DB.RunInMerchantScope(ctx, id, "merchant purge platform credentials", func(ctx context.Context) error {
			q := r.DB.Gen(ctx)
			const batchSize = 200
			for {
				rows, err := q.ListMerchantUnerasedPlatformPaymentMethods(ctx, gen.ListMerchantUnerasedPlatformPaymentMethodsParams{
					MerchantID: id.UUID(),
					RowLimit:   batchSize,
				})
				if err != nil {
					return err
				}
				if len(rows) == 0 {
					break
				}
				loaded, err := models.PaymentMethodsFromGen(rows)
				if err != nil {
					return err
				}
				reqs := make([]payments.EraseRequest, 0, len(loaded))
				for _, pm := range loaded {
					reqs = append(reqs, payments.EraseRequest{
						PaymentMethod: pm,
						By:            payments.ErasureByPurge,
						Reason:        payments.ErasureReasonMerchantPurge,
						Inline:        false,
					})
				}
				results := eraser.Erase(ctx, reqs)
				var firstErr error
				progressed := 0
				for _, res := range results {
					if res.Err != nil {
						if firstErr == nil {
							firstErr = fmt.Errorf("payment method %s: %w", res.PaymentMethodID, res.Err)
						}
						continue
					}
					queued++
					progressed++
				}
				if firstErr != nil {
					return firstErr
				}
				if progressed == 0 || len(rows) < batchSize {
					break
				}
			}
			// Also stage any platform-held superseded handles in retired_credentials
			// through billing.actions (method_delete).
			now := clock.Now().UTC()
			for {
				rcs, err := q.ListMerchantUnerasedPlatformRetiredCredentials(ctx, gen.ListMerchantUnerasedPlatformRetiredCredentialsParams{
					MerchantID: id.UUID(),
					RowLimit:   batchSize,
				})
				if err != nil {
					return err
				}
				if len(rcs) == 0 {
					break
				}
				progressed := 0
				for _, rc := range rcs {
					live, err := q.CountLivePaymentMethodsUsingCustodianHandle(ctx, gen.CountLivePaymentMethodsUsingCustodianHandleParams{
						MerchantID:    rc.MerchantID,
						CardVaultID:   rc.CardVaultID,
						RailMethodRef: models.DerefStr(rc.RailMethodRef),
					})
					if err != nil {
						return err
					}
					if live > 0 {
						continue
					}
					_, staged, err := intents.StageRetiredCredentialDelete(ctx, r.DB, rc, false, payments.ErasureByPurge, now)
					if err != nil {
						return fmt.Errorf("retired credential %s: %w", rc.ID, err)
					}
					if staged {
						queued++
						progressed++
					}
				}
				if progressed == 0 || len(rcs) < batchSize {
					break
				}
			}
			return nil
		})
		return queued, err
	}
}
