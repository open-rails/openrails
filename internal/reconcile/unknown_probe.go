package reconcile

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/shared/normalize"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Per-subscription provider probes are snapshot sources for the one decision
// core: a probe answers provider truth for one subscription as a narrow
// RemoteSnapshot and never decides. Read-only by construction.

// ProbeSubject identifies one `unknown` subscription for a per-sub probe.
type ProbeSubject struct {
	// LocalID is the OpenRails subscription id — stamped as the NMI order
	// reference (orderid/ponumber) at signup and inherited by every rebill,
	// which is what makes per-period charge lookups possible.
	LocalID uuid.UUID
	// RailSubscriptionID is the provider-side handle (required).
	RailSubscriptionID string
	// PeriodEnd bounds the charge probe; nil (legacy import with no local
	// period evidence) skips the charge lookup — the roster read alone answers.
	PeriodEnd *time.Time
	// PeriodStart, when known, bounds the renewal alignment slack to half
	// the period (AlignmentSlack).
	PeriodStart *time.Time
	// ObservedAt is the owning reconcile clock at the provider-read boundary.
	// A zero value preserves the standalone prober's physical-clock default.
	ObservedAt time.Time
}

func probeObservedAt(subj ProbeSubject) time.Time {
	if !subj.ObservedAt.IsZero() {
		return subj.ObservedAt.UTC()
	}
	return time.Now().UTC() //openrails:clock standalone default; reconcile passes the observation time
}

// SubscriptionProber resolves provider truth for ONE subscription when the
// windowed bulk fetch could not cover it (NULL period end, evidence outside the
// window, non-exhaustive roster). Implementations MUST be read-only.
type SubscriptionProber interface {
	ProbeSubscription(ctx context.Context, subj ProbeSubject) (*RemoteSnapshot, error)
}

// NMISubscriptionProber probes one NMI subscription: the period's sale actions
// by order reference (query.php) plus the remote recurring record (v5 GET).
type NMISubscriptionProber struct {
	Client *nmi.NMIClient
}

func (p *NMISubscriptionProber) ProbeSubscription(ctx context.Context, subj ProbeSubject) (*RemoteSnapshot, error) {
	if p.Client == nil {
		return nil, errors.New("nmi client not configured")
	}
	if strings.TrimSpace(subj.RailSubscriptionID) == "" {
		return nil, errors.New("rail subscription id is required")
	}
	now := probeObservedAt(subj)
	snap := &RemoteSnapshot{
		Provider:  ProviderNMI,
		FetchedAt: now,
		// Per-subscription scope: the v5 GET's tombstone IS authoritative
		// absence at NMI (canceled records are deleted), so this one-row
		// roster is exhaustive FOR THIS SUBJECT; its E_NOT_FOUND is not.
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: Capabilities{Subscriptions: true, Transactions: subj.PeriodEnd != nil},
	}

	if subj.PeriodEnd != nil {
		since := subj.PeriodEnd.UTC().Add(-AlignmentSlack(subj.PeriodStart, subj.PeriodEnd))
		probe, err := p.Client.ProbeSalesByOrderID(ctx, subj.LocalID.String(), since)
		if err != nil {
			return nil, err
		}
		if !probe.SuccessFound {
			bySchedule, err := p.Client.ProbeSalesBySubscriptionID(ctx, subj.RailSubscriptionID, since)
			if err != nil {
				return nil, err
			}
			if bySchedule.SuccessFound || (!probe.DeclineFound && bySchedule.DeclineFound) {
				probe = bySchedule
			}
		}
		snap.Transactions, err = probeSaleTransactions(probe, subj.RailSubscriptionID)
		if err != nil {
			return nil, err
		}
	}

	liveness, err := p.Client.GetRecurringLiveness(ctx, subj.RailSubscriptionID)
	if err != nil {
		return nil, err
	}
	if !liveness.Found && !liveness.Deleted {
		// NMI never held it under this key: no evidence of its state.
		snap.Coverage.SubscriptionsExhaustive, snap.Capabilities.Subscriptions = false, false
	}
	if liveness.Found {
		sub := RemoteSubscription{RailSubscriptionID: subj.RailSubscriptionID, Status: SubscriptionStatusUnknown}
		if liveness.Plan != nil {
			sub.PlanID = strings.TrimSpace(liveness.Plan.ID)
		}
		if !liveness.NextChargeDate.IsZero() {
			next := liveness.NextChargeDate
			sub.NextBillingAt = &next
			// Same convention as the bulk NMI fetcher: a next charge before
			// today's boundary means the record stalled (past_due).
			if next.Before(now.Truncate(24 * time.Hour)) {
				sub.Status = SubscriptionStatusPastDue
			} else {
				sub.Status = SubscriptionStatusActive
			}
		}
		snap.Subscriptions = []RemoteSubscription{sub}
		for i := range snap.Transactions {
			snap.Transactions[i].NextBillingAt = sub.NextBillingAt
		}
	}
	return snap, nil
}

// probeSaleTransactions maps an order-reference sale probe onto snapshot
// transactions. Query filters modification time, so it cannot supply a missing
// action time or turn an older charge into payment for the current period.
func probeSaleTransactions(probe nmi.SaleProbeResult, railSubID string) ([]RemoteTransaction, error) {
	var out []RemoteTransaction
	if len(probe.Sales) > 0 {
		for _, sale := range probe.Sales {
			if sale.TransactionID == "" {
				continue
			}
			t, err := remoteSale(sale, railSubID)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, nil
	}
	if probe.SuccessFound && probe.SuccessTransactionID != "" {
		if err := moneyutil.RequireFiatCurrency(probe.SuccessCurrency); err != nil {
			return nil, err
		}
		if probe.SuccessAt.IsZero() {
			return nil, errors.New("NMI sale has no readable action time")
		}
		amount, err := moneyutil.DecimalToRailMinor(probe.SuccessCurrency, probe.SuccessAmount)
		if err != nil {
			return nil, err
		}
		out = append(out, RemoteTransaction{
			TransactionID:  probe.SuccessTransactionID,
			SubscriptionID: railSubID,
			Type:           TransactionTypeSale,
			Success:        true,
			AmountCents:    int64(amount),
			Currency:       probe.SuccessCurrency,
			OccurredAt:     probe.SuccessAt,
		})
	}
	if probe.DeclineFound {
		if err := moneyutil.RequireFiatCurrency(probe.DeclineCurrency); err != nil {
			return nil, err
		}
		if probe.DeclineAt.IsZero() {
			return nil, errors.New("NMI decline has no readable action time")
		}
		amount, err := moneyutil.DecimalToRailMinor(probe.DeclineCurrency, probe.DeclineAmount)
		if err != nil {
			return nil, err
		}
		out = append(out, RemoteTransaction{
			TransactionID:  probe.DeclineTransactionID,
			SubscriptionID: railSubID,
			Type:           TransactionTypeDecline,
			Success:        false,
			AmountCents:    int64(amount),
			Currency:       probe.DeclineCurrency,
			OccurredAt:     probe.DeclineAt,
			DeclineReason:  probe.DeclineReason,
		})
	}
	return out, nil
}

// StripeSubscriptionProber wraps the per-subscription Stripe read
// (GET /v1/subscriptions/{id}?expand[]=latest_invoice) as a snapshot source.
type StripeSubscriptionProber struct {
	Prober *subscriptions.HTTPStripeLivenessProber
}

func (p *StripeSubscriptionProber) ProbeSubscription(ctx context.Context, subj ProbeSubject) (*RemoteSnapshot, error) {
	if p.Prober == nil {
		return nil, errors.New("stripe prober not configured")
	}
	if strings.TrimSpace(subj.RailSubscriptionID) == "" {
		return nil, errors.New("rail subscription id is required")
	}
	rec, err := p.Prober.ProbeSubscription(ctx, subj.RailSubscriptionID)
	if err != nil {
		return nil, err
	}
	return StripeSnapshotFromLiveness(subj.RailSubscriptionID, rec, probeObservedAt(subj)), nil
}

// StripeSnapshotFromLiveness maps one fetched Stripe subscription record onto a
// narrow RemoteSnapshot for the decider. Shared by the Verifier's probe and
// the webhook fetch-and-converge path.
func StripeSnapshotFromLiveness(railSubID string, rec subscriptions.StripeLivenessRecord, now time.Time) *RemoteSnapshot {
	snap := &RemoteSnapshot{
		Provider:  ProviderStripe,
		FetchedAt: now,
		// Found=false is Stripe's resource_missing: exhaustive for this subject.
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: Capabilities{Subscriptions: true, Transactions: true},
	}
	if !rec.Found {
		return snap
	}
	sub := RemoteSubscription{
		RailSubscriptionID: railSubID,
		Status:             stripeRemoteStatus(rec.Status, rec.LatestInvoiceRetryExhausted),
		RawStatus:          rec.Status,
		Paused:             rec.Status == "paused",
		CustomerID:         rec.CustomerID,
		PlanID:             rec.PriceID,
	}
	if !rec.CurrentPeriodEnd.IsZero() {
		end := rec.CurrentPeriodEnd
		sub.NextBillingAt = &end
	}
	if !rec.CurrentPeriodStart.IsZero() {
		start := rec.CurrentPeriodStart
		sub.PeriodStart = &start
	}
	if !rec.StartedAt.IsZero() {
		began := rec.StartedAt
		sub.StartedAt = &began
	}
	// Only a subscription Stripe ended states its cancel, as the full read
	// does: whose and when.
	if rec.Status == "canceled" || rec.Status == "incomplete_expired" {
		if !rec.CanceledAt.IsZero() {
			at := rec.CanceledAt
			sub.CanceledAt = &at
		}
		sub.CancelKind = stripeCancelKind(rec.CancellationReason)
	}
	snap.Subscriptions = []RemoteSubscription{sub}
	// Invoice settlement is an obligation fact, not a fabricated Charge.
	// Actual cash is verified and recorded from each invoice payment.
	if rec.LatestBill != nil {
		snap.Transactions = append(snap.Transactions, stripeBillFact(*rec.LatestBill))
	}
	// Stripe's failed collection attempt on the latest invoice is decline
	// evidence and the cycle's attempt history, dated by the invoice and named
	// by its charge, else its invoice. It is never money. A dead
	// subscription's failed invoice is no decline in progress, and an unpaid
	// proration (a tier change) is no declined renewal.
	attempt := normalize.FirstNonEmpty(rec.LatestInvoiceTransactionID, rec.LatestInvoiceID)
	if rec.LatestInvoiceCollectionFailed && rec.LatestInvoiceAmountDue > 0 && sub.Status != SubscriptionStatusExpired &&
		!strings.EqualFold(rec.LatestInvoiceBillingReason, "subscription_update") &&
		attempt != "" && !rec.LatestInvoiceCreated.IsZero() {
		snap.Transactions = append(snap.Transactions, RemoteTransaction{
			TransactionID:  "failed:" + attempt,
			SubscriptionID: railSubID,
			Type:           TransactionTypeDecline,
			AmountCents:    rec.LatestInvoiceAmountDue,
			Currency:       rec.LatestInvoiceCurrency,
			OccurredAt:     rec.LatestInvoiceCreated,
		})
	}

	return snap
}

// CCBillSubscriptionProber probes one CCBill subscription via DataLink's
// per-record viewSubscriptionStatus. Read-only by construction.
type CCBillSubscriptionProber struct {
	Client *ccbill.DataLinkClient
}

func (p *CCBillSubscriptionProber) ProbeSubscription(ctx context.Context, subj ProbeSubject) (*RemoteSnapshot, error) {
	if p.Client == nil {
		return nil, errors.New("ccbill datalink client not configured")
	}
	if strings.TrimSpace(subj.RailSubscriptionID) == "" {
		return nil, errors.New("rail subscription id is required")
	}
	res, err := p.Client.ViewSubscriptionStatus(ctx, subj.RailSubscriptionID)
	if err != nil {
		// Includes the unknown-subscription answer: an error keeps the row
		// `unknown`; absence is never fabricated.
		return nil, err
	}
	snap := &RemoteSnapshot{
		Provider:  ProviderCCBill,
		FetchedAt: probeObservedAt(subj),
		// The SMS answer names THIS subscription — exhaustive for this subject.
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: Capabilities{Subscriptions: true},
	}
	sub := RemoteSubscription{
		RailSubscriptionID: subj.RailSubscriptionID,
		RawStatus:          res.RawStatus,
	}
	// Provisional SMS vocabulary (ccbill.SubscriptionStatusResult): "2" active
	// recurring, "1" active non-recurring (no future rebill), "0" inactive.
	// Unrecognized values stay SubscriptionStatusUnknown, so the decider leaves
	// the row unknown rather than acting on a guess.
	sub.Status = SubscriptionStatusUnknown
	if rebilling, verr := res.Rebilling(); verr == nil {
		switch {
		case rebilling:
			sub.Status = SubscriptionStatusActive
		case res.RawStatus == ccbillStatusNotRebilling:
			// Not rebilling, paid time kept (stoppedRebillingOnly).
			sub.Status = SubscriptionStatusCanceled
		default:
			sub.Status = SubscriptionStatusExpired
		}
	}
	if exp, ok := res.ExpiresAt(); ok {
		// Paid-through boundary: the rebill instant for a recurring sub, the
		// runway end for a canceled one.
		e := exp
		sub.NextBillingAt = &e
	}
	// An end is the member's only where the read says so; otherwise its
	// reason is unknown, never a failed payment.
	if sub.Status == SubscriptionStatusCanceled || sub.Status == SubscriptionStatusExpired {
		sub.CancelKind = string(models.CancelTypeUnknown)
		if on, member := ccbillStatusMemberCancel(res); member {
			sub.CancelKind, sub.CanceledAt = string(models.CancelTypeUser), on
		}
	}
	snap.Subscriptions = []RemoteSubscription{sub}
	return snap, nil
}

// Probers are built per merchant with the fetchers (MerchantFetcherBuilder):
// NMI, Stripe and CCBill probe per record; Solana is pull-based and gets none.
