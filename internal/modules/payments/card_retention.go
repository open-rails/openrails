package payments

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/retention"
)

// Retired credential reasons persisted in billing.retired_credentials.reason.
const (
	RetiredReasonRotation     = "rotation"
	RetiredReasonCustodyRemap = "custody_remap"
)

// RetiredCredentialInput describes a superseded vault handle left behind by a
// token rotation or custody remap.
type RetiredCredentialInput struct {
	MerchantID       uuid.UUID
	Custodian        string
	CardVaultID      uuid.UUID
	PSPID            *uuid.UUID
	PaymentMethodID  *uuid.UUID
	RailCustomerRef  string
	RailMethodRef    string
	VaultEnvironment string
	Reason           string
	RetiredAt        time.Time
	RetentionDueAt   time.Time
}

// RecordRetiredCredential records a superseded custodian handle in
// billing.retired_credentials so the retention sweep erases it after
// retention.SupersededCredentialRetention (7 days). Duplicate handles are a
// no-op.
func RecordRetiredCredential(ctx context.Context, q *gen.Queries, in RetiredCredentialInput) error {
	if q == nil || in.MerchantID == uuid.Nil || in.CardVaultID == uuid.Nil || in.Custodian == "" || in.Reason == "" {
		return errors.New("retired credential: merchant, custodian, vault and reason are required")
	}
	custRef := strings.TrimSpace(in.RailCustomerRef)
	methRef := strings.TrimSpace(in.RailMethodRef)
	if custRef == "" && methRef == "" {
		return nil
	}
	retiredAt := in.RetiredAt.UTC()
	if retiredAt.IsZero() {
		return errors.New("retired credential: retired_at is required")
	}
	dueAt := in.RetentionDueAt.UTC()
	if dueAt.IsZero() {
		dueAt = retiredAt.Add(retention.SupersededCredentialRetention)
	}
	var env *string
	if e := strings.TrimSpace(in.VaultEnvironment); e != "" {
		env = &e
	}
	_, err := q.RecordRetiredCredential(ctx, gen.RecordRetiredCredentialParams{
		MerchantID:       in.MerchantID,
		Custodian:        in.Custodian,
		CardVaultID:      in.CardVaultID,
		PspID:            in.PSPID,
		PaymentMethodID:  in.PaymentMethodID,
		RailCustomerRef:  custRef,
		RailMethodRef:    methRef,
		VaultEnvironment: env,
		Reason:           in.Reason,
		RetiredAt:        retiredAt,
		RetentionDueAt:   dueAt,
	})
	return err
}

func recordSupersededHandle(ctx context.Context, q *gen.Queries, before, after gen.BillingPaymentMethod, at time.Time) error {
	oldCust := strings.TrimSpace(models.DerefStr(before.RailCustomerRef))
	newCust := strings.TrimSpace(models.DerefStr(after.RailCustomerRef))
	oldMeth := strings.TrimSpace(models.DerefStr(before.RailMethodRef))
	newMeth := strings.TrimSpace(models.DerefStr(after.RailMethodRef))

	var superseded bool
	if before.PspID == nil {
		// Neutral vaults (Basis Theory, platform, HyperSwitch) identify tokens
		// by rail_method_ref.
		superseded = oldMeth != "" && newMeth != "" && oldMeth != newMeth
	} else {
		// PSP-owned vaults (NMI) identify vault entries by (rail_customer_ref,
		// rail_method_ref).
		superseded = oldCust != "" && (oldCust != newCust || (oldMeth != "" && newMeth != "" && oldMeth != newMeth))
	}
	if !superseded {
		return nil
	}
	pmID := before.ID
	return RecordRetiredCredential(ctx, q, RetiredCredentialInput{
		MerchantID:       before.MerchantID,
		Custodian:        before.Custodian,
		CardVaultID:      before.CardVaultID,
		PSPID:            before.PspID,
		PaymentMethodID:  &pmID,
		RailCustomerRef:  oldCust,
		RailMethodRef:    oldMeth,
		VaultEnvironment: models.DerefStr(before.VaultEnvironment),
		Reason:           RetiredReasonRotation,
		RetiredAt:        at,
	})
}

func cardExpiryRetentionDue(year, month *int16) *time.Time {
	if year == nil || month == nil {
		return nil
	}
	expiry, ok := retention.CardExpiryAt(int(*year), int(*month))
	if !ok {
		return nil
	}
	due := retention.ExpiredCardDueAt(expiry)
	return &due
}

func earlierRetentionDue(existing *time.Time, candidate time.Time) *time.Time {
	c := candidate.UTC()
	if existing == nil || c.Before(existing.UTC()) {
		return &c
	}
	e := existing.UTC()
	return &e
}

// CardRetentionAction is the lazy evaluator's disposition for one due card.
type CardRetentionAction string

const (
	// CardRetentionErase: the card is dead and unblocked; enqueue vault erasure.
	CardRetentionErase CardRetentionAction = "erase"
	// CardRetentionBlocked: the card is dead but a dependency holds it;
	// reschedule retention_due_at +30 days.
	CardRetentionBlocked CardRetentionAction = "blocked"
	// CardRetentionReschedule: the card is not yet dead at now (for example,
	// an approved charge, rotation, or subscription ending pushed the 13-month
	// expiry window out); move retention_due_at to NextDueAt.
	CardRetentionReschedule CardRetentionAction = "reschedule"
	// CardRetentionSkip: the row holds no erasable credential (replaced,
	// unsupported custodian, or valid unknown-expiry card); clear
	// retention_due_at.
	CardRetentionSkip CardRetentionAction = "skip"
)

// CardRetentionDecision is the output of EvaluateCardRetention for one card.
type CardRetentionDecision struct {
	PaymentMethodID uuid.UUID
	Action          CardRetentionAction
	Class           ErasureReason
	Blocker         string
	NextDueAt       *time.Time
}

// EvaluateCardRetention classifies a due payment_methods row from its batched
// facts at now. It is pure and side-effect free; both the hourly
// CardRetentionWorker and the read-only `openrails card-retention preview` CLI
// execute this exact function and then apply HoldForUnlinkedNMISchedule.
func EvaluateCardRetention(f gen.LoadCardRetentionFactsRow, now time.Time) CardRetentionDecision {
	now = now.UTC()
	out := CardRetentionDecision{PaymentMethodID: f.ID}

	cust, ok := custodians.Of(f.Custodian)
	if !ok || cust.DeleteOperation() == "" {
		out.Action = CardRetentionSkip
		return out
	}
	if f.Status == CardStatusReplaced || f.Status == CardStatusRequiresAction {
		// Replaced rows hold no credential (HyperSwitch dedupe clears their
		// handles); requires_action rows are abandoned by the setup sweep.
		out.Action = CardRetentionSkip
		return out
	}

	var dueClass ErasureReason
	var earliestFuture *time.Time

	consider := func(class ErasureReason, due time.Time) {
		due = due.UTC()
		if !now.Before(due) {
			if dueClass == "" {
				dueClass = class
			}
			return
		}
		if earliestFuture == nil || due.Before(*earliestFuture) {
			d := due
			earliestFuture = &d
		}
	}

	// 1. Closed: 30 days after issuer-reported close.
	if f.Status == CardStatusClosed && !f.ClosedAt.IsZero() {
		consider(ErasureReasonClosed, f.ClosedAt.UTC().Add(retention.ClosedCardRetention))
	}

	// 2. Compromised: 45 days after the latest decline when it is confirmed
	// stolen or fraud with no subsequent approval or card rotation.
	if f.LastDeclineReason != "" && !f.LastDeclineAt.IsZero() && decline.IsCompromisedCardReason(billing.DeclineReason(f.LastDeclineReason)) {
		approvedSince := !f.LastApprovedAt.IsZero() && f.LastApprovedAt.After(f.LastDeclineAt)
		rotatedSince := f.CardChangedAt != nil && f.CardChangedAt.After(f.LastDeclineAt)
		if !approvedSince && !rotatedSince {
			consider(ErasureReasonCompromised, f.LastDeclineAt.UTC().Add(retention.CompromisedCardRetention))
		}
	}

	// 3. Expired: 13 calendar months after the latest of expiry, last approved
	// charge, last rotation, and last dependency ending. Unknown-expiry cards
	// never qualify as expired; valid unexpired cards are kept until the
	// customer deletes them.
	if f.CardExpYear != nil && f.CardExpMonth != nil {
		if expiry, valid := retention.CardExpiryAt(int(*f.CardExpYear), int(*f.CardExpMonth)); valid {
			if now.Before(expiry) {
				// Unexpired card: keep until at least expiry + 13 months.
				consider(ErasureReasonExpired, retention.ExpiredCardDueAt(expiry))
			} else {
				anchor := expiry
				if !f.LastApprovedAt.IsZero() && f.LastApprovedAt.After(anchor) {
					anchor = f.LastApprovedAt.UTC()
				}
				if f.CardChangedAt != nil && f.CardChangedAt.After(anchor) {
					anchor = f.CardChangedAt.UTC()
				}
				if !f.LastDependencyEndedAt.IsZero() && f.LastDependencyEndedAt.After(anchor) {
					anchor = f.LastDependencyEndedAt.UTC()
				}
				consider(ErasureReasonExpired, retention.ExpiredCardDueAt(anchor))
			}
		}
	}

	if dueClass == "" {
		if earliestFuture != nil {
			out.Action = CardRetentionReschedule
			out.NextDueAt = earliestFuture
			return out
		}
		out.Action = CardRetentionSkip
		return out
	}

	out.Class = dueClass
	if blocker := cardRetentionBlocker(f); blocker != "" {
		recheck := now.Add(retention.CardRetentionBlockedRecheck)
		out.Action = CardRetentionBlocked
		out.Blocker = blocker
		out.NextDueAt = &recheck
		return out
	}

	out.Action = CardRetentionErase
	return out
}

func cardRetentionBlocker(f gen.LoadCardRetentionFactsRow) string {
	switch {
	case f.HasLiveSubscription:
		return "live_subscription"
	case f.HasUnresolvedProviderStop:
		return "unresolved_provider_stop"
	case f.HasLiveMandate:
		return "live_mandate"
	case f.IsCustomerDefault:
		return "customer_default"
	case f.HasPendingOperation:
		return "pending_operation"
	case f.HasOpenPayable:
		return "open_payable"
	case f.HasUnresolvedRefund:
		return "unresolved_refund"
	case f.VaultEnvironment != nil && *f.VaultEnvironment != "" && f.ActiveVaultEnvironment != "" && *f.VaultEnvironment != f.ActiveVaultEnvironment:
		return "environment_mismatch"
	case f.Custodian == models.CustodianNMI && f.NativeVaultAliases > 0 && strings.TrimSpace(models.DerefStr(f.RailMethodRef)) == "":
		return "shared_vault_no_billing_id"
	case (f.Custodian == models.CustodianBasisTheory || f.Custodian == models.CustodianPlatform) && (f.CustodianAliases > 0 || f.NetworkTokenID != nil || f.ChargeVia != "pan_proxy"):
		return "custodian_handle_shared_or_network_token"
	default:
		return ""
	}
}

// HoldForUnlinkedNMISchedule keeps an NMI card due for erasure while a
// live schedule with no card linked may bill its vault (the removal
// guard): blocked, rechecked like any other blocker.
func HoldForUnlinkedNMISchedule(ctx context.Context, q *gen.Queries, f gen.LoadCardRetentionFactsRow, dec CardRetentionDecision, now time.Time) (CardRetentionDecision, error) {
	if dec.Action != CardRetentionErase || f.Custodian != models.CustodianNMI {
		return dec, nil
	}
	n, err := q.CountUnlinkedNMISchedulesBillingPaymentMethod(ctx, gen.CountUnlinkedNMISchedulesBillingPaymentMethodParams{
		MerchantID:      f.MerchantID,
		PaymentMethodID: f.ID,
	})
	if err != nil {
		return dec, err
	}
	if n > 0 {
		recheck := now.UTC().Add(retention.CardRetentionBlockedRecheck)
		dec.Action = CardRetentionBlocked
		dec.Blocker = "unlinked_nmi_schedule"
		dec.NextDueAt = &recheck
	}
	return dec, nil
}

// RetiredCredentialDecision is the disposition for a due billing.retired_credentials row.
type RetiredCredentialDecision struct {
	ID               uuid.UUID
	Action           CardRetentionAction
	Blocker          string
	NextDueAt        *time.Time
	BillingEntryOnly bool
}

// EvaluateRetiredCredential checks whether a due retired_credentials row is
// safe to erase at now: no unerased payment_methods row may still use its
// handle, and its vault environment must match the active vault/PSP.
func EvaluateRetiredCredential(ctx context.Context, q *gen.Queries, rc gen.BillingRetiredCredential, activeEnv string, now time.Time) (RetiredCredentialDecision, error) {
	now = now.UTC()
	out := RetiredCredentialDecision{ID: rc.ID}
	cust, ok := custodians.Of(rc.Custodian)
	if !ok || cust.DeleteOperation() == "" {
		out.Action = CardRetentionSkip
		return out, nil
	}
	if now.Before(rc.RetentionDueAt.UTC()) {
		due := rc.RetentionDueAt.UTC()
		out.Action = CardRetentionReschedule
		out.NextDueAt = &due
		return out, nil
	}
	if rc.VaultEnvironment != nil && *rc.VaultEnvironment != "" && activeEnv != "" && *rc.VaultEnvironment != activeEnv {
		recheck := now.Add(retention.CardRetentionBlockedRecheck)
		out.Action = CardRetentionBlocked
		out.Blocker = "environment_mismatch"
		out.NextDueAt = &recheck
		return out, nil
	}
	if rc.PspID == nil {
		methRef := strings.TrimSpace(models.DerefStr(rc.RailMethodRef))
		if methRef == "" {
			out.Action = CardRetentionSkip
			return out, nil
		}
		live, err := q.CountLivePaymentMethodsUsingCustodianHandle(ctx, gen.CountLivePaymentMethodsUsingCustodianHandleParams{
			MerchantID:    rc.MerchantID,
			CardVaultID:   rc.CardVaultID,
			RailMethodRef: methRef,
		})
		if err != nil {
			return out, err
		}
		if live > 0 {
			recheck := now.Add(retention.CardRetentionBlockedRecheck)
			out.Action = CardRetentionBlocked
			out.Blocker = "handle_still_in_use"
			out.NextDueAt = &recheck
			return out, nil
		}
		out.Action = CardRetentionErase
		return out, nil
	}
	custRef := strings.TrimSpace(models.DerefStr(rc.RailCustomerRef))
	methRef := strings.TrimSpace(models.DerefStr(rc.RailMethodRef))
	if custRef == "" {
		out.Action = CardRetentionSkip
		return out, nil
	}
	counts, err := q.CountLivePaymentMethodsUsingNativeHandle(ctx, gen.CountLivePaymentMethodsUsingNativeHandleParams{
		MerchantID:      rc.MerchantID,
		PspID:           *rc.PspID,
		RailCustomerRef: custRef,
		RailMethodRef:   methRef,
	})
	if err != nil {
		return out, err
	}
	if counts.ExactRows > 0 {
		recheck := now.Add(retention.CardRetentionBlockedRecheck)
		out.Action = CardRetentionBlocked
		out.Blocker = "handle_still_in_use"
		out.NextDueAt = &recheck
		return out, nil
	}
	if counts.VaultRows > 0 && methRef == "" {
		recheck := now.Add(retention.CardRetentionBlockedRecheck)
		out.Action = CardRetentionBlocked
		out.Blocker = "shared_vault_no_billing_id"
		out.NextDueAt = &recheck
		return out, nil
	}
	out.BillingEntryOnly = counts.VaultRows > 0
	out.Action = CardRetentionErase
	return out, nil
}

// CardRetentionClassCounts reports due (eligible to erase) and blocked counts
// for one retention class.
type CardRetentionClassCounts struct {
	Due     int `json:"due"`
	Blocked int `json:"blocked"`
}

// CardRetentionPreview is the read-only summary printed by
// `openrails card-retention preview --merchant <slug>`.
type CardRetentionPreview struct {
	MerchantID      billing.MerchantID       `json:"merchant_id"`
	AsOf            time.Time                `json:"as_of"`
	Closed          CardRetentionClassCounts `json:"closed"`
	Compromised     CardRetentionClassCounts `json:"compromised"`
	Expired         CardRetentionClassCounts `json:"expired"`
	Superseded      CardRetentionClassCounts `json:"superseded"`
	TotalDue        int                      `json:"total_due"`
	TotalBlocked    int                      `json:"total_blocked"`
	BlockedByReason map[string]int           `json:"blocked_by_reason,omitempty"`
}

// PreviewCardRetention evaluates every currently due payment method and
// retired credential for merchantID without modifying any database state.
func PreviewCardRetention(ctx context.Context, d *db.DB, merchantID billing.MerchantID, now time.Time) (CardRetentionPreview, error) {
	if d == nil {
		return CardRetentionPreview{}, errors.New("card retention preview: database is required")
	}
	now = now.UTC()
	out := CardRetentionPreview{
		MerchantID:      merchantID,
		AsOf:            now,
		BlockedByReason: map[string]int{},
	}
	const pageSize = 200
	err := d.RunInMerchantConn(merchant.WithID(ctx, merchantID), func(ctx context.Context) error {
		q := d.Gen(ctx)
		var afterID uuid.UUID
		for {
			ids, err := q.ListMerchantDueCardRetentionPaymentMethods(ctx, gen.ListMerchantDueCardRetentionPaymentMethodsParams{
				MerchantID: merchantID.UUID(),
				Now:        now,
				AfterID:    afterID,
				RowLimit:   pageSize,
			})
			if err != nil {
				return fmt.Errorf("list due payment methods: %w", err)
			}
			if len(ids) == 0 {
				break
			}
			afterID = ids[len(ids)-1]
			facts, err := q.LoadCardRetentionFacts(ctx, gen.LoadCardRetentionFactsParams{
				MerchantID: merchantID.UUID(),
				Ids:        ids,
			})
			if err != nil {
				return fmt.Errorf("load retention facts: %w", err)
			}
			for _, f := range facts {
				dec := EvaluateCardRetention(f, now)
				dec, err = HoldForUnlinkedNMISchedule(ctx, q, f, dec, now)
				if err != nil {
					return fmt.Errorf("check nmi schedule guard: %w", err)
				}
				var bucket *CardRetentionClassCounts
				switch dec.Class {
				case ErasureReasonClosed:
					bucket = &out.Closed
				case ErasureReasonCompromised:
					bucket = &out.Compromised
				case ErasureReasonExpired:
					bucket = &out.Expired
				default:
					continue
				}
				switch dec.Action {
				case CardRetentionErase:
					bucket.Due++
					out.TotalDue++
				case CardRetentionBlocked:
					bucket.Blocked++
					out.TotalBlocked++
					if dec.Blocker != "" {
						out.BlockedByReason[dec.Blocker]++
					}
				}
			}
			if len(ids) < pageSize {
				break
			}
		}

		// Superseded handles in billing.retired_credentials.
		vaultEnvs := map[uuid.UUID]string{}
		var afterRC uuid.UUID
		for {
			rows, err := q.ListMerchantDueRetiredCredentials(ctx, gen.ListMerchantDueRetiredCredentialsParams{
				MerchantID: merchantID.UUID(),
				Now:        now,
				AfterID:    afterRC,
				RowLimit:   pageSize,
			})
			if err != nil {
				return fmt.Errorf("list due retired credentials: %w", err)
			}
			if len(rows) == 0 {
				break
			}
			afterRC = rows[len(rows)-1].ID
			for _, rc := range rows {
				env, err := activeVaultEnvironment(ctx, q, vaultEnvs, rc.MerchantID, rc.CardVaultID, rc.PspID)
				if err != nil {
					return err
				}
				dec, err := EvaluateRetiredCredential(ctx, q, rc, env, now)
				if err != nil {
					return err
				}
				switch dec.Action {
				case CardRetentionErase:
					out.Superseded.Due++
					out.TotalDue++
				case CardRetentionBlocked:
					out.Superseded.Blocked++
					out.TotalBlocked++
					if dec.Blocker != "" {
						out.BlockedByReason[dec.Blocker]++
					}
				}
			}
			if len(rows) < pageSize {
				break
			}
		}
		return nil
	})
	if len(out.BlockedByReason) == 0 {
		out.BlockedByReason = nil
	}
	return out, err
}

// ActiveVaultEnvironment returns the current environment (live/test/sandbox)
// for a retired credential's vault or owning PSP.
func ActiveVaultEnvironment(ctx context.Context, q *gen.Queries, merchantID, cardVaultID uuid.UUID, pspID *uuid.UUID) (string, error) {
	return activeVaultEnvironment(ctx, q, nil, merchantID, cardVaultID, pspID)
}

func activeVaultEnvironment(ctx context.Context, q *gen.Queries, cache map[uuid.UUID]string, merchantID, cardVaultID uuid.UUID, pspID *uuid.UUID) (string, error) {
	if cache != nil {
		if env, ok := cache[cardVaultID]; ok {
			return env, nil
		}
	}
	var env string
	if pspID != nil && *pspID != uuid.Nil {
		psp, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: merchantID, ID: *pspID})
		if err != nil {
			return "", err
		}
		env = psp.Environment
	} else {
		vault, err := q.GetCustodian(ctx, gen.GetCustodianParams{MerchantID: merchantID, ID: cardVaultID})
		if err != nil {
			return "", err
		}
		env = models.DerefStr(vault.Environment)
	}
	if cache != nil {
		cache[cardVaultID] = env
	}
	return env, nil
}
