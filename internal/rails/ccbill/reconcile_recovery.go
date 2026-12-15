package ccbill

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/subscriptionderive"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// HistoryTypes are the DataLink rows the history backfill reads: one request a
// day whichever are asked.
var HistoryTypes = []ccbillint.DataLinkTxnType{
	ccbillint.DataLinkTxnNew,
	ccbillint.DataLinkTxnRebill,
	ccbillint.DataLinkTxnCancellation,
	ccbillint.DataLinkTxnExpire,
	ccbillint.DataLinkTxnRefund,
	ccbillint.DataLinkTxnChargeback,
}

// ApplyHistory fills in what one day of DataLink's history states of the PSP's
// subscriptions: unknowns (start, price, end reason), idempotent payment and
// reversal records (NEW, REBILL, REFUND, CHARGEBACK) in billing.payments,
// bounded current_period_ends_at from future mirrored provider schedules, and
// ended book periods.
func ApplyHistory(ctx context.Context, database *db.DB, merchantID, psp uuid.UUID, rows []ccbillint.DataLinkExportRow, now time.Time) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	byKey := map[string][]ccbillint.DataLinkExportRow{}
	refByKey := map[string]string{}
	var keys, signed []string
	for _, row := range rows {
		rawRef := strings.TrimSpace(row.SubscriptionID())
		key := rails.SubscriptionKey(string(models.RailCCBill), rawRef)
		if key == "" {
			continue
		}
		if _, seen := byKey[key]; !seen {
			keys = append(keys, key)
			refByKey[key] = rawRef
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
	restateSet := map[uuid.UUID]struct{}{}
	appliedSubs := map[uuid.UUID]struct{}{}
	for _, s := range subs {
		key := models.DerefStr(s.RailSubscriptionKey)
		err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return applyRows(ctx, database.NewWithPgxTx(tx), s.ID, byKey[key], now)
		})
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("recover %s from DataLink: %w", billing.SubscriptionID(s.ID), err))
		} else {
			appliedSubs[s.ID] = struct{}{}
			restateSet[s.ID] = struct{}{}
		}
	}

	lookup := gen.ListSubscriptionsByPSPSubIDsParams{
		MerchantID: merchantID,
		PspIds:     make([]uuid.UUID, 0, len(keys)),
		Rails:      make([]string, 0, len(keys)),
		Refs:       make([]string, 0, len(keys)),
	}
	for _, key := range keys {
		lookup.PspIds = append(lookup.PspIds, psp)
		lookup.Rails = append(lookup.Rails, string(models.RailCCBill))
		lookup.Refs = append(lookup.Refs, refByKey[key])
	}
	matched, err := database.Gen(ctx).ListSubscriptionsByPSPSubIDs(ctx, lookup)
	if err != nil {
		return errors.Join(errs, err)
	}
	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))
	seenSub := map[uuid.UUID]struct{}{}
	for _, m := range matched {
		subID := m.BillingSubscription.ID
		if _, dup := seenSub[subID]; dup {
			continue
		}
		seenSub[subID] = struct{}{}
		key := models.DerefStr(m.BillingSubscription.RailSubscriptionKey)
		if key == "" {
			key = rails.SubscriptionKey(string(models.RailCCBill), m.AskedRef)
		}
		subRows := byKey[key]
		if len(subRows) == 0 {
			continue
		}
		if _, already := appliedSubs[subID]; !already && hasChargebackRow(subRows) {
			if cerr := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return applyRows(ctx, database.NewWithPgxTx(tx), subID, subRows, now)
			}); cerr != nil {
				errs = errors.Join(errs, fmt.Errorf("recover chargeback for %s from DataLink: %w", billing.SubscriptionID(subID), cerr))
			} else {
				restateSet[subID] = struct{}{}
			}
		}
		paidChanged, latestPaidAt, perr := recordHistoryPayments(ctx, database, lc, subID, subRows, now)
		if perr != nil {
			errs = errors.Join(errs, fmt.Errorf("record DataLink payments for %s: %w", billing.SubscriptionID(subID), perr))
		}
		cbChanged, cberr := reconcilePendingDataLinkChargebacks(ctx, database, subID, now)
		if cberr != nil {
			errs = errors.Join(errs, fmt.Errorf("reconcile pending DataLink chargebacks for %s: %w", billing.SubscriptionID(subID), cberr))
		}
		bounded, berr := boundCCBillSchedulePeriod(ctx, database, lc, subID, key, latestPaidAt, now)
		if berr != nil {
			errs = errors.Join(errs, fmt.Errorf("bound CCBill schedule period for %s: %w", billing.SubscriptionID(subID), berr))
		}
		if paidChanged || cbChanged || bounded {
			restateSet[subID] = struct{}{}
		}
	}
	if len(restateSet) > 0 {
		ids := make([]uuid.UUID, 0, len(restateSet))
		for id := range restateSet {
			ids = append(ids, id)
		}
		slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		if rerr := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return mrrhistory.RebuildSubscriptionsMRR(ctx, database.NewWithPgxTx(tx).Gen(ctx), merchantID, ids, now)
		}); rerr != nil {
			errs = errors.Join(errs, fmt.Errorf("restate CCBill MRR history: %w", rerr))
		}
	}
	return errors.Join(errs, settleEndedBookPeriods(ctx, database, lc, merchantID, psp, rows, now))
}

// settleEndedBookPeriods settles the ended_at and projected access of ended
// CCBill subscriptions whose DataLink rows shorten their recorded end to a
// proven earlier paid-through.
func settleEndedBookPeriods(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, merchantID, psp uuid.UUID, rows []ccbillint.DataLinkExportRow, now time.Time) error {
	charged := map[string]*time.Time{}
	stated := map[string]*time.Time{}
	seen := map[string]struct{}{}
	for _, row := range rows {
		key := rails.SubscriptionKey(string(models.RailCCBill), row.SubscriptionID())
		if key == "" {
			continue
		}
		switch row.TransactionType {
		case ccbillint.DataLinkTxnRebill:
			if at := dayThrough(row.Timestamp()); at != nil {
				seen[key] = struct{}{}
				charged[key] = laterTime(charged[key], at)
			}
		case ccbillint.DataLinkTxnCancellation, ccbillint.DataLinkTxnExpire:
			if at := dayThrough(row.ExpireDate()); at != nil {
				seen[key] = struct{}{}
				stated[key] = laterTime(stated[key], at)
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	held, err := d.Gen(ctx).ListCCBillEndedBookSubs(ctx, gen.ListCCBillEndedBookSubsParams{MerchantID: merchantID, PspID: psp, Keys: keys})
	if err != nil || len(held) == 0 {
		return err
	}
	var errs error
	repo := subscriptions.NewSubscriptionRepo(d)
	for _, h := range held {
		key := models.DerefStr(h.RailSubscriptionKey)
		sub, gerr := repo.GetByID(ctx, h.ID)
		if gerr != nil {
			errs = errors.Join(errs, fmt.Errorf("settle %s's ended book period: %w", billing.SubscriptionID(h.ID), gerr))
			continue
		}
		statedEnd := stated[key]
		shouldShorten, serr := ccbillBookEndShouldShorten(ctx, d.Gen(ctx), sub, charged[key], statedEnd)
		if serr != nil {
			errs = errors.Join(errs, fmt.Errorf("settle %s's ended book period: %w", billing.SubscriptionID(h.ID), serr))
			continue
		}
		if !shouldShorten {
			continue
		}
		if statedEnd != nil && sub.RailSubscriptionID != "" {
			var endReasonPtr *string
			if sub.EndReason != nil && *sub.EndReason != "" {
				er := string(*sub.EndReason)
				endReasonPtr = &er
			}
			if oerr := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return subscriptionlog.RecordScheduleObservation(ctx, d.NewWithPgxTx(tx).Gen(ctx), subscriptionlog.ScheduleObservationParams{
					MerchantID:         merchantID,
					PspID:              psp,
					Rail:               string(models.RailCCBill),
					RailSubscriptionID: sub.RailSubscriptionID,
					Status:             "canceled",
					NextBillingAt:      statedEnd,
					CanceledAt:         sub.CanceledAt,
					EndReason:          endReasonPtr,
					ObservedAt:         now.UTC(),
					ObservationSource:  "history",
				})
			}); oerr != nil {
				errs = errors.Join(errs, fmt.Errorf("record stated expiry for %s: %w", billing.SubscriptionID(h.ID), oerr))
				continue
			}
		}
		res, rerr := lc.ReprojectAndSync(ctx, d, h.ID, now, subscriptions.ReprojectOptions{
			SuppressEndedNotice:    true,
			SuppressCanceledNotice: true,
		})
		if rerr != nil {
			errs = errors.Join(errs, fmt.Errorf("settle %s's ended book period: %w", billing.SubscriptionID(h.ID), rerr))
			continue
		}
		if sub.Status == models.StatusEnded && sub.EndReason != nil && *sub.EndReason == models.EndReasonUser &&
			res.After != nil && res.After.Status == models.StatusEnded &&
			(res.After.EndReason == nil || *res.After.EndReason == models.EndReasonUnknown) {
			if recErr := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return reconcile.RecoverCCBillEndReason(ctx, d.NewWithPgxTx(tx), sub.ID, models.EndReasonUser, sub.CanceledAt, "CCBill's DataLink lists the member's cancel", now)
			}); recErr != nil {
				errs = errors.Join(errs, fmt.Errorf("preserve member cancel reason for %s: %w", billing.SubscriptionID(h.ID), recErr))
			}
		}
	}
	return errs
}

func ccbillBookEndShouldShorten(ctx context.Context, q *gen.Queries, sub *models.Subscription, charged, stated *time.Time) (bool, error) {
	if sub == nil {
		return false, nil
	}
	var oldEnd time.Time
	scheduledCancel := false
	switch {
	case sub.Status == models.StatusEnded && sub.EndedAt != nil:
		oldEnd = sub.EndedAt.UTC()
	case sub.Status == models.StatusActive && sub.CancelAtPeriodEnd && sub.CurrentPeriodEndsAt != nil:
		oldEnd = sub.CurrentPeriodEndsAt.UTC()
		scheduledCancel = true
	default:
		return false, nil
	}

	var price *models.Price
	if sub.PriceID != uuid.Nil {
		row, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
		if err == nil {
			p, perr := models.PriceFromGen(row)
			if perr != nil {
				return false, perr
			}
			price = p
		} else if !db.IsNotFound(err) {
			return false, err
		}
	}

	var through *time.Time
	later := func(t *time.Time) {
		if t != nil && (through == nil || t.After(*through)) {
			at := t.UTC()
			through = &at
		}
	}

	bill, err := q.GetLatestPaidBill(ctx, gen.GetLatestPaidBillParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID})
	switch {
	case err == nil:
		later(&bill.PeriodEndsAt)
		later(ccbillChargePaysThrough(sub, price, bill.PeriodStartsAt))
	case !errors.Is(err, pgx.ErrNoRows):
		return false, err
	}
	pay, err := q.GetLatestChargeBySubscriptionID(ctx, gen.GetLatestChargeBySubscriptionIDParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: &sub.ID,
	})
	switch {
	case err == nil:
		later(ccbillChargePaysThrough(sub, price, pay.OccurredAt.UTC()))
	case !errors.Is(err, pgx.ErrNoRows):
		return false, err
	}
	if charged != nil {
		later(ccbillChargePaysThrough(sub, price, *charged))
	}
	later(stated)
	if through == nil {
		return false, nil
	}
	if !scheduledCancel {
		later(sub.CurrentPeriodEndsAt)
	}

	newEnd := through.UTC()
	discoveryEnded := sub.Status == models.StatusEnded && sub.EndReason != nil &&
		(*sub.EndReason == models.EndReasonProviderEnded || *sub.EndReason == models.EndReasonUnpaidCutoff) &&
		(sub.CanceledAt == nil || sub.CanceledAt.UTC().Equal(sub.EndedAt.UTC()))
	if discoveryEnded {
		if sub.StartedAt != nil && sub.StartedAt.UTC().After(newEnd) {
			newEnd = sub.StartedAt.UTC()
		}
	} else if sub.CanceledAt != nil && sub.CanceledAt.UTC().After(newEnd) {
		newEnd = sub.CanceledAt.UTC()
	}
	return newEnd.Before(oldEnd), nil
}

func ccbillChargePaysThrough(sub *models.Subscription, price *models.Price, start time.Time) *time.Time {
	var end *time.Time
	if price != nil {
		months, hours := price.ProviderBillingMonths(), price.ProviderBillingInterval()
		switch {
		case months != nil && *months > 0:
			at := calendarutil.AddMonths(start, *months).UTC()
			end = &at
		case hours != nil && *hours > 0:
			at := start.Add(time.Duration(*hours) * time.Hour).UTC()
			end = &at
		}
	}
	if end == nil && sub.ProviderTerms != nil {
		switch {
		case sub.ProviderTerms.Months > 0:
			at := calendarutil.AddMonths(start, sub.ProviderTerms.Months).UTC()
			end = &at
		case sub.ProviderTerms.Hours > 0:
			at := start.Add(time.Duration(sub.ProviderTerms.Hours) * time.Hour).UTC()
			end = &at
		}
	}
	if !sub.ProviderAccessDefaultSnapshot && sub.AccessDurationHoursSnapshot != nil {
		at := start.Add(time.Duration(*sub.AccessDurationHoursSnapshot) * time.Hour).UTC()
		if end == nil || at.After(*end) {
			end = &at
		}
	}
	return end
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
// know, read under its lock. Price-binding rows (NEW, REBILL) run before end
// reasons (CANCELLATION, EXPIRE, CHARGEBACK) so intra-batch order never hides
// cadence from chargeback recovery.
func applyRows(ctx context.Context, d *db.DB, id uuid.UUID, rows []ccbillint.DataLinkExportRow, now time.Time) error {
	ordered := slices.Clone(rows)
	slices.SortStableFunc(ordered, func(a, b ccbillint.DataLinkExportRow) int {
		return cmp.Compare(dataLinkRowPhase(a.TransactionType), dataLinkRowPhase(b.TransactionType))
	})
	repo := subscriptions.NewSubscriptionRepo(d)
	for _, row := range ordered {
		sub, err := repo.GetByIDForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if subacc := strings.TrimSpace(row.Subaccount()); subacc != "" && sub.CCBillSubacc() != subacc {
			_, _ = subscriptionlog.SetCCBillSubacc(ctx, d.Gen(ctx), gen.SetSubscriptionCCBillSubaccParams{
				MerchantID: sub.MerchantID,
				ID:         sub.ID,
				Subacc:     subacc,
				Now:        now,
			})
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
			if sub.Status == models.StatusEnded && sub.ProviderReadAt == nil {
				if err := subscriptionlog.MarkCCBillSignupRead(ctx, d.Gen(ctx), gen.MarkCCBillSignupReadParams{MerchantID: sub.MerchantID, ID: sub.ID, Now: now}); err != nil {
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
			terms := reconcile.CCBillTerms{Source: reconcile.CCBillRebill, TransactionID: row.TransactionID(), At: at, RenewedOn: at.UTC(), Amount: row.Amount(), Accounting: true}
			if terms.TransactionID != "" {
				if _, err := reconcile.ApplyCCBillRenewal(ctx, d, sub, terms, now); err != nil {
					return err
				}
			} else if _, err := reconcile.BindCCBillPrice(ctx, d, sub, terms, now); err != nil {
				return err
			}
		case ccbillint.DataLinkTxnChargeback:
			// A chargeback ended it when dated within its last paid period
			// (superseding unknown or member cancel). When cadence is not yet
			// known because backward history reached the chargeback before NEW
			// or REBILL, stash it for re-evaluation once PriceID/payments land.
			at, err := ccbillint.ParseTime(row.Timestamp())
			if err != nil || !reconcile.EndedChargebackRecoverable(sub) {
				continue
			}
			within, err := reconcile.InLastPaidPeriod(ctx, d, sub, at)
			if err != nil {
				return err
			}
			if !within {
				if sub.PriceID == uuid.Nil && sub.CurrentPeriodStartsAt == nil {
					if err := stashPendingDataLinkChargeback(ctx, d, sub, pendingDataLinkChargeback{
						At:       at.UTC(),
						Amount:   strings.TrimSpace(row.Amount()),
						Subacc:   strings.TrimSpace(row.Subaccount()),
						SubIDRef: strings.TrimSpace(row.SubscriptionID()),
					}, now); err != nil {
						return err
					}
				}
				continue
			}
			if err := reconcile.RecoverCCBillEndReason(ctx, d, sub.ID, models.EndReasonChargeback, &at, "CCBill's DataLink lists a chargeback on "+at.Format(time.DateOnly), now); err != nil {
				return err
			}
		case ccbillint.DataLinkTxnCancellation, ccbillint.DataLinkTxnExpire:
			canceled, member := rowMemberCancel(row)
			if !reconcile.EndedUnknown(sub) || !member {
				continue
			}
			note := "CCBill's DataLink lists the member's cancel on " + canceled.Format(time.DateOnly)
			if err := reconcile.RecoverCCBillEndReason(ctx, d, sub.ID, models.EndReasonUser, &canceled, note, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func dataLinkRowPhase(t ccbillint.DataLinkTxnType) int {
	switch t {
	case ccbillint.DataLinkTxnNew, ccbillint.DataLinkTxnRebill:
		return 0
	case ccbillint.DataLinkTxnCancellation, ccbillint.DataLinkTxnExpire:
		return 1
	case ccbillint.DataLinkTxnChargeback:
		return 2
	default:
		return 3
	}
}

func hasChargebackRow(rows []ccbillint.DataLinkExportRow) bool {
	for _, r := range rows {
		if r.TransactionType == ccbillint.DataLinkTxnChargeback {
			return true
		}
	}
	return false
}

const ccbillPendingChargebacksKey = "pending_datalink_chargebacks"

type pendingDataLinkChargeback struct {
	At       time.Time `json:"at"`
	Amount   string    `json:"amount,omitempty"`
	Subacc   string    `json:"subacc,omitempty"`
	SubIDRef string    `json:"sub_id_ref,omitempty"`
}

func readPendingDataLinkChargebacks(state map[string]any) []pendingDataLinkChargeback {
	if len(state) == 0 {
		return nil
	}
	raw, ok := state[ccbillPendingChargebacksKey]
	if !ok || raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []pendingDataLinkChargeback
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil
	}
	return out
}

func writePendingDataLinkChargebacks(ctx context.Context, d *db.DB, sub *models.Subscription, items []pendingDataLinkChargeback, now time.Time) error {
	state := map[string]any{}
	for k, v := range sub.RailState {
		state[k] = v
	}
	if len(items) == 0 {
		delete(state, ccbillPendingChargebacksKey)
	} else {
		state[ccbillPendingChargebacksKey] = items
	}
	var next []byte
	if len(state) > 0 {
		encoded, err := json.Marshal(state)
		if err != nil {
			return err
		}
		next = encoded
	}
	return subscriptionlog.SetRailState(ctx, d.Gen(ctx), gen.SetSubscriptionRailStateParams{
		MerchantID: sub.MerchantID,
		ID:         sub.ID,
		RailState:  next,
		Now:        now,
	})
}

func stashPendingDataLinkChargeback(ctx context.Context, d *db.DB, sub *models.Subscription, item pendingDataLinkChargeback, now time.Time) error {
	items := readPendingDataLinkChargebacks(sub.RailState)
	for _, existing := range items {
		if existing.At.Equal(item.At) && existing.Amount == item.Amount && existing.SubIDRef == item.SubIDRef {
			return nil
		}
	}
	items = append(items, item)
	return writePendingDataLinkChargebacks(ctx, d, sub, items, now)
}

// reconcilePendingDataLinkChargebacks re-evaluates DataLink chargebacks that
// arrived before cadence (PriceID/CurrentPeriodStartsAt) or their original
// charge payment was observed, upgrading end_reason to chargeback and
// recording the reversal payment once the missing facts arrive.
func reconcilePendingDataLinkChargebacks(ctx context.Context, database *db.DB, subID uuid.UUID, now time.Time) (bool, error) {
	sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
	if err != nil {
		return false, err
	}
	pending := readPendingDataLinkChargebacks(sub.RailState)
	if len(pending) == 0 {
		return false, nil
	}
	changed := false
	var remaining []pendingDataLinkChargeback
	for _, item := range pending {
		endPending := false
		if err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := database.NewWithPgxTx(tx)
			locked, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			if !reconcile.EndedChargebackRecoverable(locked) {
				return nil
			}
			if locked.PriceID == uuid.Nil && locked.CurrentPeriodStartsAt == nil {
				endPending = true
				return nil
			}
			within, err := reconcile.InLastPaidPeriod(ctx, txdb, locked, item.At)
			if err != nil {
				return err
			}
			if within {
				if err := reconcile.RecoverCCBillEndReason(ctx, txdb, locked.ID, models.EndReasonChargeback, &item.At, "CCBill's DataLink lists a chargeback on "+item.At.Format(time.DateOnly), now); err != nil {
					return err
				}
				changed = true
			}
			return nil
		}); err != nil {
			return changed, err
		}
		reversalPending := false
		if item.Amount != "" {
			cur, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
			if err != nil {
				return changed, err
			}
			_, allowed, err := ccbillAllowsUSDAccounting(ctx, database.Gen(ctx), cur)
			if err != nil {
				return changed, err
			}
			if allowed {
				subRef := item.SubIDRef
				if subRef == "" {
					subRef = cur.RailSubscriptionID
				}
				synth := ccbillint.DataLinkExportRow{
					TransactionType: ccbillint.DataLinkTxnChargeback,
					Fields:          []string{"CHARGEBACK", "", item.Subacc, subRef, item.At.UTC().Format("2006-01-02 15:04:05"), item.Amount},
				}
				created, recordedOrExists, rerr := recordCCBillHistoryReversalStatus(ctx, database, cur, synth, item.At, now, false)
				if rerr != nil {
					return changed, rerr
				}
				if created {
					changed = true
				}
				if !recordedOrExists {
					reversalPending = true
				}
			}
		}
		if endPending || reversalPending {
			remaining = append(remaining, item)
		}
	}
	if len(remaining) != len(pending) {
		if err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := database.NewWithPgxTx(tx)
			locked, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			return writePendingDataLinkChargebacks(ctx, txdb, locked, remaining, now)
		}); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

const ccbillDefaultHistoryCycle = 30 * 24 * time.Hour

type datedExportRow struct {
	row ccbillint.DataLinkExportRow
	at  time.Time
}

// recordHistoryPayments idempotently records CCBill DataLink NEW, REBILL,
// REFUND, and CHARGEBACK rows into billing.payments (and their observed
// invoices) for one subscription. Charges run before reversals so inline
// refunds/chargebacks find their settled charge, and USD accounting amounts
// are never recorded onto non-USD subscriptions.
func recordHistoryPayments(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, subID uuid.UUID, rows []ccbillint.DataLinkExportRow, now time.Time) (bool, *time.Time, error) {
	var charges, reversals []datedExportRow
	for _, row := range rows {
		switch row.TransactionType {
		case ccbillint.DataLinkTxnNew, ccbillint.DataLinkTxnRebill:
			at, err := ccbillint.ParseTime(row.Timestamp())
			if err != nil || at.IsZero() {
				continue
			}
			charges = append(charges, datedExportRow{row: row, at: at.UTC()})
		case ccbillint.DataLinkTxnRefund, ccbillint.DataLinkTxnChargeback:
			at, err := ccbillint.ParseTime(row.Timestamp())
			if err != nil || at.IsZero() {
				continue
			}
			reversals = append(reversals, datedExportRow{row: row, at: at.UTC()})
		}
	}
	if len(charges) == 0 && len(reversals) == 0 {
		return false, nil, nil
	}
	sortDatedRows := func(list []datedExportRow) {
		slices.SortStableFunc(list, func(a, b datedExportRow) int {
			if !a.at.Equal(b.at) {
				if a.at.Before(b.at) {
					return -1
				}
				return 1
			}
			if c := cmp.Compare(a.row.TransactionID(), b.row.TransactionID()); c != 0 {
				return c
			}
			return cmp.Compare(string(a.row.TransactionType), string(b.row.TransactionType))
		})
	}
	sortDatedRows(charges)
	sortDatedRows(reversals)

	sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
	if err != nil {
		return false, nil, err
	}
	price, allowed, err := ccbillAllowsUSDAccounting(ctx, database.Gen(ctx), sub)
	if err != nil || !allowed {
		return false, nil, err
	}

	changed := false
	var latestPaidAt *time.Time
	for _, item := range charges {
		switch item.row.TransactionType {
		case ccbillint.DataLinkTxnNew:
			created, err := recordCCBillHistorySignup(ctx, database, lc, subID, price, item.row, item.at, now)
			if err != nil {
				return changed, latestPaidAt, err
			}
			if created {
				changed = true
			}
			latestPaidAt = laterTime(latestPaidAt, &item.at)
		case ccbillint.DataLinkTxnRebill:
			created, err := recordCCBillHistoryRebill(ctx, database, lc, subID, price, item.row, item.at, now)
			if err != nil {
				return changed, latestPaidAt, err
			}
			if created {
				changed = true
			}
			latestPaidAt = laterTime(latestPaidAt, &item.at)
		}
	}
	for _, item := range reversals {
		created, err := recordCCBillHistoryReversal(ctx, database, sub, item.row, item.at, now)
		if err != nil {
			return changed, latestPaidAt, err
		}
		if created {
			changed = true
		}
	}
	return changed, latestPaidAt, nil
}

func ccbillAllowsUSDAccounting(ctx context.Context, q *gen.Queries, sub *models.Subscription) (*models.Price, bool, error) {
	if sub.PriceID != uuid.Nil {
		row, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
		if err != nil {
			return nil, false, err
		}
		price, err := models.PriceFromGen(row)
		if err != nil {
			return nil, false, err
		}
		return price, strings.EqualFold(price.Currency, ccbillint.DataLinkAccountingCurrency), nil
	}
	candidates, err := q.ListCCBillProductPrices(ctx, gen.ListCCBillProductPricesParams{
		MerchantID: sub.MerchantID,
		PspID:      sub.PspID,
		ProductID:  sub.ProductID,
	})
	if err != nil {
		return nil, false, err
	}
	for _, c := range candidates {
		if c.BillingPrice.Currency != nil && !strings.EqualFold(*c.BillingPrice.Currency, ccbillint.DataLinkAccountingCurrency) {
			return nil, false, nil
		}
	}
	return nil, true, nil
}

func parseDataLinkUSDAmount(raw string) (int64, moneyutil.Cents, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, 0, false
	}
	minor, err := moneyutil.DecimalToRailMinor(ccbillint.DataLinkAccountingCurrency, raw)
	if err != nil || minor <= 0 {
		return 0, 0, false
	}
	native, err := moneyutil.RailMinorToNative(ccbillint.DataLinkAccountingCurrency, minor)
	if err != nil || native <= 0 {
		return 0, 0, false
	}
	return native, minor, true
}

func ccbillHistoryPaymentMetadata(row ccbillint.DataLinkExportRow) (map[string]any, []byte, error) {
	m := map[string]any{
		"accounting_currency": ccbillint.DataLinkAccountingCurrency,
		"source":              "ccbill_datalink_history",
		"datalink_type":       string(row.TransactionType),
	}
	if subacc := strings.TrimSpace(row.Subaccount()); subacc != "" {
		m[ccbillint.SaleSubaccountKey] = subacc
	}
	raw, err := models.ToJSONB(m)
	return m, raw, err
}

func buildCCBillHistoryLine(ctx context.Context, q *gen.Queries, sub *models.Subscription, price *models.Price, amount int64) (observed.Line, error) {
	description := "Subscription"
	if product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: sub.ProductID}); err == nil && strings.TrimSpace(product.DisplayName) != "" {
		description = product.DisplayName
	} else if err != nil && !db.IsNotFound(err) {
		return observed.Line{}, err
	}
	seats := int64(1)
	if sub.Quantity != nil && *sub.Quantity > 0 {
		seats = int64(*sub.Quantity)
	}
	productID := sub.ProductID
	line := observed.Line{
		ProductID:   &productID,
		Description: description,
		Quantity:    sub.Quantity,
		UnitAmount:  amount / seats,
		Amount:      amount,
	}
	if price != nil {
		pid := price.ID
		line.PriceID = &pid
		if price.BillingIntervalHours != nil && *price.BillingIntervalHours > 0 {
			h := *price.BillingIntervalHours
			line.BillingIntervalHours = &h
		}
	}
	if sub.AccessDurationHoursSnapshot != nil {
		h := *sub.AccessDurationHoursSnapshot
		line.AccessDurationHours = &h
	} else if price == nil || sub.ProviderAccessDefaultSnapshot {
		line.ProviderAccessDefault = true
	}
	return line, nil
}

func recordCCBillHistorySignup(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, subID uuid.UUID, price *models.Price, row ccbillint.DataLinkExportRow, at, now time.Time) (bool, error) {
	signup, ok := row.Signup()
	if !ok {
		return false, nil
	}
	amount, _, ok := parseDataLinkUSDAmount(signup.InitialAmount)
	if !ok {
		return false, nil
	}
	subKey := rails.SubscriptionKey(string(models.RailCCBill), row.SubscriptionID())
	if subKey == "" {
		return false, nil
	}
	txnID := "datalink:new:" + subKey
	_, meta, err := ccbillHistoryPaymentMetadata(row)
	if err != nil {
		return false, err
	}
	created := false
	var paidInv *gen.BillingInvoice
	var paidBill *observed.Bill
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		cur, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
		if err != nil {
			return err
		}
		rail := string(models.RailCCBill)
		if existingPay, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{
			MerchantID: cur.MerchantID, PspID: &cur.PspID, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: txnID,
		}); err == nil {
			if existingPay.InvoiceID != nil {
				if inv, ierr := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: cur.MerchantID, ID: *existingPay.InvoiceID}); ierr == nil {
					paidInv = &inv
				} else if !db.IsNotFound(ierr) {
					return ierr
				}
			}
			return nil
		} else if !db.IsNotFound(err) {
			return err
		}
		// Never duplicate a NewSaleSuccess webhook initial payment already recorded on the same day.
		existing, err := q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{
			MerchantID:     cur.MerchantID,
			SubscriptionID: &cur.ID,
			RowLimit:       100,
		})
		if err != nil {
			return err
		}
		for i := range existing {
			p := &existing[i]
			if p.ReversalKind == nil && p.Amount > 0 && p.OccurredAt.UTC().Sub(at).Abs() <= 24*time.Hour {
				if p.InvoiceID != nil {
					if inv, ierr := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: cur.MerchantID, ID: *p.InvoiceID}); ierr == nil {
						paidInv = &inv
					} else if !db.IsNotFound(ierr) {
						return ierr
					}
				}
				return nil
			}
		}
		var periodEnd time.Time
		switch {
		case signup.InitialDays > 0:
			periodEnd = at.Add(time.Duration(signup.InitialDays) * 24 * time.Hour)
		case signup.RecurringDays > 0:
			periodEnd = at.Add(time.Duration(signup.RecurringDays) * 24 * time.Hour)
		case price != nil && price.BillingIntervalHours != nil && *price.BillingIntervalHours > 0:
			periodEnd = at.Add(time.Duration(*price.BillingIntervalHours) * time.Hour)
		default:
			periodEnd = at.Add(ccbillDefaultHistoryCycle)
		}
		line, err := buildCCBillHistoryLine(ctx, q, cur, price, amount)
		if err != nil {
			return err
		}
		bill := observed.Bill{
			PSPID:             cur.PspID,
			CustomerID:        cur.CustomerID,
			SubscriptionID:    &cur.ID,
			Owner:             string(cur.CollectionPolicy),
			Kind:              "initial",
			SourceKind:        observed.SourceHistory,
			SourceKey:         txnID,
			ProviderReference: cur.RailSubscriptionID,
			Currency:          ccbillint.DataLinkAccountingCurrency,
			Total:             amount,
			PeriodStart:       at,
			PeriodEnd:         periodEnd,
			DueAt:             at,
			Lines:             []observed.Line{line},
			Settled:           true,
			SettlementSource:  "cash",
			Payment: &gen.BillingPayment{
				CustomerID:     cur.CustomerID,
				SubscriptionID: &cur.ID,
				PspID:          &cur.PspID,
				Rail:           payments.RailPtr(models.RailCCBill),
				TransactionID:  txnID,
				Amount:         amount,
				Currency:       ccbillint.DataLinkAccountingCurrency,
				OccurredAt:     at,
				CreatedAt:      now,
				Metadata:       meta,
			},
		}
		res, err := observed.Record(ctx, txdb, bill, now)
		if err != nil {
			return err
		}
		created = res.PaymentCreated
		inv := res.Invoice
		paidInv = &inv
		paidBill = &bill
		return nil
	})
	if err != nil {
		return created, err
	}
	advanced, err := advanceCCBillPaidPeriod(ctx, database, lc, subID, paidInv, paidBill, now)
	return created || advanced, err
}

func recordCCBillHistoryRebill(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, subID uuid.UUID, price *models.Price, row ccbillint.DataLinkExportRow, at, now time.Time) (bool, error) {
	txnID := row.TransactionID()
	if txnID == "" {
		return false, nil
	}
	amount, _, ok := parseDataLinkUSDAmount(row.Amount())
	if !ok {
		return false, nil
	}
	_, meta, err := ccbillHistoryPaymentMetadata(row)
	if err != nil {
		return false, err
	}
	created := false
	var paidInv *gen.BillingInvoice
	var paidBill *observed.Bill
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		cur, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
		if err != nil {
			return err
		}
		rail := string(models.RailCCBill)
		if existingPay, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{
			MerchantID: cur.MerchantID, PspID: &cur.PspID, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: txnID,
		}); err == nil {
			if existingPay.InvoiceID != nil {
				if inv, ierr := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: cur.MerchantID, ID: *existingPay.InvoiceID}); ierr == nil {
					paidInv = &inv
					if aerr := recordCCBillRebillAttempt(ctx, q, cur, &inv, &existingPay, txnID, amount, at); aerr != nil {
						return aerr
					}
				} else if !db.IsNotFound(ierr) {
					return ierr
				}
			}
			return nil
		} else if !db.IsNotFound(err) {
			return err
		}
		if cur.PriceID != uuid.Nil && cur.ProviderTerms == nil {
			terms := reconcile.CCBillTerms{
				Source:        reconcile.CCBillRebill,
				TransactionID: txnID,
				At:            at,
				RenewedOn:     at.UTC(),
				Amount:        row.Amount(),
				Accounting:    true,
			}
			if accepted, aerr := reconcile.ApplyCCBillRenewal(ctx, txdb, cur, terms, now); aerr == nil && accepted {
				if cur, err = subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID); err != nil {
					return err
				}
			}
		}
		receipt := observed.ScheduleReceipt{
			TransactionID: txnID,
			Amount:        amount,
			Currency:      ccbillint.DataLinkAccountingCurrency,
			OccurredAt:    at,
			Approved:      true,
		}
		var bill observed.Bill
		resolved := false
		if hist, herr := observed.HistoricalBill(ctx, txdb, cur, receipt); herr == nil {
			if hist.Skip {
				return nil
			}
			if hist.Bill != nil {
				bill, resolved = *hist.Bill, true
			}
		}
		if !resolved {
			if sb, serr := observed.ScheduleBill(ctx, txdb, cur, receipt); serr == nil {
				bill, resolved = sb, true
			}
		}
		if !resolved {
			cadence := ccbillDefaultHistoryCycle
			if price != nil && price.BillingIntervalHours != nil && *price.BillingIntervalHours > 0 {
				cadence = time.Duration(*price.BillingIntervalHours) * time.Hour
			}
			line, lerr := buildCCBillHistoryLine(ctx, q, cur, price, amount)
			if lerr != nil {
				return lerr
			}
			sourceKind := observed.SourceHistory
			if cur.PriceID == uuid.Nil {
				sourceKind = observed.SourceUnpricedRenewal
			}
			bill = observed.Bill{
				PSPID:             cur.PspID,
				CustomerID:        cur.CustomerID,
				SubscriptionID:    &cur.ID,
				Owner:             string(cur.CollectionPolicy),
				Kind:              "renewal",
				SourceKind:        sourceKind,
				SourceKey:         txnID,
				ProviderReference: cur.RailSubscriptionID,
				Currency:          ccbillint.DataLinkAccountingCurrency,
				Total:             amount,
				PeriodStart:       at,
				PeriodEnd:         at.Add(cadence),
				DueAt:             at,
				Lines:             []observed.Line{line},
			}
		}
		bill.Settled, bill.SettlementSource = true, "cash"
		bill.Payment = &gen.BillingPayment{
			CustomerID:     cur.CustomerID,
			SubscriptionID: &cur.ID,
			PspID:          &cur.PspID,
			Rail:           payments.RailPtr(models.RailCCBill),
			TransactionID:  txnID,
			Amount:         amount,
			Currency:       ccbillint.DataLinkAccountingCurrency,
			OccurredAt:     at,
			CreatedAt:      now,
			Metadata:       meta,
		}
		res, err := observed.Record(ctx, txdb, bill, now)
		if err != nil {
			return err
		}
		created = res.PaymentCreated
		inv := res.Invoice
		paidInv = &inv
		paidBill = &bill
		if err := recordCCBillRebillAttempt(ctx, q, cur, &inv, res.Payment, txnID, amount, at); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return created, err
	}
	advanced, err := advanceCCBillPaidPeriod(ctx, database, lc, subID, paidInv, paidBill, now)
	return created || advanced, err
}

// recordCCBillRebillAttempt idempotently records the approved rebill attempt
// backing a settled CCBill DataLink renewal payment so payment_attempts stays
// consistent with billing.payments across history and daily refreshes.
func recordCCBillRebillAttempt(ctx context.Context, q *gen.Queries, sub *models.Subscription, inv *gen.BillingInvoice, pay *gen.BillingPayment, txnID string, amount int64, at time.Time) error {
	if sub == nil || inv == nil || inv.Status != "paid" {
		return nil
	}
	dueAt := at.UTC()
	if inv.PeriodStartsAt != nil && !inv.PeriodStartsAt.IsZero() {
		dueAt = inv.PeriodStartsAt.UTC()
	}
	charged, err := subscriptions.PaymentMethodOf(ctx, q, sub)
	if err != nil {
		return err
	}
	invID := inv.ID
	var payID *uuid.UUID
	if pay != nil && pay.ID != uuid.Nil {
		id := pay.ID
		payID = &id
	}
	return payments.RecordAttempt(ctx, q, payments.Attempt{
		MerchantID:       sub.MerchantID,
		CustomerID:       sub.CustomerID,
		PSPID:            sub.PspID,
		Rail:             string(models.RailCCBill),
		Kind:             payments.AttemptKindRebill,
		Owner:            payments.OwnerOf(sub.CollectionPolicy),
		ProviderSchedule: true,
		ObservedVia:      payments.ObservedFrom(ctx, "pull"),
		Approved:         true,
		TransactionID:    txnID,
		Amount:           amount,
		Currency:         ccbillint.DataLinkAccountingCurrency,
		At:               at.UTC(),
		Renewal:          &payments.RenewalAttempt{SubscriptionID: sub.ID, DueAt: dueAt},
		InvoiceID:        &invID,
		PaymentID:        payID,
		PaymentMethodID:  charged,
	})
}

// advanceCCBillPaidPeriod advances an active CCBill subscription's current
// billing period from an observed paid invoice covering a live period (> now).
func advanceCCBillPaidPeriod(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, subID uuid.UUID, inv *gen.BillingInvoice, _ *observed.Bill, now time.Time) (bool, error) {
	if lc == nil || inv == nil || inv.Status != "paid" || inv.PeriodStartsAt == nil || inv.PeriodEndsAt == nil {
		return false, nil
	}
	periodStart := inv.PeriodStartsAt.UTC()
	periodEnd := inv.PeriodEndsAt.UTC()
	if !periodEnd.After(periodStart) || !periodEnd.After(now) {
		return false, nil
	}
	sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
	if err != nil {
		return false, err
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd {
		return false, nil
	}
	if sub.CurrentPeriodEndsAt != nil && !periodEnd.After(*sub.CurrentPeriodEndsAt) {
		return false, nil
	}
	out, err := lc.ReprojectAndSync(ctx, database, sub.ID, now, subscriptions.ReprojectOptions{
		IgnorePSPStale: true,
	})
	if err != nil {
		return false, err
	}
	return out.Changed, nil
}

func recordCCBillHistoryReversal(ctx context.Context, database *db.DB, sub *models.Subscription, row ccbillint.DataLinkExportRow, at, now time.Time) (bool, error) {
	created, _, err := recordCCBillHistoryReversalStatus(ctx, database, sub, row, at, now, true)
	return created, err
}

func ccbillHistoryReversalID(kind, subscriptionKey string, at time.Time, minor moneyutil.Cents) string {
	return fmt.Sprintf("datalink:%s:%s:%s:%d", kind, subscriptionKey, at.UTC().Format("20060102150405"), minor)
}

func recordCCBillHistoryReversalStatus(ctx context.Context, database *db.DB, sub *models.Subscription, row ccbillint.DataLinkExportRow, at, now time.Time, stashMissing bool) (created bool, resolved bool, err error) {
	if row.TransactionType != ccbillint.DataLinkTxnChargeback {
		return applyCCBillHistoryReversal(ctx, database, sub, row, at, now, stashMissing)
	}
	// The notice and the read must see each other's booking before deciding
	// whether this export row has already been recorded.
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: sub.MerchantID, ID: sub.CustomerID}); err != nil {
			return err
		}
		locked, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		created, resolved, err = applyCCBillHistoryReversal(ctx, d, locked, row, at, now, stashMissing)
		return err
	})
	return created, resolved, err
}

func applyCCBillHistoryReversal(ctx context.Context, database *db.DB, sub *models.Subscription, row ccbillint.DataLinkExportRow, at, now time.Time, stashMissing bool) (bool, bool, error) {
	if account := sub.CCBillSubacc(); row.TransactionType == ccbillint.DataLinkTxnChargeback && account != "" && strings.TrimSpace(row.Subaccount()) != account {
		return false, false, fmt.Errorf("%w: CCBill DataLink chargeback belongs to another subaccount", payments.ErrMovementMismatch)
	}
	amount, minor, ok := parseDataLinkUSDAmount(row.Amount())
	if !ok {
		if row.TransactionType == ccbillint.DataLinkTxnChargeback {
			return false, false, fmt.Errorf("%w: invalid DataLink chargeback amount %q", payments.ErrMovementMismatch, row.Amount())
		}
		return false, true, nil
	}
	subKey := rails.SubscriptionKey(string(models.RailCCBill), row.SubscriptionID())
	if subKey == "" {
		return false, true, nil
	}
	reversalKind := payments.ReversalRefund
	var chargeback disputes.Case
	var provenOriginal *gen.BillingPayment
	if row.TransactionType == ccbillint.DataLinkTxnChargeback {
		reversalKind = payments.ReversalChargeback
		var err error
		chargeback, provenOriginal, err = ccbillHistoryCase(ctx, database.Gen(ctx), sub, row, amount)
		if err != nil {
			return false, false, err
		}
		if chargeback.ReversalPaymentID != nil {
			return false, true, nil
		}
	}
	reversalID := ccbillHistoryReversalID(reversalKind, subKey, at, minor)
	q := database.Gen(ctx)
	rail := string(models.RailCCBill)
	if reversal, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{
		MerchantID: sub.MerchantID, PspID: &sub.PspID, Channel: string(models.ChannelRail), Rail: &rail, TransactionID: reversalID,
	}); err == nil {
		if provenOriginal != nil {
			if models.DerefUUID(reversal.RefundedPaymentID) != provenOriginal.ID || reversal.Amount != -amount ||
				models.DerefStr(reversal.ReversalKind) != reversalKind || reversal.Currency != ccbillint.DataLinkAccountingCurrency {
				return false, false, fmt.Errorf("%w: CCBill export %s disagrees with its identified charge", payments.ErrMovementMismatch, reversalID)
			}
			return false, true, disputes.New(database, clockwork.NewFakeClockAt(now)).Link(ctx, database, chargeback, &reversal.ID, nil)
		}
		return false, true, nil
	} else if !db.IsNotFound(err) {
		return false, false, err
	}
	original := provenOriginal
	if original == nil && reversalKind == payments.ReversalChargeback {
		candidates, err := q.ListCCBillChargebackCandidates(ctx, gen.ListCCBillChargebackCandidatesParams{
			MerchantID: sub.MerchantID, PspID: sub.PspID, SubscriptionID: sub.ID, CustomerID: sub.CustomerID,
			Currency: ccbillint.DataLinkAccountingCurrency, DebitAmount: amount, ObservedAt: at,
		})
		if err != nil {
			return false, false, err
		}
		if len(candidates) == 1 {
			candidate := &candidates[0]
			reversals, err := q.ListReversalsForPayment(ctx, gen.ListReversalsForPaymentParams{MerchantID: sub.MerchantID, RefundedPaymentID: &candidate.ID})
			if err != nil {
				return false, false, err
			}
			if !slices.ContainsFunc(reversals, func(r gen.BillingPayment) bool {
				return models.DerefStr(r.ReversalKind) == payments.ReversalChargeback && payments.StatusOf(&r) == payments.PaymentStatusSucceededValue
			}) {
				original = candidate
			}
		}
	}
	if original == nil && reversalKind == payments.ReversalRefund {
		existing, err := q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: &sub.ID,
			RowLimit:       100,
		})
		if err != nil {
			return false, false, err
		}
		for i := range existing {
			p := &existing[i]
			if models.DerefStr(p.ReversalKind) == reversalKind && -p.Amount == amount && p.OccurredAt.UTC().Sub(at).Abs() <= 48*time.Hour {
				return false, true, nil
			}
		}
		var exactMatch, fallbackMatch *gen.BillingPayment
		for i := range existing {
			p := &existing[i]
			if !payments.IsCharge(p) || p.Amount <= 0 || models.DerefUUID(p.PspID) != sub.PspID ||
				p.Currency != ccbillint.DataLinkAccountingCurrency || p.OccurredAt.UTC().After(at.Add(24*time.Hour)) {
				continue
			}
			if p.Amount < amount {
				continue
			}
			if p.Amount == amount && (exactMatch == nil || p.OccurredAt.After(exactMatch.OccurredAt)) {
				exactMatch = p
			}
			if fallbackMatch == nil || p.OccurredAt.After(fallbackMatch.OccurredAt) {
				fallbackMatch = p
			}
		}
		original = exactMatch
		if original == nil {
			original = fallbackMatch
		}
	}
	if original == nil {
		// Original charge not yet observed (e.g. backward sweep reached
		// chargeback before its charge): stash so it replays once the charge lands.
		if stashMissing && row.TransactionType == ccbillint.DataLinkTxnChargeback {
			return false, false, stashPendingDataLinkChargeback(ctx, database, sub, pendingDataLinkChargeback{
				At:       at.UTC(),
				Amount:   strings.TrimSpace(row.Amount()),
				Subacc:   strings.TrimSpace(row.Subaccount()),
				SubIDRef: strings.TrimSpace(row.SubscriptionID()),
			}, now)
		}
		return false, false, nil
	}
	metaMap, _, err := ccbillHistoryPaymentMetadata(row)
	if err != nil {
		return false, false, err
	}
	if provenOriginal != nil {
		reversalID = "chargeback:" + ccbillint.TransactionID(chargeback.ProviderRef)
	}
	svc := payments.NewPaymentService(database, clockwork.NewFakeClockAt(now))
	ctx = db.WithPSPID(ctx, sub.PspID)
	var reversal *gen.BillingPayment
	if reversalKind == payments.ReversalChargeback {
		reversal, err = svc.RecordChargeback(ctx, original.ID, reversalID, amount, ccbillint.DataLinkAccountingCurrency, at, metaMap)
	} else {
		reversal, err = svc.RecordObservedRefund(ctx, original.ID, reversalID, amount, reversalKind, at, metaMap)
	}
	if errors.Is(err, payments.ErrRefundExceedsPayment) {
		return false, true, nil
	}
	if reversalKind == payments.ReversalChargeback && errors.Is(err, payments.ErrMovementMismatch) {
		metaMap["amount"] = amount
		metaMap["occurred_at"] = at.UTC()
		return false, false, incidents.RecordLedgerRepair(ctx, database, now, incidents.LedgerRepair{
			Provider: "ccbill", Operation: "chargeback_reversal", TransactionID: reversalID,
			IdempotencyKey: "ccbill:" + ccbillHistoryReversalID(reversalKind, subKey, at, minor),
			CustomerID:     billing.CustomerID(sub.CustomerID).String(), OriginalPaymentID: &original.ID, SubscriptionID: &sub.ID,
			Err: err, Metadata: metaMap,
		})
	}
	if err != nil {
		return false, false, err
	}
	if provenOriginal != nil {
		if err := disputes.New(database, clockwork.NewFakeClockAt(now)).Link(ctx, database, chargeback, &reversal.ID, nil); err != nil {
			return false, false, err
		}
	}
	return true, true, nil
}

// ccbillHistoryCase uses a notice that already identified the transaction.
// An anonymous export cannot create a provider case on its own.
func ccbillHistoryCase(ctx context.Context, q *gen.Queries, sub *models.Subscription, row ccbillint.DataLinkExportRow, amount int64) (disputes.Case, *gen.BillingPayment, error) {
	at, err := ccbillint.ParseInstant(row.Timestamp())
	if err != nil || row.Subaccount() == "" || row.Subaccount() != sub.CCBillSubacc() {
		return disputes.Case{}, nil, nil
	}
	cases, err := q.ListDisputes(ctx, gen.ListDisputesParams{
		MerchantID: sub.MerchantID, PspID: &sub.PspID, CustomerID: &sub.CustomerID,
		Kinds: []string{string(billing.DisputeChargeback)}, Since: &at, Until: new(at.Add(time.Microsecond)), RowLimit: 2,
	})
	if err != nil || len(cases) != 1 {
		return disputes.Case{}, nil, err
	}
	c := cases[0]
	if c.PaymentID == nil || c.Amount == nil || *c.Amount != amount || models.DerefStr(c.Currency) != ccbillint.DataLinkAccountingCurrency {
		return disputes.Case{}, nil, nil
	}
	original, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: sub.MerchantID, ID: *c.PaymentID})
	if err != nil {
		return disputes.Case{}, nil, err
	}
	if original.SubscriptionID == nil || *original.SubscriptionID != sub.ID || original.PspID == nil || *original.PspID != sub.PspID ||
		original.ReversalKind != nil || original.Amount <= 0 || original.Currency != ccbillint.DataLinkAccountingCurrency ||
		ccbillint.TransactionID(c.ProviderRef) != ccbillint.TransactionID(original.TransactionID) {
		return disputes.Case{}, nil, nil
	}
	return disputes.Case{BillingDispute: c}, &original, nil
}

// boundCCBillSchedulePeriod populates current_period_starts_at and
// current_period_ends_at on an active CCBill subscription whose mirrored
// provider_schedules row states a fresh future next_billing_at (> now) and
// whose local current_period_ends_at is still NULL. Stale pre-renewal probes
// observed before or at the latest paid renewal (or leaving a <48h span after
// a same-day renewal) are never applied.
func boundCCBillSchedulePeriod(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, subID uuid.UUID, key string, latestPaidAt *time.Time, now time.Time) (bool, error) {
	sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
	if err != nil {
		return false, err
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.CurrentPeriodEndsAt != nil {
		return false, nil
	}
	q := database.Gen(ctx)
	effectivePaidAt := latestPaidAt
	chargeKind := "charge"
	recentCharges, err := q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: &sub.ID,
		Kind:           &chargeKind,
		RowLimit:       5,
	})
	if err != nil {
		return false, err
	}
	for i := range recentCharges {
		p := &recentCharges[i]
		if p.ReversalKind != nil || p.Amount <= 0 {
			continue
		}
		paidAt := p.OccurredAt.UTC()
		effectivePaidAt = laterTime(effectivePaidAt, &paidAt)
		if p.InvoiceID != nil {
			if inv, ierr := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: sub.MerchantID, ID: *p.InvoiceID}); ierr == nil {
				if advanced, aerr := advanceCCBillPaidPeriod(ctx, database, lc, sub.ID, &inv, nil, now); aerr != nil {
					return false, aerr
				} else if advanced {
					return true, nil
				}
			} else if !db.IsNotFound(ierr) {
				return false, ierr
			}
		}
		break
	}
	ps, err := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID:         sub.MerchantID,
		PspID:              sub.PspID,
		Rail:               string(sub.Rail),
		RailSubscriptionID: sub.RailSubscriptionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if ps.Status != "active" || ps.NextBillingAt == nil || !ps.NextBillingAt.After(now) {
		return false, nil
	}
	if effectivePaidAt != nil && (ps.ObservedAt.IsZero() || !ps.ObservedAt.UTC().After(effectivePaidAt.UTC())) {
		return false, nil
	}
	to := ps.NextBillingAt.UTC()
	var from time.Time
	if effectivePaidAt != nil && effectivePaidAt.Before(to) && !effectivePaidAt.After(now) {
		from = effectivePaidAt.UTC()
	}
	if from.IsZero() && sub.PriceID != uuid.Nil {
		if row, perr := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID}); perr == nil {
			var cand time.Time
			switch {
			case row.BillingIntervalMonths != nil && *row.BillingIntervalMonths > 0:
				cand = calendarutil.AddMonths(to, -int(*row.BillingIntervalMonths)).UTC()
			case row.BillingIntervalHours != nil && *row.BillingIntervalHours > 0:
				cand = to.Add(-time.Duration(*row.BillingIntervalHours) * time.Hour)
			}
			if !cand.IsZero() {
				if sub.StartedAt != nil && sub.StartedAt.After(cand) && sub.StartedAt.Before(to) {
					cand = sub.StartedAt.UTC()
				}
				if cand.Before(to) && !cand.After(now) {
					from = cand
				}
			}
		}
	}
	if from.IsZero() {
		var cand time.Time
		switch {
		case ps.IntervalMonths != nil && *ps.IntervalMonths > 0:
			cand = calendarutil.AddMonths(to, -int(*ps.IntervalMonths)).UTC()
		case ps.IntervalDays != nil && *ps.IntervalDays > 0:
			cand = to.Add(-time.Duration(*ps.IntervalDays) * 24 * time.Hour)
		}
		if !cand.IsZero() {
			if sub.StartedAt != nil && sub.StartedAt.After(cand) && sub.StartedAt.Before(to) {
				cand = sub.StartedAt.UTC()
			}
			if cand.Before(to) && !cand.After(now) {
				from = cand
			}
		}
	}
	if from.IsZero() && ps.LastBilledAt != nil && ps.LastBilledAt.Before(to) && !ps.LastBilledAt.After(now) {
		from = ps.LastBilledAt.UTC()
	}
	if from.IsZero() && sub.StartedAt != nil && sub.StartedAt.Before(to) && !sub.StartedAt.After(now) && to.Sub(*sub.StartedAt) <= 366*24*time.Hour {
		from = sub.StartedAt.UTC()
	}
	if effectivePaidAt != nil && ((!from.IsZero() && to.Sub(from) < 48*time.Hour) || to.Sub(effectivePaidAt.UTC()) < 48*time.Hour) {
		return false, nil
	}
	readAt := ps.ObservedAt.UTC()
	if readAt.IsZero() {
		readAt = now.UTC()
	}
	out, err := lc.ReprojectAndSync(ctx, database, sub.ID, now, subscriptions.ReprojectOptions{
		ProviderRead:   &subscriptionderive.ProviderReadPayload{ReadAt: readAt},
		IgnorePSPStale: true,
	})
	if err != nil {
		return false, err
	}
	return out.Changed, nil
}

// ApplyActiveMembers hydrates local CCBill subscriptions from a single
// DataLink ACTIVEMEMBERS roster pull: mirrors billing.provider_schedules, fills
// missing/earlier started_at, bounds current_period_starts_at/ends_at without
// shortening fresher paid periods, stamps provider_read_at, clears matching
// psp_reads / marks import_records as read, and recomputes product_access and
// MRR history. Subscriptions absent from ACTIVEMEMBERS are never ended here.
func ApplyActiveMembers(ctx context.Context, database *db.DB, merchantID, psp uuid.UUID, records []ccbillint.CCBillRecord, now time.Time) error {
	now = now.UTC()
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))

	byKey := make(map[string]ccbillint.CCBillRecord, len(records))
	var keys []string
	for _, rec := range records {
		if !ccbillint.IsDataLinkActiveStatus(rec.Status) {
			continue
		}
		rawRef := strings.TrimSpace(rec.SubscriptionID)
		key := rails.SubscriptionKey(string(models.RailCCBill), rawRef)
		if key == "" {
			continue
		}
		if prev, seen := byKey[key]; !seen {
			keys = append(keys, key)
			byKey[key] = rec
		} else if preferActiveMemberRecord(rec, prev) {
			byKey[key] = rec
		}
	}
	if len(keys) == 0 {
		return nil
	}

	const lookupBatchSize = 1000
	var matched []gen.ListSubscriptionsByPSPSubIDsRow
	for start := 0; start < len(keys); start += lookupBatchSize {
		end := min(start+lookupBatchSize, len(keys))
		chunk := keys[start:end]
		lookup := gen.ListSubscriptionsByPSPSubIDsParams{
			MerchantID: merchantID,
			PspIds:     make([]uuid.UUID, 0, len(chunk)),
			Rails:      make([]string, 0, len(chunk)),
			Refs:       make([]string, 0, len(chunk)),
		}
		for _, key := range chunk {
			lookup.PspIds = append(lookup.PspIds, psp)
			lookup.Rails = append(lookup.Rails, string(models.RailCCBill))
			lookup.Refs = append(lookup.Refs, strings.TrimSpace(byKey[key].SubscriptionID))
		}
		rows, err := database.Gen(ctx).ListSubscriptionsByPSPSubIDs(ctx, lookup)
		if err != nil {
			return fmt.Errorf("lookup local CCBill subscriptions for ACTIVEMEMBERS: %w", err)
		}
		matched = append(matched, rows...)
	}
	if len(matched) == 0 {
		return nil
	}

	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))
	repo := subscriptions.NewSubscriptionRepo(database)
	seenSub := make(map[uuid.UUID]struct{}, len(matched))
	restateSet := map[uuid.UUID]struct{}{}
	var settledReadIDs []uuid.UUID
	var errs error

	for _, m := range matched {
		subID := m.BillingSubscription.ID
		if _, dup := seenSub[subID]; dup {
			continue
		}
		seenSub[subID] = struct{}{}

		key := models.DerefStr(m.BillingSubscription.RailSubscriptionKey)
		if key == "" {
			key = rails.SubscriptionKey(string(models.RailCCBill), m.AskedRef)
		}
		rec, ok := byKey[key]
		if !ok {
			continue
		}
		sub, err := repo.GetByID(ctx, subID)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("load %s for ACTIVEMEMBERS: %w", billing.SubscriptionID(subID), err))
			continue
		}
		if sub.CollectionPolicy == models.CollectionPolicyEngine {
			continue
		}

		rs := activeMemberRemoteSubscription(rec, now)
		if err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txq := database.NewWithPgxTx(tx).Gen(ctx)
			if err := reconcile.MirrorProviderSchedule(ctx, txq, merchantID, psp, reconcile.ProviderCCBill, rs, now, reconcile.ObservationSourceRoster, &now); err != nil {
				return err
			}
			if subacc := strings.TrimSpace(rec.Subaccount); subacc != "" && strings.Trim(subacc, "0123456789") == "" && sub.CCBillSubacc() != subacc {
				_, _ = subscriptionlog.SetCCBillSubacc(ctx, txq, gen.SetSubscriptionCCBillSubaccParams{
					MerchantID: merchantID,
					ID:         sub.ID,
					Subacc:     subacc,
					Now:        now,
				})
			}
			return nil
		}); err != nil {
			errs = errors.Join(errs, fmt.Errorf("mirror CCBill ACTIVEMEMBERS schedule for %s: %w", billing.SubscriptionID(subID), err))
			continue
		}

		startChanged := false
		if !rec.StartedAt.IsZero() && reconcile.ShouldRecoverStart(sub, &rec.StartedAt, now) {
			startedAt := rec.StartedAt.UTC()
			if err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := reconcile.FillSubscriptionUnknowns(ctx, database.NewWithPgxTx(tx), sub.ID, nil, &startedAt, now, nil)
				return err
			}); err != nil {
				errs = errors.Join(errs, fmt.Errorf("recover CCBill ACTIVEMEMBERS start for %s: %w", billing.SubscriptionID(subID), err))
				continue
			}
			startChanged = true
		}

		priceBound := false
		if sub.PriceID == uuid.Nil && strings.TrimSpace(rec.RecurringAmount) != "" && rec.RecurringPeriodDays > 0 {
			termsAt := now
			if !rec.StartedAt.IsZero() && !rec.StartedAt.After(now) {
				termsAt = rec.StartedAt.UTC()
			}
			terms := reconcile.CCBillTerms{
				Source:     "ccbill_activemembers",
				At:         termsAt,
				Amount:     strings.TrimSpace(rec.RecurringAmount),
				Accounting: true,
				CycleDays:  rec.RecurringPeriodDays,
			}
			if err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				txdb := database.NewWithPgxTx(tx)
				locked, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, sub.ID)
				if err != nil {
					return err
				}
				bound, err := reconcile.BindCCBillPrice(ctx, txdb, locked, terms, now)
				if err != nil {
					return err
				}
				priceBound = bound
				return nil
			}); err != nil {
				errs = errors.Join(errs, fmt.Errorf("bind CCBill ACTIVEMEMBERS price for %s: %w", billing.SubscriptionID(subID), err))
				continue
			}
		}

		if sub.Status == models.StatusEnded {
			if startChanged || priceBound {
				restateSet[sub.ID] = struct{}{}
			}
			continue
		}

		bounded, berr := boundCCBillSchedulePeriod(ctx, database, lc, sub.ID, key, nil, now)
		if berr != nil {
			errs = errors.Join(errs, fmt.Errorf("bound CCBill ACTIVEMEMBERS period for %s: %w", billing.SubscriptionID(subID), berr))
			continue
		}

		cur, err := repo.GetByID(ctx, sub.ID)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("reload %s after ACTIVEMEMBERS: %w", billing.SubscriptionID(subID), err))
			continue
		}

		paidThrough := activeMemberPaidThrough(rec)
		settled := cur.CurrentPeriodEndsAt != nil || (paidThrough != nil && paidThrough.After(now))
		if settled {
			if cur.ProviderReadAt == nil || cur.ProviderReadAt.Before(now) {
				if err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					return subscriptions.StampProviderRead(ctx, database.NewWithPgxTx(tx), cur.MerchantID, cur.ID, now)
				}); err != nil {
					errs = errors.Join(errs, fmt.Errorf("stamp CCBill ACTIVEMEMBERS read for %s: %w", billing.SubscriptionID(subID), err))
					continue
				}
			}
			settledReadIDs = append(settledReadIDs, cur.ID)
			restateSet[cur.ID] = struct{}{}
		} else if startChanged || priceBound || bounded || (cur.PriceID != uuid.Nil && cur.StartedAt != nil) {
			restateSet[cur.ID] = struct{}{}
		}
	}

	if len(settledReadIDs) > 0 || len(restateSet) > 0 {
		var restateIDs []uuid.UUID
		if len(restateSet) > 0 {
			restateIDs = make([]uuid.UUID, 0, len(restateSet))
			for id := range restateSet {
				restateIDs = append(restateIDs, id)
			}
			slices.SortFunc(restateIDs, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		}
		if err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txq := database.NewWithPgxTx(tx).Gen(ctx)
			if len(settledReadIDs) > 0 {
				if err := txq.SettlePSPReads(ctx, gen.SettlePSPReadsParams{MerchantID: merchantID, Ids: settledReadIDs, FullRead: true}); err != nil {
					return fmt.Errorf("clear CCBill ACTIVEMEMBERS psp_reads: %w", err)
				}
				if err := mrrhistory.RecordUnverifiedRisk(ctx, txq, merchantID, settledReadIDs, false, now); err != nil {
					return fmt.Errorf("clear CCBill ACTIVEMEMBERS unverified risk: %w", err)
				}
			}
			if len(restateIDs) > 0 {
				if err := mrrhistory.RebuildSubscriptionsMRR(ctx, txq, merchantID, restateIDs, now); err != nil {
					return fmt.Errorf("rebuild CCBill ACTIVEMEMBERS MRR history: %w", err)
				}
			}
			return nil
		}); err != nil {
			errs = errors.Join(errs, err)
		}
	}

	return errs
}

func activeMemberPaidThrough(rec ccbillint.CCBillRecord) *time.Time {
	var raw *time.Time
	switch {
	case rec.NextBillingAt != nil && !rec.NextBillingAt.IsZero():
		raw = rec.NextBillingAt
	case rec.ExpiresAt != nil && !rec.ExpiresAt.IsZero():
		raw = rec.ExpiresAt
	default:
		return nil
	}
	t := raw.UTC()
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
		t = ccbillint.DayEnd(t)
	}
	return &t
}

func activeMemberRemoteSubscription(rec ccbillint.CCBillRecord, now time.Time) reconcile.RemoteSubscription {
	rs := RemoteSubscription(rec)
	rs.NextBillingAt = activeMemberPaidThrough(rec)
	if !rec.StartedAt.IsZero() && !rec.StartedAt.After(now) {
		started := rec.StartedAt.UTC()
		rs.StartedAt = &started
	} else {
		rs.StartedAt = nil
	}
	return rs
}

func preferActiveMemberRecord(cand, prev ccbillint.CCBillRecord) bool {
	candEnd := activeMemberPaidThrough(cand)
	prevEnd := activeMemberPaidThrough(prev)
	if candEnd != nil && (prevEnd == nil || candEnd.After(*prevEnd)) {
		return true
	}
	if prevEnd != nil && (candEnd == nil || prevEnd.After(*candEnd)) {
		return false
	}
	return !cand.StartedAt.IsZero() && (prev.StartedAt.IsZero() || cand.StartedAt.Before(prev.StartedAt))
}
