package intents

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
)

const (
	// DefaultUnknownBatchLimit bounds the unknown_needs_verify actions verified
	// in one PSP batch pass.
	DefaultUnknownBatchLimit = 200
	// unknownBatchCoalesceWindow folds sibling unknown operations due within
	// seconds of the waking operation into the same PSP batch read.
	unknownBatchCoalesceWindow = 10 * time.Second
	// cardSaleBatchEmptySafetyWindow keeps NMI card_sale actions approaching
	// their 24h unconfirmed-release boundary on exact order_id lookups.
	cardSaleBatchEmptySafetyWindow = 23 * time.Hour
)

// VerifyUnknownBatchForPSP atomically claims due unknown_needs_verify actions
// on pspID, prefetches their rail's batch read when supported, and verifies
// each claimed action through its registered handler before returning triggerID's
// latest state.
func (r *Runner) VerifyUnknownBatchForPSP(ctx context.Context, pspID, triggerID uuid.UUID) (gen.BillingAction, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	now := r.now()
	claimed, err := r.Store.ClaimDueUnknownForPSP(ctx, pspID, now.Add(unknownBatchCoalesceWindow), r.lease(), DefaultUnknownBatchLimit)
	if err != nil {
		return gen.BillingAction{}, err
	}
	if len(claimed) == 0 {
		return r.Store.Get(ctx, triggerID)
	}
	heldClaims, stopOne, stopAll := r.renewBatchClaimsWhile(ctx, claimed)
	defer stopAll()

	batchCtx := ctx
	if r.Rails != nil && len(claimed) >= 2 {
		if items := r.unknownBatchItems(claimed, now); len(items) >= 2 {
			rail := models.Rail(claimed[0].Rail)
			if reader, ok := rails.As[rails.UnknownBatchReader](r.Rails, rail); ok {
				target := rails.PSPTarget{
					MerchantID: mid,
					ID:         pspID,
					Rail:       rail,
				}
				batchCtx = reader.PrefetchUnknownBatch(merchant.WithID(db.WithPSPID(ctx, pspID), mid), target, items, now)
			}
		}
	}

	var triggerErr error
	for _, in := range claimed {
		err := r.verifyClaimedUnknown(batchCtx, in, heldClaims[in.ID], stopOne, in.ID != triggerID)
		if err != nil {
			if in.ID == triggerID {
				triggerErr = err
			} else if r.Log != nil {
				r.Log.WarnContext(ctx, "batch unknown verification skipped sibling action", "intent_id", in.ID, logx.Err(err))
			}
		}
	}
	stopAll()
	if triggerErr != nil {
		return gen.BillingAction{}, triggerErr
	}
	return r.Store.Get(ctx, triggerID)
}

// VerifyUnknownByIDs claims and verifies a specific set of unknown_needs_verify
// operations using any prefetched provider batch evidence already carried on ctx.
func (r *Runner) VerifyUnknownByIDs(ctx context.Context, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	var errs error
	for _, id := range ids {
		row, err := r.Store.Get(ctx, id)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if row.Status != StatusUnknownNeedsVerify || ManualPaymentMethodDelete(row) {
			continue
		}
		opCtx := merchant.WithID(ctx, billing.MerchantID(row.MerchantID))
		opCtx, err = r.bindIntentAction(opCtx, row)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		in, ok, err := r.Store.ClaimUnknownByID(opCtx, id, r.lease())
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if !ok {
			continue
		}
		opCtx = pinIntentAddress(opCtx, in)
		opCtx = history.WithAttribution(opCtx, intentHistoryAttribution(in, "verification"))
		h := r.Registry.Lookup(in.IntentType)
		out := Ambiguous("no verifier registered")
		logger := r.Log.With("intent_id", in.ID)
		verifyCtx, stop := r.renewClaimWhile(opCtx, logger, in)
		if h != nil {
			out = h.Verify(verifyCtx, in)
		}
		stop()
		var stats Stats
		r.apply(opCtx, logger, &stats, h, in, out, true)
		if updated, gerr := r.Store.Get(opCtx, in.ID); gerr == nil && OperationTerminal(updated.Status) {
			if cerr := r.CompleteTerminalAction(opCtx, updated); cerr != nil {
				errs = errors.Join(errs, cerr)
			}
		}
	}
	return errs
}

func (r *Runner) verifyClaimedUnknown(batchCtx context.Context, in gen.BillingAction, held *claim, stopOne func(uuid.UUID), completeTerminal bool) error {
	opCtx := merchant.WithID(batchCtx, billing.MerchantID(in.MerchantID))
	opCtx, err := r.bindIntentAction(opCtx, in)
	if err != nil {
		stopOne(in.ID)
		releaseCtx, cancel := LedgerWriteContext(merchant.WithID(batchCtx, billing.MerchantID(in.MerchantID)))
		defer cancel()
		_, _ = r.Store.ReleaseUnknownClaim(releaseCtx, in)
		return err
	}
	opCtx = pinIntentAddress(opCtx, in)
	opCtx = history.WithAttribution(opCtx, intentHistoryAttribution(in, "verification"))
	verifyCtx := context.WithValue(opCtx, claimKey{}, held)
	h := r.Registry.Lookup(in.IntentType)
	out := Ambiguous("no verifier registered")
	logger := r.Log.With("intent_id", in.ID)
	if h != nil {
		out = h.Verify(verifyCtx, in)
	}
	stopOne(in.ID)
	var stats Stats
	r.apply(opCtx, logger, &stats, h, in, out, true)
	if completeTerminal {
		if updated, gerr := r.Store.Get(opCtx, in.ID); gerr == nil && OperationTerminal(updated.Status) {
			if cerr := r.CompleteTerminalAction(opCtx, updated); cerr != nil {
				logger.WarnContext(opCtx, "batch unknown verification: complete terminal action failed", logx.Err(cerr))
			}
		}
	}
	return nil
}

func (r *Runner) unknownBatchItems(claimed []gen.BillingAction, now time.Time) []rails.UnknownBatchItem {
	items := make([]rails.UnknownBatchItem, 0, len(claimed))
	for _, in := range claimed {
		if hasLocalRetainedEvidence(in) {
			continue
		}
		h := r.Registry.Lookup(in.IntentType)
		since := submittedAt(h, in)
		submitted, malformed := hasSubmissionEvidence(in)
		if malformed != nil {
			continue
		}
		item := rails.UnknownBatchItem{
			ID:             in.ID,
			IntentType:     in.IntentType,
			IdempotencyKey: in.IdempotencyKey,
			Submitted:      submitted,
			Since:          since,
		}
		switch in.Rail {
		case string(models.RailNMI):
			if terms, err := decodeCollectedTerms(in); err == nil && strings.TrimSpace(terms.OrderReference) != "" {
				item.OrderReference = strings.TrimSpace(terms.OrderReference)
				// NMI start_date/end_date never proves absence: only submitted
				// operations that keep status unknown_needs_verify on empty
				// reads (and never card_sale approaching its 24h unconfirmed
				// release) may take an empty answer from a completed batch read.
				if submitted && !(in.IntentType == payments.TypeCardSale && now.Sub(since) >= cardSaleBatchEmptySafetyWindow) {
					item.AllowEmptyFromBatch = true
				}
				items = append(items, item)
			} else if in.IntentType == TypeProviderCancel {
				if target, err := AcceptedNMIDeleteTarget(in); err == nil && strings.TrimSpace(target.RailSubscriptionID) != "" {
					item.ScheduleID = strings.TrimSpace(target.RailSubscriptionID)
					items = append(items, item)
				}
			}
		case string(models.RailStripe):
			switch in.IntentType {
			case payments.TypeCardSale, "subscription_collection", "initial_membership", TypeRefund:
				item.AllowEmptyFromBatch = true
				items = append(items, item)
			}
		}
	}
	return items
}

func hasLocalRetainedEvidence(in gen.BillingAction) bool {
	if len(in.ResultEvidence) == 0 {
		return false
	}
	var ev map[string]any
	if json.Unmarshal(in.ResultEvidence, &ev) != nil {
		return false
	}
	for _, key := range []string{
		qualifiedReceiptKey,
		"rebill_decline",
		"stripe_recurring_decline",
		"qualified_collection_nonexecution",
		"qualified_initial_refusal",
		"provider_refund_id",
	} {
		if _, ok := ev[key]; ok {
			return true
		}
	}
	for _, flag := range []string{"declined", "not_executed", "request_refused", "released_unconfirmed"} {
		if b, ok := ev[flag].(bool); ok && b {
			return true
		}
	}
	return false
}

func (r *Runner) renewBatchClaimsWhile(ctx context.Context, claimed []gen.BillingAction) (map[uuid.UUID]*claim, func(uuid.UUID), func()) {
	lease := r.lease()
	hbCtx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	active := make(map[uuid.UUID]gen.BillingAction, len(claimed))
	claims := make(map[uuid.UUID]*claim, len(claimed))
	for _, in := range claimed {
		active[in.ID] = in
		claims[in.ID] = &claim{id: in.ID, status: in.Status, token: in.ClaimToken}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := r.newTicker(lease / 4)
		defer ticker.Stop()
		beatFailed := false
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.Chan():
			}
			mu.Lock()
			snapshot := make([]gen.BillingAction, 0, len(active))
			for _, in := range active {
				snapshot = append(snapshot, in)
			}
			mu.Unlock()
			if len(snapshot) == 0 {
				return
			}
			for _, in := range snapshot {
				if hbCtx.Err() != nil {
					return
				}
				renewed, err := r.Store.RenewClaim(merchant.WithID(hbCtx, billing.MerchantID(in.MerchantID)), in.ID, in.Status, in.ClaimToken, lease)
				switch {
				case err != nil && hbCtx.Err() == nil:
					level := slog.LevelDebug
					if !beatFailed {
						level, beatFailed = slog.LevelWarn, true
					}
					if r.Log != nil {
						r.Log.Log(ctx, level, "batch intent lease renewal failed; retrying next beat", "intent_id", in.ID, logx.Err(err))
					}
				case err == nil && !renewed:
					claims[in.ID].lose()
					mu.Lock()
					delete(active, in.ID)
					mu.Unlock()
					if r.Log != nil {
						r.Log.WarnContext(ctx, "batch intent claim no longer held by this run", "intent_id", in.ID)
					}
					_ = failpoint.Hit(hbCtx, failpoint.Site{Point: failpoint.ClaimLost, Kind: in.IntentType, Operation: in.ID, Subscription: subscriptionOf(in)})
				}
			}
		}
	}()
	stopOne := func(id uuid.UUID) {
		mu.Lock()
		delete(active, id)
		mu.Unlock()
	}
	var once sync.Once
	stopAll := func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	return claims, stopOne, stopAll
}
