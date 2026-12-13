package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/retention"
)

// KindCardRetention is CardRetentionWorker's River kind.
const KindCardRetention = "openrails.card_retention"

// CardRetentionInterval is how often the automated dead-card vault retention
// sweep runs.
const CardRetentionInterval = time.Hour

const (
	cardRetentionPageSize         = 200
	cardRetentionMaxPages         = 50
	cardRetentionRefusalMinSample = 5
	cardRetentionRefusalThreshold = 0.25
)

// CardRetentionArgs schedules one hourly dead-card vault retention pass.
type CardRetentionArgs struct{}

func (CardRetentionArgs) Kind() string { return KindCardRetention }

func (CardRetentionArgs) InsertOpts() river.InsertOpts { return periodPass(CardRetentionInterval) }

// CardRetentionStats summarizes one Pass run for logging and tests.
type CardRetentionStats struct {
	Evaluated         int
	ErasedCards       int
	ErasedRetired     int
	Blocked           int
	Rescheduled       int
	Skipped           int
	HeldMerchants     int
	CappedMerchants   int
	BreakerTrips      int
	AdmissionRefusals int
}

// CardRetentionWorker runs the hourly PCI DSS v4 3.2.1 dead-card vault
// retention sweep across billing.payment_methods and
// billing.retired_credentials using their partial due-work indexes.
type CardRetentionWorker struct {
	WorkerDefaults[CardRetentionArgs]
	DB         *db.DB
	Clock      clockwork.Clock
	Controls   controls.View
	Admissions *destructive.Admissions
	Eraser     payments.PaymentMethodDeleteExecutor
	Retired    payments.RetiredCredentialEraser
	Log        *slog.Logger

	// Optional test overrides (zero uses defaults: min sample 5, threshold 0.25).
	RefusalMinSample int64
	RefusalThreshold float64
}

func (CardRetentionWorker) Kind() string { return KindCardRetention }

func (w *CardRetentionWorker) Work(ctx context.Context, _ *river.Job[CardRetentionArgs]) error {
	_, err := w.Pass(ctx)
	return err
}

type merchantRetentionState struct {
	checked   bool
	stopped   bool
	remaining int64
	attempted int64
	refused   int64
}

// Pass runs one bounded sweep over due payment methods and retired credentials.
func (w *CardRetentionWorker) Pass(ctx context.Context) (CardRetentionStats, error) {
	var stats CardRetentionStats
	if w.DB == nil || w.Eraser == nil {
		return stats, errors.New("card retention: database and erasure executor must be wired")
	}
	now := workerNow(w.Clock).UTC()
	states := map[uuid.UUID]*merchantRetentionState{}
	stateOf := func(mid uuid.UUID) *merchantRetentionState {
		st, ok := states[mid]
		if !ok {
			st = &merchantRetentionState{}
			states[mid] = st
		}
		return st
	}

	if err := w.sweepPaymentMethods(ctx, now, stateOf, &stats); err != nil {
		return stats, err
	}
	if w.Retired != nil {
		if err := w.sweepRetiredCredentials(ctx, now, stateOf, &stats); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

func (w *CardRetentionWorker) checkMerchantGate(ctx context.Context, mid uuid.UUID, now time.Time, st *merchantRetentionState, stats *CardRetentionStats) (bool, error) {
	if st.stopped {
		return false, nil
	}
	if st.checked {
		return st.remaining > 0, nil
	}
	st.checked = true
	// Stage-first: merchant write posture (readonly/limited) and destructive_armed
	// do NOT prevent staging due erasures into billing.actions — the outbox
	// executor holds them cleanly on hold.controls so Ops › Provider Outbox is a
	// truthful preview. Open breaker holds (retention-only breaker) and daily
	// caps still halt staging.
	openHolds, err := holds.Open(ctx, w.DB.Gen(ctx), holds.Work{
		Merchant: mid,
		Write:    true,
		System:   true,
		Armed:    true,
		Breaker:  holds.BreakerCardRetention,
	})
	if err != nil {
		return false, err
	}
	for _, f := range openHolds {
		if f.ExpiresAt == nil || now.Before(*f.ExpiresAt) {
			st.stopped = true
			stats.HeldMerchants++
			return false, nil
		}
	}
	limit := int64(retention.CardRetentionDailyCap)
	if w.Admissions != nil {
		limit = w.Admissions.CardRetentionDailyLimit()
	}
	spent, err := w.DB.Gen(ctx).CountMerchantCardRetentionDailySpend(ctx, gen.CountMerchantCardRetentionDailySpendParams{
		MerchantID: mid,
		Since:      now.Add(-24 * time.Hour),
	})
	if err != nil {
		return false, err
	}
	st.remaining = limit - spent
	if st.remaining <= 0 {
		st.stopped = true
		stats.CappedMerchants++
		return false, nil
	}
	return true, nil
}

func (w *CardRetentionWorker) maybeTripBreaker(ctx context.Context, mid uuid.UUID, st *merchantRetentionState, stats *CardRetentionStats) {
	minSample := w.RefusalMinSample
	if minSample <= 0 {
		minSample = cardRetentionRefusalMinSample
	}
	threshold := w.RefusalThreshold
	if threshold <= 0 {
		threshold = cardRetentionRefusalThreshold
	}
	if st.attempted < minSample {
		return
	}
	if float64(st.refused)/float64(st.attempted) < threshold {
		return
	}
	st.stopped = true
	stats.BreakerTrips++
	if w.Admissions == nil {
		return
	}
	reason := fmt.Sprintf("%d of %d evaluated cards refused by erasure admission", st.refused, st.attempted)
	if _, err := w.Admissions.TripCardRetentionBreaker(ctx, mid, st.attempted, st.refused, reason); err != nil {
		logx.Or(w.Log).WarnContext(ctx, "card retention: failed to open retention-only breaker incident", logx.Err(err), "merchant_id", mid.String())
	}
}

func (w *CardRetentionWorker) sweepPaymentMethods(ctx context.Context, now time.Time, stateOf func(uuid.UUID) *merchantRetentionState, stats *CardRetentionStats) error {
	var afterDue *time.Time
	var afterMerchant, afterID uuid.UUID

	for page := 0; page < cardRetentionMaxPages; page++ {
		rows, err := w.DB.Gen(ctx).ListDueCardRetentionPaymentMethods(ctx, gen.ListDueCardRetentionPaymentMethodsParams{
			Now:             now,
			AfterDueAt:      afterDue,
			AfterMerchantID: afterMerchant,
			AfterID:         afterID,
			RowLimit:        cardRetentionPageSize,
		})
		if err != nil {
			return fmt.Errorf("card retention: list due payment methods: %w", err)
		}
		if len(rows) == 0 {
			break
		}
		last := rows[len(rows)-1]
		dueCopy := last.RetentionDueAt
		afterDue, afterMerchant, afterID = &dueCopy, last.MerchantID, last.ID

		// Group candidate IDs by merchant preserving first-seen order.
		var order []uuid.UUID
		byMerchant := map[uuid.UUID][]uuid.UUID{}
		for _, r := range rows {
			if _, ok := byMerchant[r.MerchantID]; !ok {
				order = append(order, r.MerchantID)
			}
			byMerchant[r.MerchantID] = append(byMerchant[r.MerchantID], r.ID)
		}

		for _, mid := range order {
			st := stateOf(mid)
			if st.stopped {
				continue
			}
			ids := byMerchant[mid]
			if err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "card retention", func(ctx context.Context) error {
				return w.processMerchantCards(ctx, mid, ids, now, st, stats)
			}); err != nil {
				logx.Or(w.Log).WarnContext(ctx, "card retention: merchant pass failed", logx.Err(err), "merchant_id", mid.String())
			}
		}

		if len(rows) < cardRetentionPageSize {
			break
		}
	}
	return nil
}

func (w *CardRetentionWorker) processMerchantCards(ctx context.Context, mid uuid.UUID, ids []uuid.UUID, now time.Time, st *merchantRetentionState, stats *CardRetentionStats) error {
	allowed, err := w.checkMerchantGate(ctx, mid, now, st, stats)
	if err != nil || !allowed {
		return err
	}
	q := w.DB.Gen(ctx)
	facts, err := q.LoadCardRetentionFacts(ctx, gen.LoadCardRetentionFactsParams{
		MerchantID: mid,
		Ids:        ids,
	})
	if err != nil {
		return fmt.Errorf("load retention facts: %w", err)
	}
	if len(facts) == 0 {
		return nil
	}

	eraseDecisions := map[uuid.UUID]payments.CardRetentionDecision{}
	var eraseIDs []uuid.UUID
	for _, f := range facts {
		stats.Evaluated++
		dec := payments.EvaluateCardRetention(f, now)
		dec, err = payments.HoldForUnlinkedNMISchedule(ctx, q, f, dec, now)
		if err != nil {
			return fmt.Errorf("check nmi schedule guard: %w", err)
		}
		switch dec.Action {
		case payments.CardRetentionSkip:
			stats.Skipped++
			if _, err := q.SetPaymentMethodRetentionDueAt(ctx, gen.SetPaymentMethodRetentionDueAtParams{
				MerchantID: mid, ID: f.ID, DueAt: nil,
			}); err != nil {
				return err
			}
		case payments.CardRetentionReschedule:
			stats.Rescheduled++
			if _, err := q.SetPaymentMethodRetentionDueAt(ctx, gen.SetPaymentMethodRetentionDueAtParams{
				MerchantID: mid, ID: f.ID, DueAt: dec.NextDueAt,
			}); err != nil {
				return err
			}
		case payments.CardRetentionBlocked:
			stats.Blocked++
			if _, err := q.SetPaymentMethodRetentionDueAt(ctx, gen.SetPaymentMethodRetentionDueAtParams{
				MerchantID: mid, ID: f.ID, DueAt: dec.NextDueAt,
			}); err != nil {
				return err
			}
		case payments.CardRetentionErase:
			if int64(len(eraseIDs)) >= st.remaining {
				if !st.stopped {
					st.stopped = true
					stats.CappedMerchants++
				}
				continue
			}
			eraseDecisions[f.ID] = dec
			eraseIDs = append(eraseIDs, f.ID)
		}
	}
	if len(eraseIDs) == 0 {
		return nil
	}

	rawMethods, err := q.ListPaymentMethodsByIDs(ctx, gen.ListPaymentMethodsByIDsParams{
		MerchantID: mid, Ids: eraseIDs,
	})
	if err != nil {
		return fmt.Errorf("load payment methods for erasure: %w", err)
	}
	loaded, err := models.PaymentMethodsFromGen(rawMethods)
	if err != nil {
		return err
	}
	byID := make(map[uuid.UUID]*models.PaymentMethod, len(loaded))
	for _, pm := range loaded {
		byID[pm.ID] = pm
	}
	reqs := make([]payments.EraseRequest, 0, len(eraseIDs))
	for _, id := range eraseIDs {
		pm := byID[id]
		if pm == nil || pm.ErasedAt != nil || pm.ErasureOperationID != nil {
			continue
		}
		reqs = append(reqs, payments.EraseRequest{
			PaymentMethod: pm,
			By:            payments.ErasureByRetention,
			Reason:        eraseDecisions[id].Class,
			Inline:        false,
		})
	}
	if len(reqs) == 0 {
		return nil
	}

	results := w.Eraser.Erase(ctx, reqs)
	recheck := now.Add(retention.CardRetentionBlockedRecheck)
	for _, res := range results {
		switch {
		case res.Err == nil:
			st.attempted++
			st.remaining--
			stats.ErasedCards++
		case errors.Is(res.Err, payments.ErrPaymentMethodInUse) || errors.Is(res.Err, payments.ErrPaymentMethodDeleteUnsafe) || errors.Is(res.Err, payments.ErrPaymentMethodVaultUnqualified):
			st.attempted++
			st.refused++
			stats.AdmissionRefusals++
			if _, err := q.SetPaymentMethodRetentionDueAt(ctx, gen.SetPaymentMethodRetentionDueAtParams{
				MerchantID: mid, ID: res.PaymentMethodID, DueAt: &recheck,
			}); err != nil {
				logx.Or(w.Log).WarnContext(ctx, "card retention: failed to reschedule refused card", logx.Err(err), "payment_method_id", res.PaymentMethodID.String())
			}
		default:
			logx.Or(w.Log).WarnContext(ctx, "card retention: erase enqueue failed", logx.Err(res.Err), "payment_method_id", res.PaymentMethodID.String())
		}
	}
	if st.remaining <= 0 && !st.stopped {
		st.stopped = true
		stats.CappedMerchants++
	}
	w.maybeTripBreaker(ctx, mid, st, stats)
	return nil
}

func (w *CardRetentionWorker) sweepRetiredCredentials(ctx context.Context, now time.Time, stateOf func(uuid.UUID) *merchantRetentionState, stats *CardRetentionStats) error {
	var afterDue *time.Time
	var afterMerchant, afterID uuid.UUID

	for page := 0; page < cardRetentionMaxPages; page++ {
		rows, err := w.DB.Gen(ctx).ListDueRetiredCredentials(ctx, gen.ListDueRetiredCredentialsParams{
			Now:             now,
			AfterDueAt:      afterDue,
			AfterMerchantID: afterMerchant,
			AfterID:         afterID,
			RowLimit:        cardRetentionPageSize,
		})
		if err != nil {
			return fmt.Errorf("card retention: list due retired credentials: %w", err)
		}
		if len(rows) == 0 {
			break
		}
		last := rows[len(rows)-1]
		dueCopy := last.RetentionDueAt
		afterDue, afterMerchant, afterID = &dueCopy, last.MerchantID, last.ID

		var order []uuid.UUID
		byMerchant := map[uuid.UUID][]uuid.UUID{}
		for _, r := range rows {
			if _, ok := byMerchant[r.MerchantID]; !ok {
				order = append(order, r.MerchantID)
			}
			byMerchant[r.MerchantID] = append(byMerchant[r.MerchantID], r.ID)
		}

		for _, mid := range order {
			st := stateOf(mid)
			if st.stopped {
				continue
			}
			ids := byMerchant[mid]
			if err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "card retention retired", func(ctx context.Context) error {
				return w.processMerchantRetired(ctx, mid, ids, now, st, stats)
			}); err != nil {
				logx.Or(w.Log).WarnContext(ctx, "card retention: merchant retired pass failed", logx.Err(err), "merchant_id", mid.String())
			}
		}

		if len(rows) < cardRetentionPageSize {
			break
		}
	}
	return nil
}

func (w *CardRetentionWorker) processMerchantRetired(ctx context.Context, mid uuid.UUID, ids []uuid.UUID, now time.Time, st *merchantRetentionState, stats *CardRetentionStats) error {
	allowed, err := w.checkMerchantGate(ctx, mid, now, st, stats)
	if err != nil || !allowed {
		return err
	}
	q := w.DB.Gen(ctx)
	rows, err := q.ListRetiredCredentialsByIDs(ctx, gen.ListRetiredCredentialsByIDsParams{
		MerchantID: mid, Ids: ids,
	})
	if err != nil {
		return fmt.Errorf("load retired credentials: %w", err)
	}
	recheck := now.Add(retention.CardRetentionBlockedRecheck)
	for _, rc := range rows {
		if st.stopped || st.remaining <= 0 {
			if !st.stopped {
				st.stopped = true
				stats.CappedMerchants++
			}
			break
		}
		stats.Evaluated++
		activeEnv, err := payments.ActiveVaultEnvironment(ctx, q, rc.MerchantID, rc.CardVaultID, rc.PspID)
		if err != nil {
			logx.Or(w.Log).WarnContext(ctx, "card retention: load vault env failed", logx.Err(err), "retired_credential_id", rc.ID.String())
			continue
		}
		dec, err := payments.EvaluateRetiredCredential(ctx, q, rc, activeEnv, now)
		if err != nil {
			return err
		}
		switch dec.Action {
		case payments.CardRetentionSkip:
			stats.Skipped++
		case payments.CardRetentionReschedule:
			stats.Rescheduled++
			if dec.NextDueAt != nil {
				if _, err := q.RescheduleRetiredCredential(ctx, gen.RescheduleRetiredCredentialParams{
					MerchantID: mid, ID: rc.ID, DueAt: *dec.NextDueAt,
				}); err != nil {
					return err
				}
			}
		case payments.CardRetentionBlocked:
			stats.Blocked++
			if dec.NextDueAt != nil {
				if _, err := q.RescheduleRetiredCredential(ctx, gen.RescheduleRetiredCredentialParams{
					MerchantID: mid, ID: rc.ID, DueAt: *dec.NextDueAt,
				}); err != nil {
					return err
				}
			}
		case payments.CardRetentionErase:
			if existing, gerr := q.GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{
				MerchantID:     mid,
				IdempotencyKey: intents.RetiredCredentialDeleteKey(rc.ID),
			}); gerr == nil && existing.Status != intents.StatusSuperseded && existing.Status != intents.StatusExpired {
				if existing.Status == intents.StatusSucceeded {
					if _, merr := q.MarkRetiredCredentialErased(ctx, gen.MarkRetiredCredentialErasedParams{
						MerchantID: mid, ID: rc.ID, ErasedBy: string(payments.ErasureByRetention), Now: now,
					}); merr != nil {
						return merr
					}
				}
				continue
			}
			err := w.Retired.EraseRetiredCredential(ctx, rc, dec.BillingEntryOnly)
			switch {
			case err == nil:
				st.attempted++
				st.remaining--
				stats.ErasedRetired++
			case errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe) || errors.Is(err, payments.ErrPaymentMethodVaultUnqualified):
				st.attempted++
				st.refused++
				stats.AdmissionRefusals++
				if _, err := q.RescheduleRetiredCredential(ctx, gen.RescheduleRetiredCredentialParams{
					MerchantID: mid, ID: rc.ID, DueAt: recheck,
				}); err != nil {
					return err
				}
				w.maybeTripBreaker(ctx, mid, st, stats)
			default:
				logx.Or(w.Log).WarnContext(ctx, "card retention: retired credential erasure deferred", logx.Err(err), "retired_credential_id", rc.ID.String())
			}
		}
	}
	return nil
}
