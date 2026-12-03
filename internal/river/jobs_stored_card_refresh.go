package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// TypeAccountUpdater is the account-updater request for one stored card. It
// is billed and may mint a token at the vault, so it is a provider write: the
// intent's id is the vault's idempotency key, and a repeat inside the vault's
// 24-hour idempotency window returns the first answer.
const TypeAccountUpdater = "account_updater"

// accountUpdaterWindow is the vault's idempotency window; past it a retry
// would be a second billed request, so the intent expires instead.
const accountUpdaterWindow = 24 * time.Hour

// accountUpdaterSendMargin keeps a send clear of the window's end: the call
// and its retries take time.
const accountUpdaterSendMargin = 10 * time.Minute

// Operator findings the account updater raises.
const (
	// FindingAccountUpdaterUnauthorized: the vault refused the merchant's
	// key. Its ahead-of-renewal checks wait until the vault answers again or
	// the finding is resolved.
	FindingAccountUpdaterUnauthorized = "card.account_updater.unauthorized"
	// FindingAccountUpdateUnapplied: an answer could not be applied to the
	// card; the card is left as it was and checked again next cycle.
	FindingAccountUpdateUnapplied = "card.account_updater.unapplied"
)

// StoredCardRefreshWorker refreshes one stored card from a holder that must be
// asked. A decline queues it with Declined; the ahead-of-renewal pass without.
type StoredCardRefreshWorker struct {
	WorkerDefaults[paymentmethods.StoredCardRefreshArgs]
	DB        *db.DB
	Clock     clockwork.Clock
	Updaters  paymentmethods.AccountUpdaters
	Intents   *intents.Runner
	Lifecycle *subscriptions.SubscriptionLifecycleService
	Log       *slog.Logger
}

func (StoredCardRefreshWorker) Kind() string { return paymentmethods.KindStoredCardRefresh }

func (w *StoredCardRefreshWorker) Work(ctx context.Context, job *river.Job[paymentmethods.StoredCardRefreshArgs]) error {
	if w.DB == nil || w.Updaters == nil || w.Intents == nil || w.Lifecycle == nil {
		return errors.New("stored card refresh: not wired")
	}
	args := job.Args
	final := job.Attempt >= paymentmethods.StoredCardRefreshAttempts
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(args.MerchantID), "stored card refresh", func(ctx context.Context) error {
		err := w.refresh(ctx, args, final)
		if err != nil && args.Declined && final {
			// A declined card's customer always hears, whatever failed.
			w.Log.WarnContext(ctx, "stored card refresh: gave up; asking the customer", logx.Err(err), "payment_method_id", args.PaymentMethodID)
			return w.askUnlessReissued(ctx, args)
		}
		return err
	})
}

func (w *StoredCardRefreshWorker) refresh(ctx context.Context, args paymentmethods.StoredCardRefreshArgs, final bool) error {
	method, err := w.DB.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: args.MerchantID, ID: args.PaymentMethodID})
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if method.Status != paymentmethods.StatusActive {
		return nil
	}
	now := workerNow(w.Clock)
	if reissued, checked := args.Moot(method); reissued || checked {
		if !args.Declined {
			return nil
		}
		// Overtaken since the decline: a reissued card retries its
		// renewals; one checked without a new card asks the customer.
		if !reissued {
			return w.askUnlessReissued(ctx, args)
		}
		return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return subscriptions.WakeForReplacedMethod(ctx, w.DB.NewWithPgxTx(tx), args.MerchantID, method.ID, now, intents.NewProviderCancelScheduler(w.DB, intents.OriginSystem, "a reissued card is on the NMI schedule"))
		})
	}
	_, armed, err := w.Updaters.AccountUpdater(ctx, method)
	if err != nil {
		return fmt.Errorf("stored card refresh: resolve holder: %w", err)
	}
	if armed {
		if blocked, reason := intents.GateExecution(ctx, w.Intents.Controls, args.MerchantID, intents.OriginSystem); blocked {
			w.Log.DebugContext(ctx, "stored card refresh: provider writes are held", "payment_method_id", method.ID, "reason", reason)
			armed = false
		}
	}
	if !armed {
		if !args.Declined {
			return nil
		}
		return w.askUnlessReissued(ctx, args)
	}
	intent, err := w.request(ctx, method, args.Declined, now)
	if err != nil || !args.Declined {
		return err
	}
	// A declined card's customer is asked unless the request reissued it. A
	// request still running is waited on, never past the job's attempts.
	if !intents.OperationTerminal(intent.Status) && !final {
		return fmt.Errorf("stored card refresh: account update %s is %s", intent.ID, intent.Status)
	}
	return w.askUnlessReissued(ctx, args)
}

// request records the card's account-updater request and runs its first
// attempt. One attempted already runs on its own backoff.
func (w *StoredCardRefreshWorker) request(ctx context.Context, method gen.BillingPaymentMethod, declined bool, now time.Time) (gen.BillingProviderIntent, error) {
	ref := models.DerefStr(method.RailMethodRef)
	checked := "never"
	if method.AccountUpdaterCheckedAt != nil {
		checked = strconv.FormatInt(method.AccountUpdaterCheckedAt.UnixNano(), 10)
	}
	cause := "renewal"
	if declined {
		cause = "decline"
	}
	row, err := w.Intents.Store.Enqueue(ctx, intents.EnqueueParams{
		MerchantID:  method.MerchantID,
		Provider:    method.Custodian,
		CustodianID: method.CustodianID,
		IntentType:  TypeAccountUpdater,
		Payload:     accountUpdaterPayload{PaymentMethodID: method.ID, RailMethodRef: ref},
		// One request per card, handle, last check and day: a retried job, a
		// re-queued card or a decline beside a renewal check share it, and a
		// request that expired unanswered does not block the next day's.
		IdempotencyKey: TypeAccountUpdater + ":" + method.ID.String() + ":" + ref + ":" + checked + ":" + now.UTC().Format(time.DateOnly),
		NextAttemptAt:  now,
		ExpiresAt:      ptrTime(now.Add(accountUpdaterWindow)),
		Origin:         intents.OriginSystem,
		OriginReason:   "stored card refresh: " + cause,
		Inline:         true,
	})
	if err != nil {
		return row, err
	}
	return w.Intents.ExecuteFirstByID(ctx, row.ID)
}

// askUnlessReissued asks for a card still as the job found it; a reissue
// already woke the renewals waiting on it, and a closed card asked already.
func (w *StoredCardRefreshWorker) askUnlessReissued(ctx context.Context, args paymentmethods.StoredCardRefreshArgs) error {
	now := workerNow(w.Clock)
	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := w.DB.NewWithPgxTx(tx)
		current, err := d.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: args.MerchantID, ID: args.PaymentMethodID})
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil || current.Status != paymentmethods.StatusActive || args.Card != "" && paymentmethods.ReissueKey(current) != args.Card {
			return err
		}
		_, err = w.Lifecycle.AskForDeclinedCard(ctx, d, args.MerchantID, args.PaymentMethodID, now)
		return err
	})
}

type accountUpdaterPayload struct {
	PaymentMethodID uuid.UUID `json:"payment_method_id"`
	RailMethodRef   string    `json:"rail_method_ref"`
}

// AccountUpdaterHandler runs one account-updater request and applies its
// answer through ApplyCardLifecycle. The decline that queued a request, not
// the request, asks the customer when no new card is found.
type AccountUpdaterHandler struct {
	DB        *db.DB
	Clock     clockwork.Clock
	Updaters  paymentmethods.AccountUpdaters
	Lifecycle *subscriptions.SubscriptionLifecycleService
	Policy    intents.BackoffPolicy
	Log       *slog.Logger
}

func (h *AccountUpdaterHandler) Type() string { return TypeAccountUpdater }

func (h *AccountUpdaterHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func decodeAccountUpdaterPayload(in gen.BillingProviderIntent) (accountUpdaterPayload, error) {
	var p accountUpdaterPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil || p.PaymentMethodID == uuid.Nil || p.RailMethodRef == "" {
		return p, errors.New("account updater intent payload is incomplete")
	}
	return p, nil
}

// method is the card the intent was taken for, or ok=false when it no longer
// stands: closed, replaced, removed or given another handle.
func (h *AccountUpdaterHandler) method(ctx context.Context, p accountUpdaterPayload) (gen.BillingPaymentMethod, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingPaymentMethod{}, false, err
	}
	m, err := h.DB.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: p.PaymentMethodID})
	if db.IsNotFound(err) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	return m, m.Status == paymentmethods.StatusActive && models.DerefStr(m.RailMethodRef) == p.RailMethodRef, nil
}

func (h *AccountUpdaterHandler) CheckRelevance(ctx context.Context, in gen.BillingProviderIntent) (intents.Relevance, error) {
	p, err := decodeAccountUpdaterPayload(in)
	if err != nil {
		return intents.StillRelevant(), nil // Execute reports it
	}
	_, ok, err := h.method(ctx, p)
	if err != nil {
		return intents.Relevance{}, err
	}
	if !ok {
		return intents.SupersededBy("the card changed since the request was taken"), nil
	}
	return intents.StillRelevant(), nil
}

// Execute asks the vault once. A transient failure (timeout, throttling,
// 5xx, transport) retries on the intent's backoff under the same key until the
// vault's idempotency window closes; it never marks the card checked.
func (h *AccountUpdaterHandler) Execute(ctx context.Context, in gen.BillingProviderIntent) intents.Outcome {
	p, err := decodeAccountUpdaterPayload(in)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	// The vault holds the request's key 24 hours from its first send, which
	// is no earlier than the request (its expiry is the request plus that
	// window): past it the key is a new, billed request, so dispatch expires
	// the operation unsent. This keeps a send out of the window's last
	// minutes; the card's next request asks again.
	if in.ExpiresAt != nil && !workerNow(h.Clock).Before(in.ExpiresAt.Add(-accountUpdaterSendMargin)) {
		return intents.Terminal("the vault's idempotency window for this request has closed; nothing was sent")
	}
	m, ok, err := h.method(ctx, p)
	if err != nil {
		return intents.Retryable("load card: " + err.Error())
	}
	if !ok {
		return intents.Terminal("the card changed since the request was taken")
	}
	updater, armed, err := h.Updaters.AccountUpdater(ctx, m)
	if err != nil {
		return intents.Retryable("resolve holder: " + err.Error())
	}
	if !armed {
		return intents.Terminal("the card's holder is no longer armed for updates")
	}
	update, err := updater.Update(ctx, in.ID.String())
	switch {
	case errors.Is(err, basistheory.ErrProviderReadOnly):
		return intents.Parked("vault writes are blocked (readonly write posture)")
	case errors.Is(err, paymentmethods.ErrAccountUpdaterUnauthorized):
		return h.holdVault(ctx, m, err)
	case errors.Is(err, paymentmethods.ErrAccountUpdateRefused):
		if err := h.stamp(ctx, m); err != nil {
			return intents.Retryable("record refused account update: " + err.Error())
		}
		h.Log.WarnContext(ctx, "account updater: request refused; nothing changed", logx.Err(err), "payment_method_id", m.ID)
		return intents.Terminal(err.Error())
	case err != nil:
		return intents.Retryable(err.Error())
	}
	if _, err := findings.CloseWith(ctx, h.DB.Gen(ctx), m.MerchantID, func(q *gen.Queries) ([]uuid.UUID, error) {
		return q.ResolveStoredCardVaultHold(ctx, gen.ResolveStoredCardVaultHoldParams{MerchantID: m.MerchantID, FindingType: FindingAccountUpdaterUnauthorized, SubjectKey: m.CustodianID.String()})
	}); err != nil {
		h.Log.WarnContext(ctx, "account updater: could not resolve the vault's refused-key finding", logx.Err(err))
	}
	change, err := h.apply(ctx, in, m, update)
	if err != nil {
		// The vault answers a repeat of this key with the same result; an
		// answer that keeps failing is left for an operator.
		if in.Attempts < paymentmethods.StoredCardRefreshAttempts {
			return intents.Retryable("apply account update: " + err.Error())
		}
		return h.unapplied(ctx, m, update, err)
	}
	return intents.Succeeded(map[string]any{"result_code": update.ResultCode, "change": string(change)})
}

// apply records the answer as a card version and stamps the card checked, in
// one transaction.
func (h *AccountUpdaterHandler) apply(ctx context.Context, in gen.BillingProviderIntent, m gen.BillingPaymentMethod, update paymentmethods.AccountUpdate) (paymentmethods.CardChange, error) {
	now := workerNow(h.Clock)
	var life paymentmethods.CardLifecycle
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		if !update.Empty() {
			var err error
			life, _, err = h.Lifecycle.ApplyCardLifecycle(ctx, d, paymentmethods.CardEvent{MerchantID: m.MerchantID, PaymentMethodID: m.ID,
				Source: paymentmethods.SourceBasisTheoryUpdater, Card: update.Card, Advice: update.Advice, At: now})
			if err != nil {
				return err
			}
		}
		_, err := d.Gen(ctx).StampAccountUpdaterChecked(ctx, gen.StampAccountUpdaterCheckedParams{MerchantID: m.MerchantID, ID: m.ID, CheckedAt: now})
		return err
	})
	if err == nil && (life.Change != "" || update.ResultCode != basistheory.AUNoUpdate) {
		h.Log.InfoContext(ctx, "account updater: card answered", "payment_method_id", m.ID, "result_code", update.ResultCode, "change", life.Change)
	}
	return life.Change, err
}

func (h *AccountUpdaterHandler) stamp(ctx context.Context, m gen.BillingPaymentMethod) error {
	_, err := h.DB.Gen(ctx).StampAccountUpdaterChecked(ctx, gen.StampAccountUpdaterCheckedParams{MerchantID: m.MerchantID, ID: m.ID, CheckedAt: workerNow(h.Clock)})
	return err
}

// holdVault raises the vault's one refused-key finding; no card is marked
// checked, and the pass holds the vault's checks while the finding is open.
func (h *AccountUpdaterHandler) holdVault(ctx context.Context, m gen.BillingPaymentMethod, cause error) intents.Outcome {
	evidence, _ := json.Marshal(map[string]any{"custodian_id": m.CustodianID, "custodian": m.Custodian, "error": cause.Error()})
	action := "the card vault refused the merchant's key for the Account Updater; fix the key or its account-updater:real-time:invoke permission, then resolve this finding"
	if _, err := findings.Raise(ctx, h.DB.Gen(ctx), findings.Observation{MerchantID: m.MerchantID, FindingType: FindingAccountUpdaterUnauthorized,
		SubjectKey: m.CustodianID.String(), Status: "requires_review", RecommendedAction: &action, Evidence: evidence}); err != nil {
		return intents.Retryable("record refused vault key: " + err.Error())
	}
	h.Log.ErrorContext(ctx, "account updater: the vault refused the merchant's key; its checks are held", logx.Err(cause), "custodian_id", m.CustodianID)
	return intents.Terminal(cause.Error())
}

// unapplied gives up on an answer that cannot be applied: the card is marked
// checked so the pass waits for its next cycle, and an operator is told.
func (h *AccountUpdaterHandler) unapplied(ctx context.Context, m gen.BillingPaymentMethod, update paymentmethods.AccountUpdate, cause error) intents.Outcome {
	evidence, _ := json.Marshal(map[string]any{"payment_method_id": m.ID, "result_code": update.ResultCode, "error": cause.Error()})
	action := "the card vault reported a change to this card that could not be applied; review the card and its vault token"
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.StampAccountUpdaterChecked(ctx, gen.StampAccountUpdaterCheckedParams{MerchantID: m.MerchantID, ID: m.ID, CheckedAt: workerNow(h.Clock)}); err != nil {
			return err
		}
		_, err := findings.Raise(ctx, q, findings.Observation{MerchantID: m.MerchantID, FindingType: FindingAccountUpdateUnapplied,
			SubjectKey: m.ID.String(), Status: "requires_review", RecommendedAction: &action, Evidence: evidence})
		return err
	})
	if err != nil {
		return intents.Retryable("record unapplied account update: " + err.Error())
	}
	h.Log.ErrorContext(ctx, "account updater: answer could not be applied; operator finding raised", logx.Err(cause), "payment_method_id", m.ID)
	return intents.Terminal("unapplied: " + cause.Error())
}

// Verify never runs: every failure above is retryable under the vault's
// idempotency key.
func (h *AccountUpdaterHandler) Verify(context.Context, gen.BillingProviderIntent) intents.Outcome {
	return intents.Retryable("account updater requests repeat under their idempotency key")
}

const KindStoredCardRefreshDue = "openrails.stored_card_refresh_due"

const (
	// storedCardBatch is one page of each kind of due check: cards marked for
	// a look and planned checks are read side by side, so neither starves the
	// other.
	storedCardBatch = 500
	// storedCardPassBudget bounds one pass: it opens no page past it, and the
	// next pass reads what is left.
	storedCardPassBudget = 10 * time.Minute
	// storedCardJitter spreads one pass's requests over the hour after it.
	storedCardJitter = time.Hour
	// storedCardReplan is when a card queued for a refresh is looked at again:
	// checked by then it waits for its next renewal, otherwise it is queued
	// again while its window lasts.
	storedCardReplan = 24 * time.Hour
	// storedCardVaultRetry postpones a vault whose configuration could not be
	// read, or whose writes are held.
	storedCardVaultRetry = time.Hour
)

// StoredCardRefreshDueWorker queues a refresh for each card an armed vault
// holds whose next renewal is inside the vault's lookahead and that was not
// checked for it. It reads only billing.stored_card_checks: a subscription's
// period, status or card change marks its card, and a look either plans the
// card's next check, queues it, or drops it until its renewals change again.
// A change of a vault's card settings marks every card it holds that a live
// subscription renews on (SettingsFollowWorker). A vault that provisions
// network tokens gives each renewing card it looks at that has none its token.
type StoredCardRefreshDueWorker struct {
	DB        *db.DB
	Clock     clockwork.Clock
	Merchants func() *merchants.Service
	// Posture holds a merchant's checks while its provider writes are held.
	Posture intents.ModeView
	// Tokens provisions a renewing card's network token.
	Tokens paymentmethods.NetworkTokens
	Log    *slog.Logger
}

// Pass looks at the due checks. Each round reads a page of marked cards and a
// page of planned checks, so neither starves the other, until both run short
// or the budget is spent.
func (w StoredCardRefreshDueWorker) Pass(ctx context.Context) error {
	if w.DB == nil || w.Merchants == nil || w.Merchants() == nil {
		return errors.New("stored card refresh pass: DB and merchant configuration are required")
	}
	logger := w.Log.With("worker", KindStoredCardRefreshDue)
	now := workerNow(w.Clock)
	q := w.DB.GenDirectory()
	failed := map[uuid.UUID]bool{}
	var after gen.ListPlannedStoredCardChecksParams
	queued, looked := 0, 0
	markedDone, plannedDone := false, false
	var passErr error
	for !(markedDone && plannedDone) && workerNow(w.Clock).Sub(now) < storedCardPassBudget {
		var page []dueCheck
		if !markedDone {
			skip := make([]uuid.UUID, 0, len(failed))
			for id := range failed {
				skip = append(skip, id)
			}
			rows, err := q.ListMarkedStoredCardChecks(ctx, gen.ListMarkedStoredCardChecksParams{SkipMerchantIds: skip, RowLimit: storedCardBatch})
			if err != nil {
				return errors.Join(passErr, fmt.Errorf("stored card refresh pass: list marked cards: %w", err))
			}
			markedDone = len(rows) < storedCardBatch
			for _, row := range rows {
				page = append(page, dueCheck{row.MerchantID, row.PaymentMethodID})
			}
		}
		if !plannedDone {
			params := after
			params.Now, params.RowLimit = now, storedCardBatch
			rows, err := q.ListPlannedStoredCardChecks(ctx, params)
			if err != nil {
				return errors.Join(passErr, fmt.Errorf("stored card refresh pass: list planned checks: %w", err))
			}
			plannedDone = len(rows) < storedCardBatch
			for _, row := range rows {
				page = append(page, dueCheck{row.MerchantID, row.PaymentMethodID})
				after.AfterDueAt, after.AfterMerchantID, after.AfterPaymentMethodID = row.DueAt, row.MerchantID, row.PaymentMethodID
			}
		}
		looked += len(page)
		n, err := w.lookAt(ctx, page, now, failed)
		queued += n
		passErr = errors.Join(passErr, err)
	}
	if queued > 0 {
		logger.InfoContext(ctx, "stored card refresh pass: refreshes queued", "checks", looked, "queued", queued)
	}
	return errors.Join(passErr, w.expiringCards(ctx, now))
}

// expiringCards asks the member of each active subscription renewing within
// subscriptions.CardExpiringNotice whose card expires before the renewal for
// another card, once per paid period: the updaters (the vault's ahead of the
// renewal, the provider's own) have had their turn by then. Work is the
// week's renewals on expiring cards.
func (w StoredCardRefreshDueWorker) expiringCards(ctx context.Context, now time.Time) error {
	lc := subscriptions.NewSubscriptionLifecycleService(w.DB, nil, nil, nil, nil, nil, nil, w.Clock)
	horizon := now.Add(subscriptions.CardExpiringNotice)
	var errs error
	after := uuid.Nil
	for {
		page, err := w.DB.GenDirectory().ListExpiringCardMerchants(ctx, gen.ListExpiringCardMerchantsParams{Now: now, Horizon: horizon, AfterMerchantID: after, MerchantLimit: storedCardBatch})
		if err != nil {
			return errors.Join(errs, fmt.Errorf("expiring cards: list merchants: %w", err))
		}
		for _, mid := range page {
			errs = errors.Join(errs, w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "expiring cards", func(ctx context.Context) error {
				return w.askExpiring(ctx, lc, mid, now, horizon)
			}))
		}
		if len(page) < storedCardBatch {
			return errs
		}
		after = page[len(page)-1]
	}
}

// askExpiring asks for a card on each of one merchant's renewals the
// expiring-card scan finds.
func (w StoredCardRefreshDueWorker) askExpiring(ctx context.Context, lc *subscriptions.SubscriptionLifecycleService, mid uuid.UUID, now, horizon time.Time) error {
	after := uuid.Nil
	for {
		ids, err := w.DB.Gen(ctx).ListExpiringCardRenewals(ctx, gen.ListExpiringCardRenewalsParams{MerchantID: mid, Now: now, Horizon: horizon, AfterID: after, RowLimit: storedCardBatch})
		if err != nil {
			return fmt.Errorf("expiring cards: list renewals: %w", err)
		}
		for _, id := range ids {
			if err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := lc.AskForExpiringCard(ctx, w.DB.NewWithPgxTx(tx), id, now)
				return err
			}); err != nil {
				return fmt.Errorf("expiring cards: %s: %w", id, err)
			}
		}
		if len(ids) < storedCardBatch {
			return nil
		}
		after = ids[len(ids)-1]
	}
}

// dueCheck is one card due for a look.
type dueCheck struct{ merchant, card uuid.UUID }

// lookAt looks at one page of due checks, merchant by merchant. A merchant
// that fails is recorded in failed and skipped for the rest of the pass.
func (w StoredCardRefreshDueWorker) lookAt(ctx context.Context, due []dueCheck, now time.Time, failed map[uuid.UUID]bool) (int, error) {
	logger := w.Log.With("worker", KindStoredCardRefreshDue)
	var order []uuid.UUID
	cards := map[uuid.UUID][]uuid.UUID{}
	for _, check := range due {
		if failed[check.merchant] {
			continue
		}
		if _, seen := cards[check.merchant]; !seen {
			order = append(order, check.merchant)
		}
		cards[check.merchant] = append(cards[check.merchant], check.card)
	}
	queued := 0
	var passErr error
	for _, mid := range order {
		err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "stored card refresh pass", func(ctx context.Context) error {
			n, err := w.lookAtMerchant(ctx, mid, cards[mid], now)
			queued += n
			return err
		})
		if err != nil {
			failed[mid] = true
			logger.ErrorContext(ctx, "stored card refresh pass: merchant failed; continuing", logx.Err(err), "merchant_id", mid)
			passErr = errors.Join(passErr, err)
		}
	}
	return queued, passErr
}

// vaultPlan is what one pass knows about a vault.
type vaultPlan struct {
	// armed: its account updater; networkTokens: it provisions them.
	armed, networkTokens bool
	window               time.Duration
	// retryAt postpones the vault's checks: unreadable configuration, held
	// writes or a refused key.
	retryAt *time.Time
}

func (w StoredCardRefreshDueWorker) vault(ctx context.Context, mid, custodianID uuid.UUID, now time.Time) vaultPlan {
	logger := w.Log.With("merchant_id", mid, "custodian_id", custodianID)
	later := func(d time.Duration) vaultPlan { at := now.Add(d); return vaultPlan{retryAt: &at} }
	if w.Posture != nil {
		if blocked, _ := intents.GateExecution(ctx, w.Posture, mid, intents.OriginSystem); blocked {
			return later(storedCardVaultRetry)
		}
	}
	custody, err := w.Merchants().BasisTheoryCustodianConfig(ctx, billing.MerchantID(mid), custodianID)
	switch {
	case errors.Is(err, merchants.ErrCustodianNotDeclared) || errors.Is(err, merchants.ErrPlatformVaultUnavailable):
		return vaultPlan{}
	case err != nil:
		logger.WarnContext(ctx, "stored card refresh pass: vault configuration unreadable; retrying later", logx.Err(err))
		return later(storedCardVaultRetry)
	case !custody.AccountUpdater && !custody.NetworkTokens:
		return vaultPlan{}
	}
	held, err := w.DB.Gen(ctx).StoredCardVaultHeld(ctx, gen.StoredCardVaultHeldParams{MerchantID: mid, FindingType: FindingAccountUpdaterUnauthorized, SubjectKey: custodianID.String()})
	if err != nil || held {
		return later(storedCardReplan)
	}
	days := custody.AccountUpdaterLookaheadDays
	if days <= 0 {
		days = custodians.DefaultAccountUpdaterLookaheadDays
	}
	return vaultPlan{armed: custody.AccountUpdater, networkTokens: custody.NetworkTokens, window: time.Duration(days) * 24 * time.Hour}
}

func (w StoredCardRefreshDueWorker) lookAtMerchant(ctx context.Context, mid uuid.UUID, ids []uuid.UUID, now time.Time) (int, error) {
	q := w.DB.Gen(ctx)
	vaults := map[uuid.UUID]vaultPlan{}
	drop := func(id uuid.UUID) error {
		_, err := q.DeleteStoredCardCheck(ctx, gen.DeleteStoredCardCheckParams{MerchantID: mid, PaymentMethodID: id})
		return err
	}
	plan := func(id uuid.UUID, at time.Time) error {
		_, err := q.PlanStoredCardCheck(ctx, gen.PlanStoredCardCheckParams{MerchantID: mid, PaymentMethodID: id, DueAt: at})
		return err
	}
	queued := 0
	for _, id := range ids {
		m, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid, ID: id})
		if db.IsNotFound(err) {
			continue // the check went with the card
		}
		if err != nil {
			return queued, err
		}
		if m.Status != paymentmethods.StatusActive {
			if err := drop(id); err != nil {
				return queued, err
			}
			continue
		}
		v, seen := vaults[m.CustodianID]
		if !seen {
			v = w.vault(ctx, mid, m.CustodianID, now)
			vaults[m.CustodianID] = v
		}
		if v.retryAt != nil {
			if err := plan(id, *v.retryAt); err != nil {
				return queued, err
			}
			continue
		}
		renewals, err := q.StoredCardNextRenewal(ctx, gen.StoredCardNextRenewalParams{MerchantID: mid, PaymentMethodID: id})
		if err != nil {
			return queued, err
		}
		if len(renewals) > 0 && v.networkTokens && m.NetworkTokenID == nil {
			w.provisionNetworkToken(ctx, m, now)
		}
		if !v.armed || !paymentmethods.AsksForUpdates(m) || len(renewals) == 0 {
			// Unarmed or paying nothing: the next renewal change marks it again.
			if err := drop(id); err != nil {
				return queued, err
			}
			continue
		}
		opens := renewals[0].Add(-v.window)
		switch {
		case opens.After(now):
			err = plan(id, opens)
		case m.AccountUpdaterCheckedAt != nil && !m.AccountUpdaterCheckedAt.Before(opens):
			err = drop(id) // checked for this renewal
		default:
			err = w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				args := paymentmethods.StoredCardRefreshFor(m, false, "")
				opts := args.InsertOpts()
				opts.ScheduledAt = now.Add(jitter(id))
				if _, err := w.DB.InsertRiverJobTx(ctx, tx, args, &opts); err != nil {
					return err
				}
				_, err := gen.New(tx).PlanStoredCardCheck(ctx, gen.PlanStoredCardCheckParams{MerchantID: mid, PaymentMethodID: id, DueAt: now.Add(storedCardReplan)})
				return err
			})
			if err == nil {
				queued++
			}
		}
		if err != nil {
			return queued, err
		}
	}
	return queued, nil
}

// provisionNetworkToken gives a renewing card its network token when its
// vault provisions them; never load-bearing, so a failure only warns and the
// card's next look asks again.
func (w StoredCardRefreshDueWorker) provisionNetworkToken(ctx context.Context, m gen.BillingPaymentMethod, now time.Time) {
	if w.Tokens == nil {
		return
	}
	card, ok, err := w.Tokens.NetworkToken(ctx, m, "network-token:"+m.ID.String()+":"+models.DerefStr(m.RailMethodRef))
	if err == nil && ok {
		err = w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := paymentmethods.ApplyCardLifecycle(ctx, gen.New(tx), paymentmethods.CardEvent{MerchantID: m.MerchantID, PaymentMethodID: m.ID,
				Source: paymentmethods.SourceNetworkToken, Card: card, At: now})
			return err
		})
	}
	if err != nil {
		w.Log.WarnContext(ctx, "stored card refresh pass: network token not provisioned; the card is charged as before", logx.Err(err), "payment_method_id", m.ID)
	}
}

// jitter spreads a pass's requests over storedCardJitter, the same offset for
// a card every time.
func jitter(id uuid.UUID) time.Duration {
	h := fnv.New64a()
	_, _ = h.Write(id[:])
	return time.Duration(h.Sum64() % uint64(storedCardJitter))
}

func ptrTime(t time.Time) *time.Time { return &t }
