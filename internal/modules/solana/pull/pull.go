// Package pull executes Solana recurring pulls: the solana_pull operation each
// due subscription period is scheduled as.
package pull

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Payload is the stored payload of a solana_pull operation: the episode it was scheduled with,
// and the agreement an attempt froze.
type Payload struct {
	Agreement *Agreement `json:"agreement,omitempty"`
	solanasubs.PullEpisode
}

// Handler executes the recurring pull intent: it freezes the accepted
// agreement, records the signature before sending, repairs landed pulls, and
// only retries a recorded transaction after proving that it reverted or
// expired without landing.
type Handler struct {
	DB        *db.DB
	Clock     clockwork.Clock
	Cranker   *recurring.CrankService                     // nil parks every pull
	Lifecycle *subscriptions.SubscriptionLifecycleService // nil parks every pull
	Store     *intents.Store                              // pre-submit signature write-ahead
	Chain     solanaint.ChainReader                       // nil leaves recorded transactions unresolved
	Policy    intents.BackoffPolicy
	// Gas checks the merchant's cranker wallets after a pull it signed paid
	// its fee: a low one raises its finding, a funded one resolves it.
	Gas       func(context.Context, billing.MerchantID)
	Log       *slog.Logger
	revertOps revertActions
}

// NewHandler builds the pull handler with the default backoff.
func NewHandler(h Handler) *Handler {
	h.Policy = intents.DefaultBackoff
	return &h
}

func (h *Handler) now() time.Time { return timeutil.FirstClock(h.Clock).Now() }

func (h *Handler) Type() string { return solanasubs.PullType }

// The accepted financial agreement and signed execution contain no secrets.
// They remain the immutable replay/repair authority after settlement.
func (h *Handler) PrunePolicy() (bool, bool) { return true, true }
func (h *Handler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func decodePayload(intent gen.BillingProviderIntent) (Payload, error) {
	var p Payload
	if len(intent.Payload) == 0 {
		return p, errors.New("solana pull intent has no payload")
	}
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return p, fmt.Errorf("decode solana pull payload: %w", err)
	}
	if p.SubscriptionPDA == "" || p.NextPullAt.IsZero() || intent.SubscriptionID == nil {
		return p, errors.New("solana pull payload is incomplete")
	}
	return p, nil
}

func recordedSignature(intent gen.BillingProviderIntent) (string, error) {
	if len(intent.ResultEvidence) == 0 {
		return "", nil
	}
	var evidence struct {
		TransactionID         string `json:"transaction_id"`
		RevertedTransactionID string `json:"reverted_transaction_id"`
	}
	if err := json.Unmarshal(intent.ResultEvidence, &evidence); err != nil {
		return "", fmt.Errorf("decode solana pull evidence: %w", err)
	}
	if evidence.TransactionID != "" && evidence.TransactionID == evidence.RevertedTransactionID {
		return "", nil
	}
	return evidence.TransactionID, nil
}

// loadRow reads the pulled subscription's chain accounts and due time.
func (h *Handler) loadRow(ctx context.Context, intent gen.BillingProviderIntent) (*models.SolanaSubscription, error) {
	return solanasubs.NewSolanaSubscriptionRepo(h.DB).GetBySubscriptionID(ctx, *intent.SubscriptionID)
}

// CheckRelevance: the pull applies while its subscription is live and still
// due at the same time. A cancel or a moved due time (renewal applied, dunning
// rescheduled) supersedes the intent.
func (h *Handler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (intents.Relevance, error) {
	p, err := decodePayload(intent)
	if err != nil {
		return intents.SupersededBy("unusable solana pull intent: " + err.Error()), nil
	}
	if signature, err := recordedSignature(intent); err != nil || signature != "" {
		return intents.StillRelevant(), nil
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, *intent.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("solana subscription no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if sub.Status == models.StatusCanceled {
		return intents.SupersededBy("solana subscription canceled"), nil
	}
	// The episode's due: its renewal invoice's next retry, else the period end.
	due := sub.CurrentPeriodEndsAt
	if c, ok, err := subscriptions.CaseFor(ctx, h.DB, sub); err != nil {
		return intents.Relevance{}, err
	} else if ok && c.NextAttemptAt != nil {
		due = c.NextAttemptAt
	}
	if due == nil || due.UTC().Unix() != p.NextPullAt.UTC().Unix() {
		return intents.SupersededBy("pull period advanced past this intent's anchor"), nil
	}
	return intents.StillRelevant(), nil
}

func (h *Handler) Execute(ctx context.Context, intent gen.BillingProviderIntent) intents.Outcome {
	if h.Cranker == nil || h.Lifecycle == nil {
		return intents.Parked("solana cranker not fully wired (no cranker/lifecycle)")
	}
	p, err := decodePayload(intent)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	row, err := h.loadRow(ctx, intent)
	if errors.Is(err, solanasubs.ErrPlanMismatch) {
		return intents.Parked(err.Error())
	}
	if err != nil {
		return intents.Retryable("load solana subscription: " + err.Error())
	}

	// A previously-recorded signature means a tx WAS signed (and possibly
	// landed). Resolve it via the chain BEFORE any re-pull: landed ⇒ renewal
	// repair; read failure ⇒ never crank blind on top of an unresolved send.
	sig, err := recordedSignature(intent)
	if err != nil {
		return intents.Parked(err.Error())
	}
	if sig != "" {
		result, verdict := h.checkSignature(ctx, sig)
		switch verdict {
		case sigVerdictUnknown:
			if !h.expiredUnseen(ctx, intent, sig) {
				return intents.Ambiguous("recorded pull signature unresolved; refusing to re-pull blind")
			}
			if err := h.recordExpiredSignature(ctx, intent.ID, sig); err != nil {
				return intents.Parked("could not retain pull nonexecution evidence: " + err.Error())
			}
		case sigVerdictLanded:
			if err := verifyPullMemoMatchesIntent(result, intent.ID); err != nil {
				return intents.Parked("recorded pull signature landed but " + err.Error())
			}
			if err := p.Agreement.validate(intent, p); err != nil {
				return intents.Parked("landed pull has no qualified accepted agreement: " + err.Error())
			}
			return h.repairFromSignature(ctx, p.Agreement, intent, sig)
		case sigVerdictNotLanded:
			return h.handleFinalizedRevert(ctx, p.Agreement, intent, p, sig, result)
		}
	}

	// Nothing signed is pending. A renewal pull waits while the merchant's
	// rebills are held; otherwise freeze what this attempt pulls from the
	// subscription as it stands now.
	if out, held := intents.RebillHold(ctx, controls.View{DB: h.DB}, intent); held {
		return out
	}
	// Only the cranker holding the plan owner's key signs its pulls: a plan
	// whose owner no listed cranker holds waits, signing nothing, until one
	// does.
	if err := h.Cranker.Owns(ctx, row.MerchantAddress); errors.Is(err, recurring.ErrUnheldPlan) {
		return intents.Blocked(blocks.SolanaPlanOwner(row.MerchantAddress), err.Error())
	} else if err != nil {
		return intents.Retryable("read the crankers' keys: " + err.Error())
	}
	p.Agreement, err = h.freezeAgreement(ctx, intent, p, row)
	switch {
	case errors.Is(err, errPullEpisodeOver):
		return intents.TerminalWithEvidence(err.Error(), map[string]any{"not_executed": true})
	case errors.Is(err, errPullChangePending):
		return intents.Deferred(err.Error(), h.now().Add(pendingChangeRecheck))
	case err != nil:
		return intents.Retryable("freeze the pull agreement: " + err.Error())
	}

	var recorded string
	var execution *observed.Execution
	presubmit := func(sig string, terminal solanaint.ChainTerminal) error {
		if h.Store == nil {
			return errors.New("intent store unavailable for signature write-ahead")
		}
		site := failpoint.Site{Point: failpoint.BeforeInline, Kind: solanasubs.PullType, Operation: intent.ID, Subscription: row.SubscriptionID}
		if err := failpoint.Hit(ctx, site); err != nil {
			return err
		}
		// Cancellation and admission take the same subscription row lock. The
		// winning cancellation prevents the send; a winning signed pull makes
		// cancellation wait for its outcome rather than discard paid access.
		err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := h.DB.NewWithPgxTx(tx)
			sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, row.SubscriptionID)
			if err != nil {
				return err
			}
			if err := pullEpisodeState(ctx, d, sub, p.NextPullAt, p.Agreement); err != nil {
				return err
			}
			execution = &observed.Execution{IntentID: intent.ID, ClaimAttempt: intent.Attempts, Signature: sig, SubmittedAt: h.now(),
				LastValidBlockHeight: terminal.LastValidBlockHeight}
			encoded, err := json.Marshal(execution)
			if err != nil {
				return err
			}
			fenced, err := d.Gen(ctx).FenceSolanaPullSubmission(ctx, gen.FenceSolanaPullSubmissionParams{
				MerchantID: intent.MerchantID, ID: intent.ID, Attempts: intent.Attempts, Signature: sig, Execution: encoded, Now: execution.SubmittedAt,
			})
			if err != nil {
				return err
			}
			if fenced != 1 {
				return errPullEpisodeOver
			}
			return nil
		})
		if err != nil {
			return err
		}
		recorded = sig
		site.Point = failpoint.AfterFence
		return failpoint.Hit(ctx, site)
	}

	// The intent id is the memo local-id: it exists durably before the send,
	// so the stamped pull is chain-recognizable even if every local send
	// record is lost.
	outcome, crankErr := h.crankOne(ctx, &p.Agreement.Row, p.Agreement.plan(), intent.ID, presubmit)
	if recorded != "" && h.Gas != nil {
		h.Gas(ctx, billing.MerchantID(intent.MerchantID))
	}
	if crankErr != nil {
		if errors.Is(crankErr, errPullEpisodeOver) {
			return intents.TerminalWithEvidence(errPullEpisodeOver.Error(), map[string]any{"not_executed": true})
		}
		if errors.Is(crankErr, errPullTermsMoved) && recorded == "" {
			return intents.Retryable(crankErr.Error())
		}
		if errors.Is(crankErr, errPullChangePending) && recorded == "" {
			return intents.Deferred(crankErr.Error(), h.now().Add(pendingChangeRecheck))
		}
		if recorded != "" || outcome.signature != "" {
			// The tx was signed (and its signature durably recorded) before the
			// failure: submit or local finalize may have half-happened. The
			// verifier resolves via the signature.
			return intents.Ambiguous("pull submitted but unresolved: " + crankErr.Error())
		}
		return intents.Retryable("pull attempt failed cleanly: " + crankErr.Error())
	}

	evidence := map[string]any{}
	for k, v := range outcome.evidence {
		evidence[k] = v
	}
	if outcome.signature != "" {
		evidence["transaction_id"] = outcome.signature
	}
	switch outcome.kind {
	case crankSucceeded:
		if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.AfterProvider, Kind: solanasubs.PullType, Operation: intent.ID, Subscription: row.SubscriptionID}); err != nil {
			return intents.Ambiguous("pull landed before settlement: " + err.Error())
		}
		intent.ResultEvidence, _ = json.Marshal(map[string]any{"transaction_id": outcome.signature, "execution": execution})
		return h.repairFromSignature(ctx, p.Agreement, intent, outcome.signature)
	case crankUnqualifiedPaid:
		evidence["transaction_id"] = recorded
		return intents.TerminalWithEvidence(outcome.reason, evidence)

	case crankOperational:
		if recorded != "" {
			if err := h.revert().recordReverted(ctx, intent.ID, recorded); err != nil {
				return intents.Parked(err.Error())
			}
		}
		return intents.Retryable("pull reverted operationally: " + outcome.reason)
	case crankNotDue:
		// crankOne proved the signed pull reverted.
		if err := h.revert().recordReverted(ctx, intent.ID, recorded); err != nil {
			return intents.Parked(err.Error())
		}
		return intents.Deferred(outcome.reason, outcome.retryAt)
	case crankGhostExpired, crankCanceled, crankDunned:
		if recorded != "" {
			_, verdict := h.checkSignature(ctx, recorded)
			if verdict != sigVerdictNotLanded {
				return intents.Ambiguous("terminal pull outcome has no positive nonexecution receipt")
			}
			if err := h.revert().recordReverted(ctx, intent.ID, recorded); err != nil {
				return intents.Parked(err.Error())
			}
			evidence["transaction_id"], evidence["reverted_transaction_id"] = recorded, recorded
		}
		return intents.TerminalWithEvidence(outcome.reason, evidence)
	default:
		return intents.Ambiguous("unrecognized crank outcome")
	}
}

// Verify repairs successful pulls and classifies finalized reverts into
// dunning, cancellation, unknown review, deferral, or operational retry. A
// missing transaction stays unresolved until its expiry is proven (expiredUnseen).
func (h *Handler) Verify(ctx context.Context, intent gen.BillingProviderIntent) intents.Outcome {
	p, err := decodePayload(intent)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	sig, err := recordedSignature(intent)
	if err != nil {
		return intents.Parked(err.Error())
	}
	if sig == "" {
		return intents.Retryable("no signature recorded; nothing was submitted")
	}
	result, verdict := h.checkSignature(ctx, sig)
	switch verdict {
	case sigVerdictUnknown:
		if !h.expiredUnseen(ctx, intent, sig) {
			return intents.Ambiguous("recorded pull signature still unresolved")
		}
		if err := h.recordExpiredSignature(ctx, intent.ID, sig); err != nil {
			return intents.Parked("could not retain pull nonexecution evidence: " + err.Error())
		}
		return intents.Retryable("recorded transaction expired without landing; safe to re-pull")
	case sigVerdictNotLanded:
		return h.handleFinalizedRevert(ctx, p.Agreement, intent, p, sig, result)
	}
	if err := verifyPullMemoMatchesIntent(result, intent.ID); err != nil {
		return intents.Parked("recorded pull signature landed but " + err.Error())
	}
	if err := p.Agreement.validate(intent, p); err != nil {
		return intents.Parked("landed pull has no qualified accepted agreement: " + err.Error())
	}
	return h.repairFromSignature(ctx, p.Agreement, intent, sig)
}

// handleFinalizedRevert classifies a finalized reverted pull signature and
// applies its subscription transition. Only operational reverts return
// Retryable; before-period-end / pending-change reverts return Deferred;
// subscriber/plan/already-paid reverts transition the subscription and return
// TerminalWithEvidence so the cranker never loops burning SOL gas.
func (h *Handler) handleFinalizedRevert(ctx context.Context, agreement *Agreement, intent gen.BillingProviderIntent, p Payload, sig string, failed *rpc.GetTransactionResult) intents.Outcome {
	if err := agreement.validate(intent, p); err != nil {
		return intents.Parked("reverted pull has no qualified accepted agreement: " + err.Error())
	}
	if h.Lifecycle == nil && h.revertOps == nil {
		return intents.Parked("solana cranker not fully wired (no lifecycle)")
	}
	retryKey := intent.ID
	if retryKey == uuid.Nil {
		retryKey = agreement.Row.SubscriptionID
	}
	retryLevel := func(why string) slog.Level {
		if retryNoted.Changed(retryKey, why) {
			return slog.LevelWarn
		}
		return slog.LevelDebug
	}
	outcome, err := h.applyFinalizedRevert(ctx, &agreement.Row, agreement.plan(), intent.ID, failed, retryLevel)
	if err != nil {
		return intents.Ambiguous("apply reverted pull outcome: " + err.Error())
	}
	if outcome.kind != crankNotDue && outcome.kind != crankOperational {
		retryNoted.Clear(retryKey)
	}
	evidence := map[string]any{}
	for k, v := range outcome.evidence {
		evidence[k] = v
	}
	switch outcome.kind {
	case crankOperational:
		if err := h.revert().recordReverted(ctx, intent.ID, sig); err != nil {
			return intents.Parked("could not retain pull nonexecution evidence: " + err.Error())
		}
		return intents.Retryable("recorded transaction reverted operationally; safe to re-pull: " + outcome.reason)
	case crankNotDue:
		if err := h.revert().recordReverted(ctx, intent.ID, sig); err != nil {
			return intents.Parked("could not retain pull nonexecution evidence: " + err.Error())
		}
		return intents.Deferred(outcome.reason, outcome.retryAt)
	case crankUnqualifiedPaid:
		evidence["transaction_id"] = sig
		return intents.TerminalWithEvidence(outcome.reason, evidence)
	case crankCanceled, crankDunned:
		if err := h.revert().recordReverted(ctx, intent.ID, sig); err != nil {
			return intents.Parked("could not retain pull nonexecution evidence: " + err.Error())
		}
		evidence["transaction_id"], evidence["reverted_transaction_id"] = sig, sig
		return intents.TerminalWithEvidence(outcome.reason, evidence)
	default:
		return intents.Ambiguous("unrecognized reverted pull outcome")
	}
}

// The proof names its exact signature. A subsequent signed pull has a new
// transaction_id and is unresolved again, regardless of the old proof.
// reverted_transaction_id names a signature proven to have moved no money.
func (h *Handler) recordRevertedSignature(ctx context.Context, id uuid.UUID, sig string) error {
	if h.Store == nil {
		return errors.New("intent store unavailable")
	}
	return h.Store.RecordProgress(ctx, id, map[string]any{"reverted_transaction_id": sig})
}

// recordExpiredSignature releases a signature that expired without landing.
func (h *Handler) recordExpiredSignature(ctx context.Context, id uuid.UUID, sig string) error {
	if h.Store == nil {
		return errors.New("intent store unavailable")
	}
	return h.Store.RecordProgress(ctx, id, map[string]any{"reverted_transaction_id": sig, "expired_transaction_id": sig})
}

// expiredUnseen reports whether the recorded signature provably never landed:
// its submitted execution names the last block height that could include it,
// and the chain proves that height finalized with the signature unknown.
// Anything less, a missing execution or terminal included, proves nothing.
func (h *Handler) expiredUnseen(ctx context.Context, intent gen.BillingProviderIntent, sig string) bool {
	if h.Chain == nil {
		return false
	}
	var evidence struct {
		Execution *observed.Execution `json:"execution"`
	}
	if json.Unmarshal(intent.ResultEvidence, &evidence) != nil || evidence.Execution == nil ||
		evidence.Execution.IntentID != intent.ID || evidence.Execution.Signature != sig || evidence.Execution.LastValidBlockHeight == 0 {
		return false
	}
	signature, err := solanago.SignatureFromBase58(sig)
	if err != nil {
		return false
	}
	never, err := h.Chain.NeverLanded(ctx, signature, solanaint.ChainTerminal{LastValidBlockHeight: evidence.Execution.LastValidBlockHeight})
	return err == nil && never
}

// repairFromSignature runs the renewal repair for a pull FINALIZED on-chain:
// RenewMembership (idempotent on the signature), then the next period's pull.
func (h *Handler) repairFromSignature(ctx context.Context, agreement *Agreement, intent gen.BillingProviderIntent, sig string) intents.Outcome {
	receipt, err := recurring.VerifyPullReceipt(ctx, h.Chain, &agreement.Row, sig, agreement.TokenAmount, agreement.PeriodHours, agreement.TokenDecimals, intent.ID)
	if errors.Is(err, recurring.ErrPaymentNotLanded) {
		return intents.Ambiguous("pull landed; its settlement awaits finality")
	}
	if err != nil {
		return intents.Ambiguous("pull receipt does not qualify its accepted agreement: " + err.Error())
	}
	var evidence struct {
		Execution *observed.Execution `json:"execution"`
	}
	if json.Unmarshal(intent.ResultEvidence, &evidence) != nil || evidence.Execution == nil || evidence.Execution.IntentID != intent.ID || evidence.Execution.Signature != sig {
		return intents.Parked("recorded pull has no matching submitted execution identity")
	}
	if err := h.finalizePull(ctx, agreement, receipt, evidence.Execution); err != nil {
		return intents.Ambiguous("pull landed on-chain, but settlement failed: " + err.Error())
	}
	return intents.Succeeded(map[string]any{"transaction_id": sig, "verified_existing": true, "execution": evidence.Execution,
		"solana_receipt": map[string]any{"signature": sig, "period_start": receipt.PeriodStart, "period_end": receipt.PeriodEnd,
			"mint": agreement.Row.Mint, "treasury": agreement.Row.Treasury}})
}

type sigVerdict int

const (
	sigVerdictUnknown sigVerdict = iota
	sigVerdictLanded
	sigVerdictNotLanded
)

// checkSignature reads the chain for the recorded signature at finalized
// commitment. sigVerdictLanded reports a finalized, on-chain-successful
// transaction; one only confirmed is sigVerdictUnknown. Reverted receipts
// also return their validated envelope for authoritative decline classification.
func (h *Handler) checkSignature(ctx context.Context, signature string) (*rpc.GetTransactionResult, sigVerdict) {
	return checkSolanaSignature(ctx, h.Chain, signature)
}

func checkSolanaSignature(ctx context.Context, chain solanaint.ChainReader, signature string) (*rpc.GetTransactionResult, sigVerdict) {
	if chain == nil {
		return nil, sigVerdictUnknown
	}
	sig, err := solanago.SignatureFromBase58(signature)
	if err != nil {
		return nil, sigVerdictUnknown
	}
	result, err := chain.GetFinalizedTransaction(ctx, sig)
	if err != nil || result == nil {
		return nil, sigVerdictUnknown
	}
	if result.Meta == nil || result.Transaction == nil {
		return nil, sigVerdictUnknown
	}
	tx, err := result.Transaction.GetTransaction()
	if err != nil || tx == nil || len(tx.Signatures) == 0 || !tx.Signatures[0].Equals(sig) || tx.VerifySignatures() != nil {
		return nil, sigVerdictUnknown
	}
	if result.Meta.Err != nil {
		return result, sigVerdictNotLanded // landed but REVERTED: no money moved
	}
	return result, sigVerdictLanded
}

// verifyPullMemoMatchesIntent checks that a landed pull's memo names this
// intent. OpenRails stamps the intent id before submission and the signature
// is the one recorded pre-submit, so a different or absent memo is not our
// transaction: it parks for operator triage, never auto-repaired.
func verifyPullMemoMatchesIntent(result *rpc.GetTransactionResult, intentID uuid.UUID) error {
	if result == nil || result.Transaction == nil {
		return nil
	}
	tx, err := result.Transaction.GetTransaction()
	if err != nil || tx == nil {
		return nil
	}
	return solanaint.VerifyPurchaseMemo(tx, intentID, solanaint.MemoRequired)
}
