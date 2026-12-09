package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	btcust "github.com/open-rails/openrails/internal/custodians/basistheory"
	hscust "github.com/open-rails/openrails/internal/custodians/hyperswitch"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

type retiredCredentialDispatcher struct {
	nmi *nmirail.MethodDeleteAdapter
	hs  *hscust.MethodDeleteAdapter
	bt  *btcust.MethodDeleteAdapter
}

func (d *retiredCredentialDispatcher) EraseRetiredCredential(ctx context.Context, rc gen.BillingRetiredCredential, billingEntryOnly bool) error {
	switch rc.Custodian {
	case models.CustodianNMI:
		if d.nmi == nil {
			return payments.ErrPaymentMethodCustodianUnsupported
		}
		return d.nmi.EraseRetiredCredential(ctx, rc, billingEntryOnly)
	case models.CustodianHyperSwitch:
		if d.hs == nil {
			return payments.ErrPaymentMethodCustodianUnsupported
		}
		return d.hs.EraseRetiredCredential(ctx, rc, billingEntryOnly)
	case models.CustodianBasisTheory, models.CustodianPlatform:
		if d.bt == nil {
			return payments.ErrPaymentMethodCustodianUnsupported
		}
		return d.bt.EraseRetiredCredential(ctx, rc, billingEntryOnly)
	default:
		return payments.ErrPaymentMethodCustodianUnsupported
	}
}

func (r *Runtime) retiredCredentialEraser(clock clockwork.Clock) payments.RetiredCredentialEraser {
	hs := hscust.NewMethodDeleteAdapter(r.DB, r.Config, clock)
	hs.ConfigFn = r.EffectiveConfig
	return &retiredCredentialDispatcher{
		nmi: nmirail.NewMethodDeleteAdapter(r.DB, r.NMIArmer(), clock),
		hs:  hs,
		bt:  btcust.NewMethodDeleteAdapter(r.DB, r.RailPaymentMethodService, clock),
	}
}

// CardRetentionWorker constructs the hourly dead-card vault retention worker
// wired against this runtime's unified Erase producer and custodian adapters.
func (r *Runtime) CardRetentionWorker(clock clockwork.Clock) *riverjobs.CardRetentionWorker {
	clock = timeutil.FirstClock(clock, r.Clock)
	runner := r.intentRunner(r.buildIntentRegistry(clock), clock)
	return &riverjobs.CardRetentionWorker{
		DB:         r.DB,
		Clock:      clock,
		Controls:   r.Posture(),
		Admissions: r.DestructiveAdmissions,
		Eraser:     &intents.PaymentMethodDeleteThrough{Runner: runner},
		Retired:    r.retiredCredentialEraser(clock),
		Log:        r.Log,
	}
}

// PlatformCredentialEraser returns a merchant-purge hook that erases only
// platform-held credentials (`custodian = 'platform'`) via the unified Erase
// producer (Inline: false, By: ErasureByPurge, Reason: ErasureReasonMerchantPurge)
// and deletes platform retired credentials, leaving merchant-owned vaults untouched.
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
			// Also erase any platform-held superseded handles in retired_credentials.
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
					if err := btAdapter.EraseRetiredCredential(ctx, rc, false); err != nil {
						return fmt.Errorf("retired credential %s: %w", rc.ID, err)
					}
					if _, err := q.MarkRetiredCredentialErased(ctx, gen.MarkRetiredCredentialErasedParams{
						MerchantID: id.UUID(),
						ID:         rc.ID,
						ErasedBy:   string(payments.ErasureByPurge),
						Now:        now,
					}); err != nil {
						return err
					}
					queued++
				}
				if len(rcs) < batchSize {
					break
				}
			}
			return nil
		})
		return queued, err
	}
}
