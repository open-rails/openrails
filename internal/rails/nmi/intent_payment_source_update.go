package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// intents.TypeNMIPaymentSourceUpdate is the durable NMI payment-source swap:
// repointing a recurring subscription's billing at a different customer vault.
// NMIPaymentSourceUpdateHandler implements the effectively-once swap:
//
//   - relevance: applicable while the subscription still rebills (active/
//     past_due) and still points at the intent's old (or already new) payment
//     method; a later swap that moved the row elsewhere supersedes it.
//   - provider account: before any provider traffic, the subscription, the
//     intent's PSP, the frozen target PSP and the target method's current PSP
//     must be one account, re-read under the target's shared row lock
//     (serialized against custody remap). A mismatch is terminal with evidence
//     code psp_mismatch: never sent, never retried.
//   - execute: read the recurring record first; already billing the new vault
//     is success. Otherwise send the update, an absolute set
//     (customer_vault_id=<new>) that is safe to re-send. intents.Ambiguous outcomes go
//     to the verifier; clean rejections are terminal (no background re-push).
//   - verify: the record's current vault decides: new = done (finalize local),
//     old = not executed (executor re-sends), gone or neither = terminal with
//     a repair note (never stomp out-of-band provider state).
//   - finalize: local commits only after the provider is confirmed; the intent
//     row is the durable source of truth for repairing any crash in between.
type NMIPaymentSourceUpdateHandler struct {
	DB *db.DB
	// Resolver arms the subscription merchant's NMI client from the armed
	// rail state at drain time.
	Resolver NMIClientResolver
	Clock    clockwork.Clock
	Policy   intents.BackoffPolicy
}

func NewNMIPaymentSourceUpdateHandler(d *db.DB, resolver NMIClientResolver, clock clockwork.Clock) *NMIPaymentSourceUpdateHandler {
	return &NMIPaymentSourceUpdateHandler{DB: d, Resolver: resolver, Clock: clock, Policy: intents.DefaultBackoff}
}

func (h *NMIPaymentSourceUpdateHandler) Type() string { return intents.TypeNMIPaymentSourceUpdate }
func (h *NMIPaymentSourceUpdateHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

// Card retention and deletion use the confirmed vault when the mirror is older.
func (*NMIPaymentSourceUpdateHandler) PrunePolicy() (keepPayload, keepEvidence bool) {
	return false, true
}

func (h *NMIPaymentSourceUpdateHandler) now() time.Time { return timeutil.FirstClock(h.Clock).Now() }

func decodeNMIPaymentSourceUpdatePayload(intent gen.BillingAction) (intents.NMIPaymentSourceUpdatePayload, error) {
	var p intents.NMIPaymentSourceUpdatePayload
	if len(intent.Payload) == 0 {
		return p, errors.New("nmi payment source update intent has no payload")
	}
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return p, fmt.Errorf("decode nmi payment source update payload: %w", err)
	}
	// A zero id in the frozen payload fails closed exactly like a missing one:
	// it can never be compared to a live PSP, so it must not reach the seam.
	if p.NewPaymentMethodID == uuid.Nil || strings.TrimSpace(p.NewRailCustomerRef) == "" || p.NewPspID == uuid.Nil {
		return p, errors.New("nmi payment source update payload is incomplete")
	}
	if p.OldPaymentMethodID != nil && *p.OldPaymentMethodID == uuid.Nil {
		return p, errors.New("nmi payment source update payload carries a zero old payment method id")
	}
	return p, nil
}

// CheckRelevance: the swap applies while the subscription still rebills and
// still points at the intent's old (or already new) payment method; a swap
// that follows the default also needs the target still to be the default. A
// row moved to a THIRD method means a newer swap won — superseded, never
// re-fought.
func (h *NMIPaymentSourceUpdateHandler) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	p, err := decodeNMIPaymentSourceUpdatePayload(intent)
	if err != nil {
		return intents.StillRelevant(), nil // Execute reports the terminal payload error
	}
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription row no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if sub.CancelAtPeriodEnd || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) {
		return intents.SupersededBy(fmt.Sprintf("subscription no longer rebilling (status=%s, cancel_at_period_end=%t); payment-source update moot", sub.Status, sub.CancelAtPeriodEnd)), nil
	}
	cur := sub.PaymentMethodID
	if p.Follow {
		if cur != nil && (p.OldPaymentMethodID == nil || *cur != *p.OldPaymentMethodID) {
			return intents.SupersededBy(fmt.Sprintf("subscription now has its own payment method %s; a newer update won", cur)), nil
		}
		following := *sub
		following.PaymentMethodID = nil
		def, err := subscriptions.PaymentMethodOf(ctx, h.DB.Gen(ctx), &following)
		if err != nil {
			return intents.Relevance{}, err
		}
		if def == nil || *def != p.NewPaymentMethodID {
			return intents.SupersededBy("the customer's default card changed; a newer update won"), nil
		}
		return intents.StillRelevant(), nil
	}
	switch {
	case cur == nil:
		return intents.StillRelevant(), nil
	case *cur == p.NewPaymentMethodID:
		return intents.StillRelevant(), nil // finalize done or pending; Execute/Verify confirm the provider side
	case p.OldPaymentMethodID != nil && *cur == *p.OldPaymentMethodID:
		return intents.StillRelevant(), nil
	default:
		return intents.SupersededBy(fmt.Sprintf("subscription now bills payment method %s (neither this swap's old nor new); a newer update won", cur)), nil
	}
}

func (h *NMIPaymentSourceUpdateHandler) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	p, err := decodeNMIPaymentSourceUpdatePayload(intent)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	pin, refused, err := h.pinProviderAccount(ctx, intent, p)
	if err != nil {
		return intents.Retryable("pin provider account: " + err.Error())
	}
	if refused != nil {
		return *refused
	}
	sub, newRailCustomerRef := pin.sub, pin.newRailCustomerRef
	psid := strings.TrimSpace(sub.RailSubscriptionID)
	if psid == "" {
		return intents.Terminal("subscription has no rail subscription id; nothing exists at the provider to repoint")
	}
	client, outcome, ok := h.resolveClient(ctx, intent, sub)
	if !ok {
		return outcome
	}
	if client.ReadOnly {
		return intents.Parked("nmi client is read-only (readonly write posture)")
	}

	// Read-first: already billing the new vault IS success (a prior attempt's
	// write landed, or an interrupted finalize) — zero provider writes.
	readAt := h.now()
	remote, found, err := client.GetSubscription(ctx, psid)
	if err != nil {
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			return nmiAuthDenialOutcome(intent, "provider read before update", err)
		}
		return intents.Retryable("provider read before update failed: " + err.Error())
	}
	if !found {
		return intents.Terminal(fmt.Sprintf("recurring record %s gone at provider (canceled/tombstoned); payment-source update cannot apply — repair: subscription lifecycle owns this, no local change made", psid))
	}
	if strings.TrimSpace(remote.CustomerVaultID) == newRailCustomerRef {
		if err := h.finalize(ctx, intent, p, remote, readAt); err != nil {
			return intents.Ambiguous("provider already bills the new vault, but local finalize failed: " + err.Error())
		}
		return intents.Succeeded(map[string]any{"verified_already_pointing": true, "rail_subscription_id": psid, "new_vault_id": newRailCustomerRef})
	}

	if err := client.UpdateSubscriptionPaymentSource(ctx, psid, newRailCustomerRef); err != nil {
		return h.writeErrorOutcome(ctx, intent, p, remote.CustomerVaultID, err)
	}

	readAt = h.now()
	back, found, err := client.GetSubscription(ctx, psid)
	if err != nil {
		return intents.Ambiguous("updated at provider; read-back failed: " + err.Error())
	}
	if !found {
		return intents.Ambiguous(fmt.Sprintf("updated at provider; read-back found recurring record %s gone", psid))
	}
	if got := strings.TrimSpace(back.CustomerVaultID); got != newRailCustomerRef {
		return intents.Ambiguous(fmt.Sprintf("updated at provider; read-back reports vault %s, expected %s", got, newRailCustomerRef))
	}
	if err := h.finalize(ctx, intent, p, back, readAt); err != nil {
		// The provider update DID happen; the verifier retries finalize (its
		// read will see the new vault).
		return intents.Ambiguous("updated at provider, but local finalize failed: " + err.Error())
	}
	return intents.Succeeded(map[string]any{
		"updated":              true,
		"rail_subscription_id": psid,
		"new_vault_id":         newRailCustomerRef,
		"old_vault_id":         p.OldRailCustomerRef,
	})
}

func (h *NMIPaymentSourceUpdateHandler) writeErrorOutcome(ctx context.Context, intent gen.BillingAction, p intents.NMIPaymentSourceUpdatePayload, currentVault string, err error) intents.Outcome {
	switch classifyNMIWriteError(err, nmiWriteReadOnly|nmiWriteCredentialsRejected|nmiWriteNotDispatched|nmiWriteTransportAmbiguous) {
	case nmiWriteReadOnly:
		return intents.Parked("nmi provider writes blocked (readonly write posture)")
	case nmiWriteCredentialsRejected:
		return nmiAuthDenialOutcome(intent, "payment-source update", err)
	case nmiWriteNotDispatched:
		return intents.Retryable("payment-source update not dispatched: " + err.Error())
	case nmiWriteTransportAmbiguous:
		// The update MAY have landed; the verifier resolves via reads.
		return intents.Ambiguous("payment-source update outcome unknown: " + err.Error())
	default:
		// A clean rejection leaves the schedule on the old card NMI was
		// just read billing. While the subscription still follows this
		// swap's default, that card becomes its own before the terminal
		// error is reported.
		old := strings.TrimSpace(p.OldRailCustomerRef)
		if p.Follow && p.OldPaymentMethodID != nil && *p.OldPaymentMethodID != p.NewPaymentMethodID && old != "" && strings.TrimSpace(currentVault) == old {
			if err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				d := h.DB.NewWithPgxTx(tx)
				repo := subscriptions.NewSubscriptionRepo(d)
				sub, err := repo.GetByIDForUpdate(ctx, *intent.SubscriptionID)
				if err != nil {
					return err
				}
				if sub.PaymentMethodID != nil {
					return nil
				}
				def, err := subscriptions.PaymentMethodOf(ctx, d.Gen(ctx), sub)
				if err != nil || def == nil || *def != p.NewPaymentMethodID {
					return err
				}
				now := h.now()
				q := d.Gen(ctx)
				by := subscriptionlog.By(ctx, "")
				factAt := now.UTC()
				if facts, ferr := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
					MerchantID:      sub.MerchantID,
					SubscriptionIds: []uuid.UUID{sub.ID},
				}); ferr == nil {
					for i := range facts {
						if facts[i].FactType == subscriptionlog.FactProviderTermsObserved {
							continue
						}
						if !facts[i].EffectiveAt.UTC().Before(factAt) {
							factAt = facts[i].EffectiveAt.UTC().Add(time.Microsecond)
						}
					}
				}
				if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
					MerchantID:      sub.MerchantID,
					SubscriptionID:  sub.ID,
					FactType:        subscriptionlog.FactPaymentMethodUpdated,
					EffectiveAt:     factAt,
					ObservedAt:      now.UTC(),
					DedupeKey:       "nmi_pm_swap_keep_old:" + intent.ID.String() + ":" + uuidutil.NewV7().String(),
					Source:          "system",
					PaymentMethodID: p.OldPaymentMethodID,
					Payload: map[string]any{
						"payment_method_id": p.OldPaymentMethodID,
						"replaced":          false,
					},
				}); err != nil {
					return err
				}
				reprojNow := now.UTC()
				if factAt.After(reprojNow) {
					reprojNow = factAt
				}
				_, err = subscriptions.ReprojectEngine(ctx, d, sub, reprojNow, by, subscriptionlog.WithSkipVerification())
				return err
			}); err != nil {
				return intents.Retryable("keep subscription on its old payment method: " + err.Error())
			}
		}
		return intents.TerminalWithEvidence("payment-source update rejected cleanly: "+err.Error(), map[string]any{"code": intents.EvidenceCodeProviderRefused})
	}
}

// Verify resolves an ambiguous swap via the recurring record's CURRENT vault:
// new ⇒ the update landed (finalize local, done); old ⇒ it verifiably did not
// (the executor re-sends); record gone or a vault matching neither ⇒ terminal
// with a repair note — the verifier never writes provider state.
func (h *NMIPaymentSourceUpdateHandler) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	p, err := decodeNMIPaymentSourceUpdatePayload(intent)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	pin, refused, err := h.pinProviderAccount(ctx, intent, p)
	if err != nil {
		return intents.Ambiguous("pin provider account: " + err.Error())
	}
	if refused != nil {
		return *refused
	}
	sub, newRailCustomerRef := pin.sub, pin.newRailCustomerRef
	psid := strings.TrimSpace(sub.RailSubscriptionID)
	if psid == "" {
		return intents.Terminal("subscription has no rail subscription id; nothing exists at the provider to verify")
	}
	client, _, ok := h.resolveClient(ctx, intent, sub)
	if !ok {
		return intents.Ambiguous(fmt.Sprintf("nmi client not configured for provider %q; cannot verify", intent.Rail))
	}
	readAt := h.now()
	remote, found, err := client.GetSubscription(ctx, psid)
	if err != nil {
		return intents.Ambiguous("provider read failed: " + err.Error())
	}
	if !found {
		return intents.Terminal(fmt.Sprintf("recurring record %s gone at provider (canceled/tombstoned) while a payment-source update was unresolved — repair: subscription lifecycle owns this, local payment-method link left untouched", psid))
	}
	cur := strings.TrimSpace(remote.CustomerVaultID)
	switch {
	case cur == newRailCustomerRef:
		if err := h.finalize(ctx, intent, p, remote, readAt); err != nil {
			return intents.Ambiguous("verified new vault at provider, but local finalize failed: " + err.Error())
		}
		return intents.Succeeded(map[string]any{"verified_new_vault": true, "rail_subscription_id": psid, "new_vault_id": newRailCustomerRef})
	case strings.TrimSpace(p.OldRailCustomerRef) != "" && cur == strings.TrimSpace(p.OldRailCustomerRef):
		return intents.Retryable("provider still bills the old vault; update verified not executed")
	case strings.TrimSpace(p.OldRailCustomerRef) == "":
		// Old side unknown locally (legacy row without a payment-method link):
		// any non-new vault means the update did not land — re-execute.
		return intents.Retryable(fmt.Sprintf("provider bills vault %s, not the requested one; update verified not executed", cur))
	default:
		return intents.TerminalWithEvidence(
			fmt.Sprintf("provider bills vault %s — neither this swap's old (%s) nor new (%s); out-of-band change, not overwriting — repair: re-issue the swap if still wanted", cur, p.OldRailCustomerRef, newRailCustomerRef),
			map[string]any{"provider_vault_id": cur, "old_vault_id": p.OldRailCustomerRef, "new_vault_id": newRailCustomerRef, "rail_subscription_id": psid},
		)
	}
}

func (h *NMIPaymentSourceUpdateHandler) loadSubscription(ctx context.Context, intent gen.BillingAction) (*models.Subscription, error) {
	if intent.SubscriptionID == nil {
		return nil, errors.New("intent has no subscription_id")
	}
	return subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, *intent.SubscriptionID)
}

// resolveClient resolves the account-aware NMI client for the subscription
// (rows pinned to a PSP resolve by account key). ok=false carries the intents.Parked
// outcome to return.
func (h *NMIPaymentSourceUpdateHandler) resolveClient(ctx context.Context, intent gen.BillingAction, sub *models.Subscription) (*nmiint.NMIClient, intents.Outcome, bool) {
	if sub == nil {
		return nil, intents.ParkedOn(fmt.Sprintf("resolve nmi client for provider %q: subscription is nil", intent.Rail), errors.New("subscription is nil")), false
	}
	if h.Resolver == nil {
		return nil, intents.ParkedOn(fmt.Sprintf("resolve nmi client for provider %q: nmi client resolver is not configured", intent.Rail), errors.New("nmi client resolver is not configured")), false
	}
	client, ok, err := h.Resolver.ResolveNMIClient(ctx, sub.MerchantID, &sub.PspID)
	if err != nil {
		return nil, intents.ParkedOn(fmt.Sprintf("resolve nmi client for provider %q: %v", intent.Rail, err), err), false
	}
	if !ok {
		return nil, intents.Parked(fmt.Sprintf("nmi rail is not armed for PSP %q", strings.ToLower(string(sub.Rail)))), false
	}
	return client, intents.Outcome{}, true
}

// providerAccountPin is what Execute/Verify may touch the provider with: the
// subscription and the target vault ref, both re-read under the target
// instrument's shared row lock with the same-PSP invariant established.
type providerAccountPin struct {
	sub                *models.Subscription
	newRailCustomerRef string
}

// pinProviderAccount re-establishes the same-PSP invariant where provider
// traffic is sent. Under FOR SHARE on the target method (conflicting with the
// custody remap's FOR UPDATE, so the two serialize) it re-reads the
// subscription and target, refuses pending or completed erasure, and requires
//
//	subscription.psp_id == intent.psp_id == payload.new_psp_id == target.psp_id
//
// refused carries the terminal outcome (psp_mismatch evidence, or a target
// with no vault ref); err is a read failure the caller classifies. A target
// row deleted after a provider write may have landed is backstopped by the
// frozen payload: its PSP was proven at enqueue, so the swap still converges.
func (h *NMIPaymentSourceUpdateHandler) pinProviderAccount(ctx context.Context, intent gen.BillingAction, p intents.NMIPaymentSourceUpdatePayload) (pin providerAccountPin, refused *intents.Outcome, err error) {
	if intent.SubscriptionID == nil || *intent.SubscriptionID == uuid.Nil {
		return pin, ptr(intents.Terminal("intent has no subscription_id")), nil
	}
	if intent.PspID == nil || *intent.PspID == uuid.Nil {
		return pin, ptr(intents.Terminal("intent is not addressed to a PSP; the provider-account invariant cannot be established")), nil
	}
	if intent.MerchantID == uuid.Nil {
		return pin, ptr(intents.Terminal("intent has no merchant_id; the provider-account invariant cannot be established")), nil
	}
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		currentTargetPSP, targetFound := p.NewPspID, true
		ref := strings.TrimSpace(p.NewRailCustomerRef)
		locked, lerr := gen.New(tx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{
			MerchantID: intent.MerchantID, ID: p.NewPaymentMethodID,
		})
		switch {
		case lerr == nil:
			currentTargetPSP = derefUUID(locked.PspID)
			if ref = strings.TrimSpace(models.DerefStr(locked.RailCustomerRef)); ref == "" {
				refused = ptr(intents.Terminal("target payment method has no rail customer ref; cannot repoint billing"))
				return nil
			}
		case errors.Is(lerr, pgx.ErrNoRows):
			targetFound = false
		default:
			return fmt.Errorf("lock target payment method: %w", lerr)
		}
		sub, serr := subscriptions.NewSubscriptionRepo(h.DB.NewWithPgxTx(tx)).GetByID(ctx, *intent.SubscriptionID)
		if serr != nil {
			return fmt.Errorf("load subscription: %w", serr)
		}
		if sub.PspID != *intent.PspID || *intent.PspID != p.NewPspID || p.NewPspID != currentTargetPSP {
			refused = ptr(intents.TerminalWithEvidence(
				fmt.Sprintf("provider-account invariant violated: subscription PSP %s, intent PSP %s, target method PSP %s at enqueue / %s now — a cross-PSP payment-source update is never sent; repair: card re-entry on the subscription's active provider account",
					sub.PspID, *intent.PspID, p.NewPspID, currentTargetPSP),
				map[string]any{
					"code":                  intents.EvidenceCodePSPMismatch,
					"subscription_psp_id":   sub.PspID.String(),
					"intent_psp_id":         intent.PspID.String(),
					"target_psp_id_frozen":  p.NewPspID.String(),
					"target_psp_id_current": currentTargetPSP.String(),
					"target_method_found":   targetFound,
				}))
			return nil
		}
		if targetFound && locked.Custodian != models.CustodianNMI {
			refused = ptr(intents.TerminalWithEvidence(subscriptions.ErrPaymentMethodNotPSPVaulted.Error(), map[string]any{"code": string(subscriptions.ErrPaymentMethodNotPSPVaulted.Code)}))
			return nil
		}
		if targetFound && (locked.ErasureOperationID != nil || locked.ErasedAt != nil) {
			refused = ptr(intents.Terminal("target payment method is being removed or has been erased"))
			return nil
		}
		pin = providerAccountPin{sub: sub, newRailCustomerRef: ref}
		return nil
	})
	return pin, refused, err
}

// finalize points the local subscription at the new payment method (its own
// card, or none to follow the default) and records the vault NMI was read
// billing as an action observation of the schedule mirror — only ever called
// AFTER the provider side is confirmed. Idempotent; a subscription row gone
// out-of-band leaves nothing to finalize. Customer-origin swaps may resume
// dunning; staff swaps preserve it. The recurring mandate moves with it,
// citing the new card's recurring lineage, else the verification the swap
// carries.
func (h *NMIPaymentSourceUpdateHandler) finalize(ctx context.Context, intent gen.BillingAction, p intents.NMIPaymentSourceUpdatePayload, read nmiint.V5Subscription, readAt time.Time) error {
	return h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		repo := subscriptions.NewSubscriptionRepo(h.DB.NewWithPgxTx(tx))
		sub, err := repo.GetByIDForUpdate(ctx, *intent.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				return nil
			}
			return err
		}
		if reconcile.IsMirrorableSubscription(sub) && sub.PspID != uuid.Nil {
			if err := reconcile.MirrorProviderSchedule(ctx, q, sub.MerchantID, sub.PspID, reconcile.ProviderNMI, *nmiTerms(read, true, readAt), readAt, reconcile.ObservationSourceAction, nil); err != nil {
				return err
			}
			if err := q.RecordVerifiedNMIScheduleVault(ctx, gen.RecordVerifiedNMIScheduleVaultParams{
				MerchantID: sub.MerchantID, PspID: sub.PspID, RailSubscriptionID: sub.RailSubscriptionID,
				Vault: strings.TrimSpace(read.CustomerVaultID), ObservedAt: readAt,
			}); err != nil {
				return err
			}
		}
		if !p.Follow && sub.PaymentMethodID != nil && *sub.PaymentMethodID == p.NewPaymentMethodID {
			return nil
		}
		now := h.now()
		newID := p.NewPaymentMethodID
		lineage, err := payments.CitableMandate(ctx, q, intent.MerchantID, sub.CustomerID, newID, sub.PspID, string(sub.Rail), charge.AgreementRecurring)
		if err != nil {
			return err
		}
		if lineage == nil && p.VerifiedTransactionID != "" {
			lineage = &charge.Mandate{Kind: charge.AgreementRecurring, InitialTransactionID: p.VerifiedTransactionID}
		}
		if _, err := payments.ReplaceMandate(ctx, q, payments.MandateAgreement{MerchantID: intent.MerchantID, CustomerID: sub.CustomerID, PaymentMethodID: newID, PSPID: sub.PspID,
			Rail: string(sub.Rail), Kind: charge.AgreementRecurring, SubscriptionID: &sub.ID, Lineage: lineage, AcceptedAt: now}, now); err != nil {
			return err
		}
		var pmID *uuid.UUID
		if !p.Follow {
			pmID = &newID
		}
		txdb := h.DB.NewWithPgxTx(tx)
		// The durable origin survives retries and delayed finalization. Staff
		// can select the future instrument, never advance its dunning clock.
		replaced := intent.Origin != string(intents.OriginAdmin)
		if replaced {
			if err := subscriptions.ReplaceMethod(ctx, txdb, sub, now); err != nil {
				return err
			}
		} else if err := subscriptions.ForgetAdvice(ctx, txdb, sub); err != nil {
			return err
		}
		by := subscriptionlog.By(ctx, sub.HistoryDecision())
		factAt := now.UTC()
		if facts, ferr := q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
			MerchantID:      sub.MerchantID,
			SubscriptionIds: []uuid.UUID{sub.ID},
		}); ferr == nil {
			for i := range facts {
				if facts[i].FactType == subscriptionlog.FactProviderTermsObserved {
					continue
				}
				if !facts[i].EffectiveAt.UTC().Before(factAt) {
					factAt = facts[i].EffectiveAt.UTC().Add(time.Microsecond)
				}
			}
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:      sub.MerchantID,
			SubscriptionID:  sub.ID,
			FactType:        subscriptionlog.FactPaymentMethodUpdated,
			EffectiveAt:     factAt,
			ObservedAt:      now.UTC(),
			DedupeKey:       "nmi_pm_swap:" + intent.ID.String() + ":" + uuidutil.NewV7().String(),
			Source:          subscriptionlog.NormalizeFactSource(intent.Origin, "system"),
			PaymentMethodID: pmID,
			Payload: map[string]any{
				"payment_method_id": pmID,
				"replaced":          replaced,
				"clear":             p.Follow,
			},
		}); err != nil {
			return err
		}
		reprojNow := now.UTC()
		if factAt.After(reprojNow) {
			reprojNow = factAt
		}
		if _, err := subscriptions.ReprojectEngine(ctx, txdb, sub, reprojNow, by, subscriptionlog.WithSkipVerification()); err != nil {
			return err
		}
		// The new card is on the schedule: whoever paused it on the old one,
		// NMI or OpenRails, it may bill again. The resume reads first.
		return intents.NewProviderCancelScheduler(txdb, intents.Origin(intent.Origin), "a new card is on the NMI schedule").HoldNMISchedule(ctx, sub, false, intent.ID.String(), now)
	})
}

func ptr[T any](v T) *T { return &v }

func derefUUID(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}
