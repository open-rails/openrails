package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// KindCheckoutExpiry is the billing pass's checkout session expiry scan.
const KindCheckoutExpiry = "openrails.checkout_session_expiry"

// CheckoutExpiryWorker expires checkout sessions past their lifetime, invoice
// collections left waiting on their customer (a Stripe page on Stripe's word)
// and card saves left waiting for the bank's authentication.
type CheckoutExpiryWorker struct {
	DB        *db.DB
	Checkouts *checkout.Service
	Pages     *checkout.Collector
	Clock     clockwork.Clock
}

// checkoutExpiryBatch is how many merchants, sessions or collections one read
// takes. Each read is indexed on the expiry, so a pass costs what is due.
const checkoutExpiryBatch = 200

// DueBy reports a checkout session or a waiting collection past its expiry
// since before at.
func (w CheckoutExpiryWorker) DueBy(ctx context.Context, at time.Time) (bool, error) {
	due, err := invoices.ExpiryMerchants(ctx, w.DB, at, uuid.Nil, 1)
	if err != nil || len(due) > 0 {
		return len(due) > 0, err
	}
	credit, err := w.DB.GenDirectory().ListCheckoutCreditToReconcile(ctx, 1)
	return len(credit) > 0, err
}

// Pass pages through the merchants with something due and drains each, within
// the pass's budget; what the budget leaves stays due for the next pass.
func (w CheckoutExpiryWorker) Pass(ctx context.Context) error {
	if w.Checkouts == nil {
		return nil
	}
	now := workerNow(w.Clock)
	// One merchant's failure never stops the others; the job reports them all.
	failed := apperr.NewTally("merchants")
	reconcileErr := w.Checkouts.ReconcileOpenCredit(ctx, now, checkoutExpiryBatch)
	for after := uuid.Nil; ; {
		merchants, err := invoices.ExpiryMerchants(ctx, w.DB, now, after, checkoutExpiryBatch)
		if err != nil {
			return errors.Join(reconcileErr, failed.Err(), fmt.Errorf("checkout expiry: list merchants: %w", err))
		}
		for _, id := range merchants {
			if err := ctx.Err(); err != nil {
				return errors.Join(reconcileErr, failed.Err(), fmt.Errorf("checkout expiry: %w", err))
			}
			if err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(id), "checkout expiry sweep", func(ctx context.Context) error {
				if err := w.Checkouts.ExpireDue(ctx, now, checkoutExpiryBatch); err != nil {
					return err
				}
				for {
					n, err := w.DB.Gen(ctx).ExpireWaitingCollections(ctx, gen.ExpireWaitingCollectionsParams{MerchantID: id, Now: now, RowLimit: checkoutExpiryBatch})
					if err != nil {
						return err
					}
					if n < checkoutExpiryBatch {
						break
					}
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if w.Pages == nil {
					return nil
				}
				// One batch a pass: a page Stripe did not answer for is due again.
				return w.Pages.ExpireLapsedPages(ctx, now, checkoutExpiryBatch)
			}); err != nil {
				failed.Add(id.String(), fmt.Errorf("checkout expiry: %w", err))
			}
		}
		if len(merchants) < checkoutExpiryBatch {
			break
		}
		after = merchants[len(merchants)-1]
	}
	before := now.Add(-checkout.SetupAbandonAfter)
	for after := uuid.Nil; ; {
		stale, err := w.DB.GenDirectory().ListStaleSetupMerchants(ctx, gen.ListStaleSetupMerchantsParams{Before: before, Now: now, AfterMerchantID: after, MerchantLimit: checkoutExpiryBatch})
		if err != nil {
			return errors.Join(reconcileErr, failed.Err(), fmt.Errorf("card save expiry: list merchants: %w", err))
		}
		for _, id := range stale {
			if err := ctx.Err(); err != nil {
				return errors.Join(reconcileErr, failed.Err(), fmt.Errorf("card save expiry: %w", err))
			}
			if err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(id), "card save expiry", func(ctx context.Context) error {
				_, err := w.DB.Gen(ctx).AbandonStalePaymentMethodSetups(ctx, gen.AbandonStalePaymentMethodSetupsParams{MerchantID: id, Before: before, Now: now})
				return err
			}); err != nil {
				failed.Add(id.String(), fmt.Errorf("card save expiry: %w", err))
			}
		}
		if len(stale) < checkoutExpiryBatch {
			return errors.Join(reconcileErr, failed.Err())
		}
		after = stale[len(stale)-1]
	}
}
