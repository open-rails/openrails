package ccbill

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

// HistoryTypes are the DataLink rows the history backfill reads: one request a
// day whichever are asked.
var HistoryTypes = []ccbillint.DataLinkTxnType{
	ccbillint.DataLinkTxnNew,
	ccbillint.DataLinkTxnRebill,
	ccbillint.DataLinkTxnCancellation,
	ccbillint.DataLinkTxnExpire,
	ccbillint.DataLinkTxnChargeback,
}

// ApplyHistory fills in what one day of DataLink's history states of the PSP's
// subscriptions whose source left a fact unknown: a signup its start and, by
// its terms, its price; a rebill, by its amount, its price; a chargeback dated
// within its last paid period, or a cancel dated before its expiry, its end's
// reason. The paid-through its rows date settles the access a book supplied.
func ApplyHistory(ctx context.Context, database *db.DB, merchantID, psp uuid.UUID, rows []ccbillint.DataLinkExportRow, now time.Time) error {
	byKey := map[string][]ccbillint.DataLinkExportRow{}
	var keys, signed []string
	for _, row := range rows {
		key := rails.SubscriptionKey(string(models.RailCCBill), row.SubscriptionID())
		if key == "" {
			continue
		}
		if _, seen := byKey[key]; !seen {
			keys = append(keys, key)
		}
		byKey[key] = append(byKey[key], row)
		if row.TransactionType == ccbillint.DataLinkTxnNew {
			signed = append(signed, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	subs, err := database.Gen(ctx).ListCCBillUnknownsByKey(ctx, gen.ListCCBillUnknownsByKeyParams{MerchantID: merchantID, PspID: psp, Keys: keys, Signed: signed})
	if err != nil {
		return err
	}
	var errs error
	for _, s := range subs {
		key := models.DerefStr(s.RailSubscriptionKey)
		err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return applyRows(ctx, database.NewWithPgxTx(tx), s.ID, byKey[key], now)
		})
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("recover %s from DataLink: %w", billing.SubscriptionID(s.ID), err))
		}
	}
	return errors.Join(errs, settleBookAccess(ctx, database, merchantID, psp, rows, now))
}

// settleBookAccess settles the access books supplied the PSP's subscriptions
// DataLink's rows date.
func settleBookAccess(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, rows []ccbillint.DataLinkExportRow, now time.Time) error {
	evidence := map[string]reconcile.PaidEvidence{}
	for _, row := range rows {
		key := rails.SubscriptionKey(string(models.RailCCBill), row.SubscriptionID())
		var at *time.Time
		switch row.TransactionType {
		case ccbillint.DataLinkTxnRebill:
			at = dayThrough(row.Timestamp())
		case ccbillint.DataLinkTxnCancellation, ccbillint.DataLinkTxnExpire:
			at = dayThrough(row.ExpireDate())
		}
		if key == "" || at == nil {
			continue
		}
		ev := evidence[key]
		if row.TransactionType == ccbillint.DataLinkTxnRebill {
			ev.Charged = laterTime(ev.Charged, at)
		} else {
			ev.Stated = laterTime(ev.Stated, at)
		}
		evidence[key] = ev
	}
	if len(evidence) == 0 {
		return nil
	}
	keys := make([]string, 0, len(evidence))
	for key := range evidence {
		keys = append(keys, key)
	}
	held, err := d.Gen(ctx).ListCCBillBookAccessHolders(ctx, gen.ListCCBillBookAccessHoldersParams{MerchantID: merchantID, PspID: psp, Keys: keys})
	if err != nil || len(held) == 0 {
		return err
	}
	ids := make([]uuid.UUID, 0, len(held))
	byID := make(map[uuid.UUID]reconcile.PaidEvidence, len(held))
	for _, h := range held {
		ids = append(ids, h.ID)
		byID[h.ID] = evidence[models.DerefStr(h.RailSubscriptionKey)]
	}
	_, err = reconcile.SettleBookAccess(ctx, d, merchantID, psp, ids, byID, now)
	return err
}

// dayThrough is the last instant a CCBill date names (its day's end, so no
// paid time is cut short), or the instant it states; nil unparsed.
func dayThrough(s string) *time.Time {
	if day, err := ccbillint.ParseDate(s); err == nil {
		end := ccbillint.DayEnd(day)
		return &end
	}
	if at, err := ccbillint.ParseInstant(s); err == nil {
		return &at
	}
	return nil
}

func laterTime(a, b *time.Time) *time.Time {
	if a == nil || b != nil && b.After(*a) {
		return b
	}
	return a
}

// applyRows applies one subscription's rows, each to what it still does not
// know, read under its lock.
func applyRows(ctx context.Context, d *db.DB, id uuid.UUID, rows []ccbillint.DataLinkExportRow, now time.Time) error {
	repo := subscriptions.NewSubscriptionRepo(d)
	for _, row := range rows {
		sub, err := repo.GetByIDForUpdate(ctx, id)
		if err != nil {
			return err
		}
		switch row.TransactionType {
		case ccbillint.DataLinkTxnNew:
			at, err := ccbillint.ParseTime(row.Timestamp())
			if err != nil {
				continue
			}
			// A signup dates an unread subscription's start, an unknown start,
			// or a start the evidence put later.
			if reconcile.ShouldRecoverStart(sub, &at) {
				if _, err := reconcile.FillSubscriptionUnknowns(ctx, d, sub.ID, nil, &at, now, nil); err != nil {
					return err
				}
			}
			if sub.Status == models.StatusCanceled && sub.ProviderReadAt == nil {
				if err := d.Gen(ctx).MarkCCBillSignupRead(ctx, gen.MarkCCBillSignupReadParams{MerchantID: sub.MerchantID, ID: sub.ID, Now: now}); err != nil {
					return err
				}
			}
			signup, _ := row.Signup()
			if signup.RecurringAmount == "" || signup.RecurringDays <= 0 {
				continue
			}
			terms := reconcile.CCBillTerms{Source: reconcile.CCBillSignup, At: at, Amount: signup.RecurringAmount, Accounting: true, CycleDays: signup.RecurringDays}
			if _, err := reconcile.BindCCBillPrice(ctx, d, sub, terms, now); err != nil {
				return err
			}
		case ccbillint.DataLinkTxnRebill:
			at, err := ccbillint.ParseTime(row.Timestamp())
			if err != nil || row.Amount() == "" {
				continue
			}
			terms := reconcile.CCBillTerms{Source: reconcile.CCBillRebill, TransactionID: row.TransactionID(), At: at, Amount: row.Amount(), Accounting: true}
			if _, err := reconcile.BindCCBillPrice(ctx, d, sub, terms, now); err != nil {
				return err
			}
		case ccbillint.DataLinkTxnChargeback:
			// A chargeback ended it only when dated within its last paid
			// period: an earlier one's member renewed after it.
			at, err := ccbillint.ParseTime(row.Timestamp())
			if err != nil || !reconcile.EndedUnknown(sub) {
				continue
			}
			if within, err := reconcile.InLastPaidPeriod(ctx, d, sub, at); err != nil {
				return err
			} else if !within {
				continue
			}
			if err := reconcile.RecoverCCBillEndReason(ctx, d.Gen(ctx), sub.ID, models.CancelTypeChargeback, &at, "CCBill's DataLink lists a chargeback on "+at.Format(time.DateOnly), now); err != nil {
				return err
			}
		case ccbillint.DataLinkTxnCancellation, ccbillint.DataLinkTxnExpire:
			canceled, member := rowMemberCancel(row)
			if !reconcile.EndedUnknown(sub) || !member {
				continue
			}
			note := "CCBill's DataLink lists the member's cancel on " + canceled.Format(time.DateOnly)
			if err := reconcile.RecoverCCBillEndReason(ctx, d.Gen(ctx), sub.ID, models.CancelTypeUser, &canceled, note, now); err != nil {
				return err
			}
		}
	}
	return nil
}
