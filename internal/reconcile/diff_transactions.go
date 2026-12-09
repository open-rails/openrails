package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// unresolvedAliases are the successful sales naming a PaymentIntent that no
// local payment records by their own id: without the rail's resolver, whether
// one is the PaymentIntent's recorded payment is unknown.
func unresolvedAliases(snap *RemoteSnapshot, payments map[string]*LocalPayment) map[string]bool {
	out := map[string]bool{}
	for _, t := range snap.Transactions {
		if t.Type == TransactionTypeSale && t.Success && payments[t.TransactionID] == nil && decodeBreadcrumbs(t.Raw).PaymentIntent != "" {
			out[t.TransactionID] = true
		}
	}
	return out
}

// diffTransactions covers PS-4 (missing charge), PS-5 (unrecorded refund) and
// PS-6 (chargeback vs live subscription).
func diffTransactions(provider Provider, snap *RemoteSnapshot, idx *localIndex, corr *correlator, paymentsByTxnID map[string]*LocalPayment, traits ProviderTraits, now time.Time, opts diffOptions) []Finding {
	caps := snap.Capabilities
	var findings []Finding
	unreadableCharges := unreadableBillChargeSet(snap)

	var conflicts map[string]bool
	conflict := "Stripe charge contradicts its retained PaymentIntent allocation"
	switch {
	case opts.ResolvePaymentAliases != nil:
		conflicts = opts.ResolvePaymentAliases(snap, paymentsByTxnID)
	case traits.UsesPaymentIntentAliases:
		conflicts, conflict = unresolvedAliases(snap, paymentsByTxnID), "the charge's PaymentIntent allocation could not be resolved; review it before recording it"
	}

	for i := range snap.Transactions {
		t := &snap.Transactions[i]
		if len(conflicts) > 0 {
			bc := decodeBreadcrumbs(t.Raw)
			if conflicts[t.TransactionID] || conflicts[bc.PaymentIntent] || conflicts[bc.Charge] {
				kind := FindingChargeMissingLocal
				if t.Type == TransactionTypeRefund {
					kind = FindingRefundUnrecorded
				}
				findings = append(findings, Finding{Provider: provider, Type: kind, SubjectKey: t.TransactionID, Severity: SeverityHigh, Status: FindingStatusRequiresReview, RequiresAdmin: true, RemoteEvidence: remoteTxnEvidence(t), RecommendedAction: conflict})
				continue
			}
		}

		switch t.Type {
		case TransactionTypeVoid:
			if !t.Success || t.TransactionID == "" || t.AmountCents <= 0 {
				continue
			}
			known := paymentsByTxnID[t.TransactionID]
			finding := Finding{Provider: provider, Type: FindingReversalUnlinked, SubjectKey: t.TransactionID, Severity: SeverityHigh, Status: FindingStatusRequiresReview, RequiresAdmin: true,
				RemoteEvidence: remoteTxnEvidence(t), RecommendedAction: "provider reports a voided sale; reconcile its retained or missing billing allocation before collection resumes; observation does not create a refund"}
			if known != nil {
				finding.LocalEvidence = map[string]any{"payment_id": known.ID.String(), "status": known.Status, "amount_cents": strconv.FormatInt(known.AmountCents, 10), "currency": known.Currency}
				if known.UsageInvoiceID != nil {
					finding.LocalEvidence["invoice_id"] = known.UsageInvoiceID.String()
				}
			}
			findings = append(findings, finding)
		case TransactionTypeSale:
			if !t.Success || t.TransactionID == "" || snap.ReversalsOnly {
				continue
			}
			if payment, ok := paymentsByTxnID[t.TransactionID]; ok {
				if payment.UsageInvoiceID != nil && (payment.AmountCents != t.AmountCents || !strings.EqualFold(payment.Currency, t.Currency)) {
					findings = append(findings, Finding{Provider: provider, Type: FindingChargeMissingLocal, SubjectKey: t.TransactionID, Severity: SeverityHigh, Status: FindingStatusRequiresReview, RequiresAdmin: true,
						LocalEvidence: map[string]any{"invoice_id": payment.UsageInvoiceID.String(), "amount_cents": strconv.FormatInt(payment.AmountCents, 10), "currency": payment.Currency}, RemoteEvidence: remoteTxnEvidence(t),
						RecommendedAction: "provider charge contradicts the usage invoice's canonical receipt; reconcile the exact operation before collection resumes"})
				}
				continue
			}
			// Wallet-scan discoveries route on their verdict envelope (before
			// the amount gate: unpriced discoveries must still park).
			if f, ok := makeSolanaDiscoveryPS4(provider, t); ok {
				findings = append(findings, f)
				continue
			}
			if !t.positive() {
				continue
			}
			if unreadableCharges[t.TransactionID] {
				// The invoice behind this charge could not be read and is
				// already surfaced as pull.bill.unresolved; do not queue a
				// doomed backfill apply without verified bill evidence.
				continue
			}
			findings = append(findings, makePS4(provider, t, corr, now, opts.Materialize)...)

		case TransactionTypeRefund:
			if !caps.Refunds || !t.Success || t.TransactionID == "" {
				continue
			}
			if f, ok := makePS5(provider, t, corr, paymentsByTxnID, traits, now, opts); ok {
				findings = append(findings, f)
			}

		case TransactionTypeChargeback:
			if !caps.Chargebacks {
				continue
			}
			if f, ok := makePS6(provider, t, corr, paymentsByTxnID, traits); ok {
				findings = append(findings, f)
			}
		}
	}
	return findings
}

func unreadableBillChargeSet(snap *RemoteSnapshot) map[string]bool {
	if snap == nil || len(snap.UnreadableBills) == 0 {
		return nil
	}
	out := map[string]bool{}
	for _, b := range snap.UnreadableBills {
		for _, ch := range b.ChargeIDs {
			if ch != "" {
				out[ch] = true
			}
		}
	}
	return out
}

func unreadableBillSubject(b UnreadableBill) string {
	if id := strings.TrimSpace(b.InvoiceID); id != "" {
		return "invoice:" + id
	}
	if len(b.ChargeIDs) > 0 && strings.TrimSpace(b.ChargeIDs[0]) != "" {
		return receiptSubject(strings.TrimSpace(b.ChargeIDs[0]))
	}
	sum := sha256.Sum256([]byte(b.SubscriptionID + "\x00" + b.Reason))
	return "invoice:unknown:" + hex.EncodeToString(sum[:6])
}

func diffUnreadableBills(provider Provider, snap *RemoteSnapshot, idx *localIndex) []Finding {
	findings := make([]Finding, 0, len(snap.UnreadableBills))
	for _, b := range snap.UnreadableBills {
		remoteEv := map[string]any{"error": b.Reason}
		if b.InvoiceID != "" {
			remoteEv["invoice_id"] = b.InvoiceID
		}
		if b.SubscriptionID != "" {
			remoteEv["subscription_id"] = b.SubscriptionID
		}
		if len(b.ChargeIDs) > 0 {
			remoteEv["charge_ids"] = slices.Clone(b.ChargeIDs)
		}
		var localEv map[string]any
		if b.SubscriptionID != "" {
			if sub := idx.byPSID[b.SubscriptionID]; sub != nil {
				localEv = localSubEvidence(sub)
			}
		}
		findings = append(findings, Finding{
			Provider:          provider,
			Type:              FindingType(FindingBillUnresolved),
			SubjectKey:        unreadableBillSubject(b),
			Severity:          SeverityHigh,
			Status:            FindingStatusRequiresReview,
			RequiresAdmin:     true,
			LocalEvidence:     localEv,
			RemoteEvidence:    remoteEv,
			RecommendedAction: "provider invoice could not be read or verified (" + b.Reason + "); inspect it at the provider and replay once corrected",
		})
	}
	return findings
}

// finalCancelForRefund reports a cancellation reason that stands even if the
// provider bills again (unlike expired/lapsed ends, which a renewal refutes).
func finalCancelForRefund(cancelType string) bool {
	switch models.CancelType(cancelType) {
	case models.CancelTypeUser, models.CancelTypeMerchant, models.CancelTypeChargeback, models.CancelTypeUpgrade:
		return true
	}
	return false
}

// chargedAfterCancel: the provider charged a subscription after OpenRails
// canceled it for good, within the actionable refundability window. An expired
// cancel is excluded: a later provider charge proves that membership alive
// again. A dirty legacy canceled_at predating started_at is ignored in favor
// of ended_at.
func chargedAfterCancel(status string, cancelAtPeriodEnd bool, cancelType string, startedAt, canceledAt, endedAt *time.Time, at, now time.Time) bool {
	if (status != string(models.StatusEnded) && !cancelAtPeriodEnd) || !finalCancelForRefund(cancelType) {
		return false
	}
	canceled := incidents.EffectiveCancelAt(status == string(models.StatusEnded), startedAt, canceledAt, endedAt)
	if canceled == nil || !at.After(*canceled) {
		return false
	}
	return incidents.WithinRefundWindow(at, now)
}

func makePS4(provider Provider, t *RemoteTransaction, corr *correlator, now time.Time, materialize bool) []Finding {
	sub, how, ambiguous := corr.subForTxn(provider, t)
	f := Finding{
		Provider:       provider,
		Type:           FindingChargeMissingLocal,
		SubjectKey:     t.TransactionID,
		Severity:       SeverityHigh,
		Status:         FindingStatusReconcileRequired,
		RemoteEvidence: remoteTxnEvidence(t),
	}
	switch {
	case sub == nil:
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		if how == "canonical_operation_required" {
			f.RemoteEvidence["recovery_blocked"] = how
			f.RecommendedAction = "NMI API charge cannot be assigned by vault or email; reconcile its exact accepted operation and receipt, or resolve missing operation identity before collection resumes"
		} else if ambiguous {
			f.RecommendedAction = "rail charge has no local payment and its identity matches MULTIPLE local candidates; resolve manually (never guess)"
		} else {
			f.RecommendedAction = "rail charge has no local payment and no local identity could be resolved; investigate manually"
		}
		return []Finding{f}
	case sub.PriceID == nil:
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		f.LocalEvidence = localSubEvidence(sub)
		f.RecommendedAction = "rail charge correlates to a local subscription without a price; backfill manually"
		return []Finding{f}
	default:
		f.LocalEvidence = localSubEvidence(sub)
		f.LocalEvidence["correlated_via"] = how
		currency, inherited := txnCurrency(t, sub.PriceCurrency)
		minor, err := t.minorIn(currency)
		if err != nil {
			f.Status = FindingStatusAdminRequired
			f.RequiresAdmin = true
			f.RecommendedAction = "rail charge has no local payment and its amount is not exact in the currency it is recorded in (" + err.Error() + "); backfill manually"
			return []Finding{f}
		}
		f.RecommendedAction = "enforce backfills the missing billing.payments row (deduped on rail+transaction_id)"
		subID := sub.ID
		action := &BackfillPaymentAction{
			Rail:           sub.Rail,
			TransactionID:  t.TransactionID,
			ProviderBill:   t.ProviderBill,
			NextBillingAt:  t.NextBillingAt,
			AmountCents:    int64(minor),
			Currency:       currency,
			PurchasedAt:    t.OccurredAt,
			PriceID:        *sub.PriceID,
			SubscriptionID: &subID,
			CustomerID:     sub.CustomerID,
			Metadata: map[string]any{
				"reconcile_backfill": true,
				"correlated_via":     how,
				"provider":           string(provider),
			},
		}
		if remote := corr.remote.subByPSID[sub.RailSubscriptionID]; action.NextBillingAt == nil && remote != nil {
			action.NextBillingAt = remote.NextBillingAt
		}
		t.recordCurrencyProvenance(action.Metadata, inherited, "inherited_from_subscription_price")
		if chargedAfterCancel(sub.Status, sub.CancelAtPeriodEnd, sub.CancelType, sub.StartedAt, sub.CanceledAt, sub.EndedAt, t.OccurredAt, now) {
			action.Metadata["refund_review"] = "charged after cancellation"
			f.Severity = SeverityCritical
			// A charge this pass does not record waits for a person, and
			// alerts; a recorded one raises its refund (BackfillPayment).
			if !materialize {
				f.Status = FindingStatusRequiresReview
			}
			f.RecommendedAction += "; the charge landed after the subscription was canceled: once it is recorded, its refund is a person's (refund_charge)"
		}
		// Restore the paid access promise independently of its billing cadence;
		// a provider default without its verified service end grants nothing.
		if sub.IsLive() && (!sub.ProviderAccessDefaultSnapshot || sub.CurrentPeriodEndsAt != nil) {
			// From the period's start; a period of unknown start, from the
			// charge that paid it, never from the subscription's start.
			start := t.OccurredAt
			switch {
			case sub.CurrentPeriodStartsAt != nil:
				start = *sub.CurrentPeriodStartsAt
			case sub.CurrentPeriodEndsAt == nil && sub.StartedAt != nil:
				start = *sub.StartedAt
			}
			var accessEnd *time.Time
			if sub.ProviderAccessDefaultSnapshot {
				accessEnd = sub.CurrentPeriodEndsAt
			} else if sub.AccessDurationHoursSnapshot != nil {
				end := start.Add(time.Duration(*sub.AccessDurationHoursSnapshot) * time.Hour)
				accessEnd = &end
			}
			action.Grant = &GrantAccessAction{
				SubscriptionID: sub.ID,
				CustomerID:     sub.CustomerID,
				ProductID:      sub.ProductID,
				StartsAt:       &start,
				EndsAt:         accessEnd,
			}
			f.RecommendedAction += "; missing subscription access is restored from the accepted access duration"
		}
		f.Apply = &ApplyAction{BackfillPayment: action}
	}
	return []Finding{f}
}

// Wallet-scan discovery kinds — from tx shape, never from the memo.
const (
	SolanaDiscoveryKindOneOff = "one_off"
	SolanaDiscoveryKindPull   = "pull"
)

// SolanaDiscovery is the wallet-scan verdict envelope carried in
// RemoteTransaction.Raw under "solana_discovery".
type SolanaDiscovery struct {
	Verdict       string `json:"verdict"` // "clean" | "park"
	ParkReason    string `json:"park_reason,omitempty"`
	Kind          string `json:"kind"` // one_off | pull
	MemoLocalID   string `json:"memo_local_id"`
	LocalKind     string `json:"local_kind"` // pull_intent | none
	CustomerID    string `json:"customer_id,omitempty"`
	PriceID       string `json:"price_id,omitempty"`
	PublicPriceID string `json:"public_price_id,omitempty"`
}

// decodeSolanaDiscovery extracts the wallet-scan verdict envelope from a
// transaction's Raw; nil when the transaction is not a wallet-scan discovery.
func decodeSolanaDiscovery(raw json.RawMessage) *SolanaDiscovery {
	if len(raw) == 0 {
		return nil
	}
	var wrap struct {
		D *SolanaDiscovery `json:"solana_discovery"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil
	}
	return wrap.D
}

// makeSolanaDiscoveryPS4 routes a wallet-scan discovery (memo-recognized
// merchant-wallet charge with no local payment). Verify-not-decline:
//   - fetcher verdict "park" (any memo/local-record/transfer disagreement,
//     duplicate local-id) => requires_review, never applied;
//   - clean but unpriced (asset is not a registry USD stablecoin) => parked
//     too: the payments mirror is fiat, so the operator prices it manually;
//   - clean one-off with resolved purchase identity => backfill via the same
//     idempotent payment lane the other rails use, money from the on-chain
//     transfer only;
//   - clean pull => ok=false, the generic correlator lane owns it (matches by
//     subscription PDA; unknown subscriptions park there).
func makeSolanaDiscoveryPS4(provider Provider, t *RemoteTransaction) (Finding, bool) {
	d := decodeSolanaDiscovery(t.Raw)
	if d == nil {
		return Finding{}, false
	}
	if d.Verdict == "clean" && d.Kind == SolanaDiscoveryKindPull {
		return Finding{}, false
	}

	ev := remoteTxnEvidence(t)
	ev["memo_local_id"] = d.MemoLocalID
	ev["discovered_via"] = "wallet_scan"
	f := Finding{
		Provider:       provider,
		Type:           FindingChargeMissingLocal,
		SubjectKey:     t.TransactionID,
		Severity:       SeverityHigh,
		Status:         FindingStatusReconcileRequired,
		RemoteEvidence: ev,
	}

	park := func(reason string) (Finding, bool) {
		ev["park_reason"] = reason
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		f.RecommendedAction = "memo-recognized on-chain payment failed verification (" + reason + "); operator triage — recovery never auto-lands on a mismatch (verify-not-decline)"
		return f, true
	}

	if d.Verdict != "clean" {
		return park(d.ParkReason)
	}
	// Clean one-off.
	if t.AmountCents <= 0 {
		return park("recognized purchase is unpriced (transfer asset is not a registry USD stablecoin); price it from the Raw transfer truth and import manually")
	}
	customerID, err := uuid.Parse(d.CustomerID)
	if err != nil {
		return park("discovery envelope carries no resolved customer identity")
	}
	priceID, err := uuid.Parse(d.PriceID)
	if err != nil {
		return park("discovery envelope carries no resolved price identity")
	}

	f.LocalEvidence = map[string]any{
		"operation_id":   operationRef(d.MemoLocalID),
		"customer_id":    customerID.String(),
		"price_id":       d.PublicPriceID,
		"correlated_via": "purchase_memo",
	}
	f.RecommendedAction = "memo-recognized one-off purchase verified against its collection (recipient, mint and amount agree); enforce backfills the missing billing.payments row with money from the on-chain transfer"
	f.Apply = &ApplyAction{BackfillPayment: &BackfillPaymentAction{
		Rail:          string(provider),
		TransactionID: t.TransactionID,
		AmountCents:   t.AmountCents,
		Currency:      moneyutil.NormalizeCurrency(t.Currency),
		PurchasedAt:   t.OccurredAt,
		PriceID:       priceID,
		CustomerID:    customerID,
		Metadata: map[string]any{
			"reconcile_backfill": true,
			"correlated_via":     "purchase_memo",
			"discovered_via":     "wallet_scan",
			"operation_id":       operationRef(d.MemoLocalID),
			"provider":           string(provider),
		},
	}}
	return f, true
}

func makePS5(provider Provider, t *RemoteTransaction, corr *correlator, paymentsByTxnID map[string]*LocalPayment, traits ProviderTraits, now time.Time, opts diffOptions) (Finding, bool) {
	if opts.DiffRefund != nil {
		return opts.DiffRefund(t, paymentsByTxnID, now)
	}
	bc := decodeBreadcrumbs(t.Raw)

	// Identify the local original payment from the provider's charge link.
	var original *LocalPayment
	if bc.Charge != "" {
		original = paymentsByTxnID[bc.Charge]
	}
	if original == nil && traits.UsesPaymentIntentAliases && bc.PaymentIntent != "" {
		original = paymentsByTxnID[bc.PaymentIntent]
	}

	sameID := paymentsByTxnID[t.TransactionID]
	if original == nil && sameID != nil {
		original = sameID
	}

	// Already recorded? A refund row exists under the refund's own
	// transaction id (negative amount / refunded link).
	if sameID != nil && (sameID.AmountCents < 0 || sameID.RefundedPaymentID != nil) {
		return Finding{}, false
	}
	if sameID != nil && sameID != original {
		// The refund's transaction id exists locally as something else
		// entirely — treat as recorded to avoid double-counting.
		return Finding{}, false
	}
	f := Finding{
		Provider:       provider,
		Type:           FindingRefundUnrecorded,
		SubjectKey:     t.TransactionID,
		Severity:       SeverityHigh,
		Status:         FindingStatusReconcileRequired,
		RemoteEvidence: remoteTxnEvidence(t),
	}

	if original != nil && original.UsageInvoiceID != nil {
		f.Status, f.RequiresAdmin = FindingStatusRequiresReview, true
		f.LocalEvidence = map[string]any{"invoice_id": original.UsageInvoiceID.String(), "transaction_id": original.TransactionID}
		f.RecommendedAction = "refund belongs to a usage invoice's collection; reconcile its invoice and ledger rather than creating a subscription refund"
		return f, true
	}
	if original == nil {
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		f.RecommendedAction = "rail refund references no locally-known payment; investigate manually"
		return f, true
	}

	f.LocalEvidence = map[string]any{
		"payment_id":     billing.PaymentID(original.ID).String(),
		"customer_id":    original.CustomerID.String(),
		"transaction_id": original.TransactionID,
		"amount_cents":   strconv.FormatInt(original.AmountCents, 10),
		"status":         original.Status,
	}
	f.RecommendedAction = "enforce records the refund locally (negative payment row + original marked refunded). Revoking any entitlement the refunded payment granted is a human decision — review in the admin queue if warranted"

	currency, inherited := txnCurrency(t, original.Currency)
	minor, err := t.minorIn(currency)
	if err != nil {
		f.Status = FindingStatusAdminRequired
		f.RequiresAdmin = true
		f.RecommendedAction = "rail refund amount is not exact in the currency it is recorded in (" + err.Error() + "); record it manually"
		return f, true
	}
	originalID := original.ID
	action := &RecordRefundAction{
		Rail:              original.Rail,
		TransactionID:     t.TransactionID,
		AmountCents:       int64(minor),
		Currency:          currency,
		PurchasedAt:       t.OccurredAt,
		RefundedPaymentID: &originalID,
		SubscriptionID:    original.SubscriptionID,
		CustomerID:        original.CustomerID,
		Metadata: map[string]any{
			"reconcile_refund_backfill": true,
			"provider":                  string(provider),
		},
	}
	t.recordCurrencyProvenance(action.Metadata, inherited, "inherited_from_refunded_payment")
	if sub := original.SubscriptionID; sub != nil {
		if s, ok := corr.local.byID[*sub]; ok && s.PriceID != nil {
			action.PriceID = *s.PriceID
		}
	}

	if traits.RailRefundRule {
		// The rail's own rule qualifies its refunds; this pass has none.
		f.Status, f.RequiresAdmin = FindingStatusRequiresReview, true
		f.RecommendedAction = "the provider's refund rule is unavailable to this pass; review the refund before recording it"
		return f, true
	}
	f.Apply = &ApplyAction{RecordRefund: action}
	return f, true
}

func makePS6(provider Provider, t *RemoteTransaction, corr *correlator, paymentsByTxnID map[string]*LocalPayment, traits ProviderTraits) (Finding, bool) {
	if traits.IgnoresWonDisputes {
		var dispute struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(t.Raw, &dispute) == nil && dispute.Status == "won" {
			return Finding{}, false
		}
	}
	sub, how, _ := corr.subForTxn(provider, t)
	if sub == nil {
		// Try via the disputed charge's local payment.
		bc := decodeBreadcrumbs(t.Raw)
		if bc.Charge != "" {
			if p := paymentsByTxnID[bc.Charge]; p != nil && p.SubscriptionID != nil {
				if s, ok := corr.local.byID[*p.SubscriptionID]; ok {
					sub, how = s, "disputed_charge"
				}
			}
		}
	}
	if sub == nil || !sub.IsLive() {
		return Finding{}, false // chargeback against a dead/unknown subscription is history, not drift
	}
	localEv := localSubEvidence(sub)
	localEv["correlated_via"] = how
	f := Finding{
		Provider:          provider,
		Type:              FindingChargebackActiveSub,
		SubjectKey:        t.TransactionID,
		Severity:          SeverityCritical,
		Status:            FindingStatusAdminRequired,
		RequiresAdmin:     true,
		LocalEvidence:     localEv,
		RemoteEvidence:    remoteTxnEvidence(t),
		RecommendedAction: "chargeback received while the subscription is still active; revoke_access ends its access, or fight the dispute at the provider and dismiss",
	}
	f.LocalEvidence[recommend.EvidenceKey] = recommend.RevokeSubscriptionAccessRec(billing.SubscriptionID(sub.ID), billing.CustomerID(sub.CustomerID)).Map()
	return f, true
}

// operationRef spells a purchase memo's local id, a collection's UUID, as its
// wire id; a memo that is not a UUID stays verbatim.
func operationRef(memoLocalID string) string {
	if u, err := uuid.Parse(memoLocalID); err == nil {
		return billing.ProviderOperationID(u).String()
	}
	return memoLocalID
}
