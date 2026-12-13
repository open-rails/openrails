package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// PGLocalWriter applies enforce writes via the sqlc layer on a merchant-pinned
// connection.
type PGLocalWriter struct {
	DB  *db.DB
	Now func() time.Time
}

func (w *PGLocalWriter) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now().UTC() //openrails:clock default when no clock is supplied
}

func (w *PGLocalWriter) BackfillPayment(ctx context.Context, a BackfillPaymentAction) (bool, error) {
	if strings.TrimSpace(a.Currency) == "" {
		return false, fmt.Errorf("payment currency required")
	}
	var changed bool
	err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := w.DB.NewWithPgxTx(tx)
		if a.SubscriptionID == nil {
			return errors.New("unattributed charge requires its accepted purchase invoice; price alone is not a bill")
		}
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, *a.SubscriptionID)
		if err != nil {
			return err
		}
		if sub.CustomerID != a.CustomerID || a.PspID == nil || sub.PspID != *a.PspID || string(sub.Rail) != a.Rail {
			return observed.ErrConflict
		}
		txn := RemoteTransaction{TransactionID: a.TransactionID, SubscriptionID: sub.RailSubscriptionID, Type: TransactionTypeSale, Success: true,
			AmountCents: a.AmountCents, Currency: a.Currency, OccurredAt: a.PurchasedAt, ProviderBill: a.ProviderBill, NextBillingAt: a.NextBillingAt, PaymentMetadata: a.Metadata}
		if a.AmountMicros != nil {
			return errors.New("historical amount-only import requires explicit accepted bill evidence")
		}
		txns := []RemoteTransaction{txn}
		count, err := backfillSubscriptionPayments(ctx, d, sub, txns, w.now(), historyLookback)
		if err != nil {
			return err
		}
		// Its charge is the provider schedule's attempt too, as the
		// converge path records it.
		if err := recordScheduleAttempts(ctx, d.Gen(ctx), sub, txns); err != nil {
			return err
		}
		changed = count > 0
		endReason := ""
		if sub.EndReason != nil {
			endReason = string(*sub.EndReason)
		}
		if chargedAfterCancel(string(sub.Status), sub.CancelAtPeriodEnd, endReason, sub.StartedAt, sub.CanceledAt, sub.EndedAt, a.PurchasedAt, w.now()) {
			if err := RaiseRefundAfterCancel(ctx, d, sub, a.TransactionID, w.now()); err != nil {
				return err
			}
		}
		// The lifecycle convergence path applies the verified paid period.
		// Replaying a money fact never grants today's catalog/current period.
		return nil
	})
	return changed, err
}

func (w *PGLocalWriter) RecordRefund(ctx context.Context, a RecordRefundAction) (bool, error) {
	if a.RefundedPaymentID == nil || strings.TrimSpace(a.TransactionID) == "" {
		return false, errors.New("refund requires its original payment and provider reference")
	}
	amount, err := moneyutil.RailMinorToNative(a.Currency, moneyutil.Cents(a.AmountCents))
	if err != nil || amount <= 0 {
		return false, errors.New("refund requires a positive exact billed amount")
	}
	svc := payments.NewPaymentService(w.DB, clockwork.NewFakeClockAt(w.now()))
	original, err := svc.GetByID(ctx, *a.RefundedPaymentID)
	if err != nil {
		return false, err
	}
	originalRail := payments.RailOf(original)
	if original.InvoiceID == nil || original.CustomerID != a.CustomerID || string(originalRail) != a.Rail || !strings.EqualFold(original.Currency, a.Currency) || original.PspID == nil || a.PspID == nil || *original.PspID != *a.PspID {
		return false, observed.ErrConflict
	}
	if a.SubscriptionID != nil && (original.SubscriptionID == nil || *a.SubscriptionID != *original.SubscriptionID) {
		return false, observed.ErrConflict
	}
	// Reject actions prepared before ambiguous NMI refunds required review.
	if originalRail == models.RailNMI && a.TransactionID == original.TransactionID {
		return false, observed.ErrConflict
	}
	key := a.TransactionID
	if key == original.TransactionID {
		key = "refund:" + key
	}
	_, lookupErr := svc.GetByPSPTransactionID(db.WithPSPID(ctx, *original.PspID), originalRail, key)
	if lookupErr != nil && !db.IsNotFound(lookupErr) {
		return false, lookupErr
	}
	if originalRail == models.RailStripe {
		return w.recordStripeRefund(ctx, original, key, amount, a)
	}
	if originalRail == models.RailNMI {
		err = w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			scoped := payments.NewPaymentService(w.DB.NewWithPgxTx(tx), clockwork.NewFakeClockAt(w.now()))
			receipt, err := scoped.RecordObservedRefund(ctx, original.ID, key, amount, payments.ReversalRefund, a.PurchasedAt, a.Metadata)
			if err != nil {
				return err
			}
			// Include observations inserted after our snapshot. A date conflict
			// rolls back any accounting work and preserves the accepted receipt.
			if !receipt.OccurredAt.Equal(a.PurchasedAt.UTC().Truncate(time.Microsecond)) {
				return observed.ErrConflict
			}
			return nil
		})
	} else {
		_, err = svc.RecordObservedRefund(ctx, original.ID, key, amount, payments.ReversalRefund, a.PurchasedAt, a.Metadata)
	}
	return db.IsNotFound(lookupErr) && err == nil, err
}

// recordStripeRefund records a Stripe refund a read found, unless it is an
// RDR resolution's refund a prevented case of the charge took or takes now:
// that case's reversal returned the money already. It decides under the
// locks the case's and the refund's notices take.
func (w *PGLocalWriter) recordStripeRefund(ctx context.Context, original *gen.BillingPayment, ref string, amount int64, a RecordRefundAction) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	changed := false
	err = w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := w.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: original.CustomerID}); err != nil {
			return err
		}
		if _, err := q.LockPaymentSubscriptions(ctx, gen.LockPaymentSubscriptionsParams{MerchantID: mid.UUID(), PaymentID: original.ID}); err != nil {
			return err
		}
		if _, err := q.LockPaymentForRefund(ctx, gen.LockPaymentForRefundParams{MerchantID: mid.UUID(), PaymentID: original.ID}); err != nil {
			return err
		}
		scoped := payments.NewPaymentService(d, clockwork.NewFakeClockAt(w.now()))
		lookup := db.WithPSPID(ctx, *original.PspID)
		if _, err := scoped.GetByPSPTransactionID(lookup, payments.RailOf(original), ref); err == nil {
			// Recorded: a replay checks it states the same facts.
			_, err := scoped.RecordObservedRefund(ctx, original.ID, ref, amount, payments.ReversalRefund, a.PurchasedAt, a.Metadata)
			return err
		} else if !db.IsNotFound(err) {
			return err
		}
		if taken, err := q.DisputeRefundAbsorbed(ctx, gen.DisputeRefundAbsorbedParams{MerchantID: mid.UUID(), PaymentID: original.ID, RefundRef: ref}); err != nil || taken {
			return err
		}
		// An OpenRails refund still in flight may be this one: it is
		// recorded as its own, never absorbed.
		refunds, err := scoped.ListRefunds(ctx, original.ID)
		if err != nil {
			return err
		}
		pending := false
		for i := range refunds {
			r := &refunds[i]
			pending = pending || r.Amount < 0 && strings.EqualFold(strings.TrimSpace(payments.StatusOf(r)), payments.PaymentStatusPendingValue)
		}
		if !pending {
			prevention, err := q.GetAbsorbingPrevention(ctx, gen.GetAbsorbingPreventionParams{MerchantID: mid.UUID(), PaymentID: original.ID,
				Amount: amount, Currency: original.Currency, RefundedAt: a.PurchasedAt.Add(disputerules.RDRRefundLead)})
			switch {
			case err == nil:
				n, err := q.AbsorbDisputeRefund(ctx, gen.AbsorbDisputeRefundParams{MerchantID: mid.UUID(), ID: prevention.ID, RefundRef: ref})
				changed = n == 1
				return err
			case !errors.Is(err, pgx.ErrNoRows):
				return err
			}
		}
		if _, err := scoped.RecordObservedRefund(ctx, original.ID, ref, amount, payments.ReversalRefund, a.PurchasedAt, a.Metadata); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}

// AdoptPaymentMethod takes the provider's card onto the method through the
// card writer every source uses, so the change is a card version
// (provider_read) and a pull that reads the same card again writes nothing. A
// method that writer no longer changes (its status is final) keeps the
// in-place adoption. When a.FillMissingOnly is set, fields already present on
// the locked payment_methods row are preserved so a concurrent card update is
// never overwritten.
func (w *PGLocalWriter) AdoptPaymentMethod(ctx context.Context, a AdoptPaymentMethodAction) (bool, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	var changed bool
	err = w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txq := gen.New(tx)
		card := a.Card
		railMethodRef := strings.TrimSpace(a.RailMethodRef)
		if a.FillMissingOnly {
			m, err := txq.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{MerchantID: tid.UUID(), ID: a.PaymentMethodID})
			if err != nil {
				return err
			}
			if strings.TrimSpace(models.DerefStr(m.CardBrand)) != "" {
				card.Brand = ""
			}
			if strings.TrimSpace(models.DerefStr(m.CardLast4)) != "" {
				card.Last4 = ""
			}
			if m.CardExpMonth != nil || m.CardExpYear != nil {
				card.ExpMonth, card.ExpYear = 0, 0
			}
			if strings.TrimSpace(models.DerefStr(m.RailMethodRef)) != "" || m.Status != payments.CardStatusActive {
				railMethodRef = ""
			} else if railMethodRef != "" && m.PspID != nil && m.RailCustomerRef != nil {
				_, lookupErr := txq.GetPaymentMethodByPSPRefs(ctx, gen.GetPaymentMethodByPSPRefsParams{
					MerchantID:      tid.UUID(),
					PspID:           *m.PspID,
					RailCustomerRef: *m.RailCustomerRef,
					RailMethodRef:   railMethodRef,
				})
				switch {
				case errors.Is(lookupErr, pgx.ErrNoRows):
				case lookupErr != nil:
					return lookupErr
				default:
					// Another row already holds this (rail_customer_ref, rail_method_ref).
					railMethodRef = ""
				}
			}
			if strings.TrimSpace(card.Brand) == "" && strings.TrimSpace(card.Last4) == "" && card.ExpMonth == 0 && card.ExpYear == 0 && railMethodRef == "" {
				if models.NormalizeSyncStatus(m.SyncStatus) != models.SyncStatusVerified {
					if _, err := payments.MarkPaymentMethodVerified(ctx, txq, tid.UUID(), a.PaymentMethodID, w.now()); err != nil {
						return err
					}
				}
				return nil
			}
		} else {
			railMethodRef = ""
		}
		var life payments.CardLifecycle
		if railMethodRef != "" {
			sp, spErr := tx.Begin(ctx)
			if spErr != nil {
				return spErr
			}
			life, err = payments.ApplyCardLifecycle(ctx, gen.New(sp), payments.CardEvent{
				MerchantID: tid.UUID(), PaymentMethodID: a.PaymentMethodID,
				Source: payments.SourceProviderRead, Card: payments.Card{Card: card, RailMethodRef: railMethodRef}, At: w.now(),
			})
			if isInstrumentUniqueViolation(err) {
				_ = sp.Rollback(ctx)
				if strings.TrimSpace(card.Brand) == "" && strings.TrimSpace(card.Last4) == "" && card.ExpMonth == 0 && card.ExpYear == 0 {
					if _, err := payments.MarkPaymentMethodVerified(ctx, txq, tid.UUID(), a.PaymentMethodID, w.now()); err != nil {
						return err
					}
					return nil
				}
				life, err = payments.ApplyCardLifecycle(ctx, txq, payments.CardEvent{
					MerchantID: tid.UUID(), PaymentMethodID: a.PaymentMethodID,
					Source: payments.SourceProviderRead, Card: payments.Card{Card: card}, At: w.now(),
				})
			} else if err != nil {
				_ = sp.Rollback(ctx)
				return err
			} else if cErr := sp.Commit(ctx); cErr != nil {
				return cErr
			}
		} else {
			life, err = payments.ApplyCardLifecycle(ctx, txq, payments.CardEvent{
				MerchantID: tid.UUID(), PaymentMethodID: a.PaymentMethodID,
				Source: payments.SourceProviderRead, Card: payments.Card{Card: card}, At: w.now(),
			})
		}
		if err != nil {
			return err
		}
		if life.Method.Status == payments.CardStatusActive {
			changed = life.Change != ""
			if _, err := payments.MarkPaymentMethodVerified(ctx, txq, tid.UUID(), a.PaymentMethodID, w.now()); err != nil {
				return err
			}
			return nil
		}
		_, last4, month, year := card.Columns()
		n, err := txq.ReconcileAdoptPaymentMethod(ctx, gen.ReconcileAdoptPaymentMethodParams{
			CardLast4:    last4,
			CardExpMonth: month,
			CardExpYear:  year,
			ID:           a.PaymentMethodID,
			MerchantID:   tid.UUID(),
		})
		if err != nil {
			return err
		}
		changed = n > 0
		if _, err := payments.MarkPaymentMethodVerified(ctx, txq, tid.UUID(), a.PaymentMethodID, w.now()); err != nil {
			return err
		}
		return nil
	})
	return changed, err
}

func (w *PGLocalWriter) GrantAccess(ctx context.Context, a GrantAccessAction) (bool, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	granted := false
	now := w.now()
	err = w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		access := entitlements.NewAccess(gen.New(tx), tid.UUID(), func() time.Time { return now })
		granted, err = access.GrantSubscriptionWindow(ctx, a.CustomerID, a.SubscriptionID, a.ProductID, models.AccessSourceSubscription, a.StartsAt, a.EndsAt, nil)
		if err != nil {
			return err
		}
		return entitlements.NewEntitlementService(w.DB.NewWithPgxTx(tx)).RecomputeCustomerAccessAt(ctx, a.CustomerID, now)
	})
	return granted, err
}

// RespellSubscriptions rewrites the PSP's subscriptions that refs name by
// identity but spell otherwise to the provider's spelling.
func (w *PGLocalWriter) RespellSubscriptions(ctx context.Context, psp uuid.UUID, refs []string) (int64, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	q := w.DB.Gen(ctx)
	ids, err := q.ListPSPSubscriptionsToRespell(ctx, gen.ListPSPSubscriptionsToRespellParams{MerchantID: mid.UUID(), PspID: psp, Refs: refs})
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	rows, err := subscriptionlog.Write(ctx, q, mid.UUID(), ids, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.RespellPSPSubscriptions(ctx, gen.RespellPSPSubscriptionsParams{MerchantID: mid.UUID(), PspID: psp, Refs: refs, Ids: ids})
	})
	return int64(len(rows)), err
}

// MaterializeSubscription creates the local subscription for a resolved
// remote-only rail subscription. Idempotent: when a local subscription already
// carries the rail subscription id, the insert returns no row, the existing
// subscription is resolved (Created: false), and any requested payment backfill
// still runs idempotently. Its product is granted through the subscription-sourced
// path while the remote period still runs, in the insert's transaction: no reader
// sees the row without its access.
func (w *PGLocalWriter) MaterializeSubscription(ctx context.Context, a MaterializeSubscriptionAction) (MaterializeResult, error) {
	if TraitsFor(a.Provider).BlocksRemoteMaterialization || TraitsFor(Provider(a.Rail)).BlocksRemoteMaterialization {
		return MaterializeResult{}, errors.New("Solana materialization requires its accepted purchase and verified chain receipt")
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return MaterializeResult{}, err
	}
	if a.StartedAt.IsZero() {
		return MaterializeResult{}, errors.New("a subscription needs its start or the evidence that dates it: read it again")
	}
	now := w.now()
	startedAt := a.StartedAt.UTC()
	startStated := a.StartStated
	if startedAt.After(now) {
		startedAt = now.UTC()
		startStated = false
	}
	var res MaterializeResult
	err = w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		// Acquire the canonical per-customer lock before inserting or updating
		// billing.subscriptions / MRR history / product_access.
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
			MerchantID: tid.UUID(),
			ID:         a.CustomerID,
		}); err != nil {
			return err
		}
		// Provider-discovered subscriptions land their opening MRR via Restate
		// (imported=true) rather than a live Record level so later history reads
		// can replace provisional start dates and terms cleanly.
		rows, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), q, tid.UUID(), nil, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			var dunningState *string
			if a.Status == models.StatusPastDue {
				s := string(models.DunningStateRetrying)
				dunningState = &s
			}
			return q.ReconcileMaterializeSubscription(ctx, gen.ReconcileMaterializeSubscriptionParams{
				MerchantID:         tid.UUID(),
				Status:             string(a.Status),
				DunningState:       dunningState,
				Rail:               a.Rail,
				RailSubscriptionID: a.RailSubscriptionID,
				PeriodStartsAt:     a.PeriodStartsAt,
				PeriodEndsAt:       a.PeriodEndsAt,
				StartedAt:          startedAt,
				CustomerID:         a.CustomerID,
				PriceID:            a.PriceID,
				Rails:              localRailNames(a.Provider),
				PspID:              a.PspID,
				CollectionPolicy:   string(models.ProviderCollectionPolicy(a.Rail)),
				CardSubscription:   models.CardSubscription(models.Rail(a.Rail), models.ProviderCollectionPolicy(a.Rail)),
				Now:                now,
			})
		})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			existing, lerr := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
				MerchantID:         tid.UUID(),
				PspID:              a.PspID,
				Rail:               a.Rail,
				RailSubscriptionID: a.RailSubscriptionID,
			})
			if lerr != nil {
				if errors.Is(lerr, pgx.ErrNoRows) {
					return nil // price vanished (or row deleted concurrently)
				}
				return lerr
			}
			res = MaterializeResult{SubscriptionID: existing.ID, Created: false}
			return nil
		}
		res = MaterializeResult{SubscriptionID: rows[0].ID, Created: true}
		if err := mrrhistory.Restate(ctx, q, tid.UUID(), []uuid.UUID{res.SubscriptionID}, now); err != nil {
			return err
		}
		// Explicit access is independent of billing; a provider DEFAULT requires
		// this observed service period's verified end and never means
		// indefinite. A period of unknown start is held from now, its end the
		// provider's; an evidence start opens no window.
		var stated *time.Time
		if startStated {
			stated = &startedAt
		}
		start, accessEnd, ok := entitlements.SubscriptionWindow(stated, a.PeriodStartsAt, rows[0].CurrentPeriodEndsAt, rows[0].AccessDurationHoursSnapshot, rows[0].ProviderAccessDefaultSnapshot)
		if !ok || accessEnd != nil && !accessEnd.After(now) {
			return entitlements.NewEntitlementService(w.DB.NewWithPgxTx(tx)).RecomputeCustomerAccessAt(ctx, a.CustomerID, now)
		}
		res.AccessGranted, err = entitlements.NewAccess(q, tid.UUID(), func() time.Time { return now }).GrantSubscriptionWindow(ctx, a.CustomerID, res.SubscriptionID, rows[0].ProductID, models.AccessSourceSubscription, start, accessEnd, nil)
		if err != nil {
			return err
		}
		return entitlements.NewEntitlementService(w.DB.NewWithPgxTx(tx)).RecomputeCustomerAccessAt(ctx, a.CustomerID, now)
	})
	if err != nil {
		return MaterializeResult{}, err
	}
	if res.SubscriptionID == uuid.Nil {
		return res, nil
	}
	if a.Backfill != nil {
		b := *a.Backfill
		subID := res.SubscriptionID
		b.SubscriptionID = &subID
		backfilled, err := w.BackfillPayment(ctx, b)
		if err != nil {
			return res, err
		}
		res.PaymentBackfilled = backfilled
		if backfilled {
			if err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				q := gen.New(tx)
				if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
					MerchantID: tid.UUID(),
					ID:         a.CustomerID,
				}); err != nil {
					return err
				}
				return mrrhistory.Restate(ctx, q, tid.UUID(), []uuid.UUID{res.SubscriptionID}, now)
			}); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// isInstrumentUniqueViolation reports a PostgreSQL unique_violation (23505) on
// payment_methods_card_vault_instrument_key from a concurrent card creation.
func isInstrumentUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "payment_methods_card_vault_instrument_key"
}
