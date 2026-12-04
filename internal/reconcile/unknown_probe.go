package reconcile

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/normalize"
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

// ProbeObservedAt returns the observation timestamp for subj, defaulting to
// the current UTC clock when unset.
func ProbeObservedAt(subj ProbeSubject) time.Time {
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

var (
	nmiProberFactoryMu sync.RWMutex
	nmiProberFactory   func(client any) SubscriptionProber
)

// RegisterNMIProberFactory registers the NMI rail adapter's SubscriptionProber
// constructor so legacy callers constructing NMISubscriptionProber keep
// working without package reconcile importing the NMI client package.
func RegisterNMIProberFactory(fn func(client any) SubscriptionProber) {
	nmiProberFactoryMu.Lock()
	defer nmiProberFactoryMu.Unlock()
	nmiProberFactory = fn
}

// NMISubscriptionProber delegates per-subscription NMI probing to the
// registered NMI rail adapter.
type NMISubscriptionProber struct {
	Client any
}

func (p *NMISubscriptionProber) ProbeSubscription(ctx context.Context, subj ProbeSubject) (*RemoteSnapshot, error) {
	nmiProberFactoryMu.RLock()
	fn := nmiProberFactory
	nmiProberFactoryMu.RUnlock()
	if fn == nil {
		return nil, errors.New("nmi subscription prober not registered")
	}
	prober := fn(p.Client)
	if prober == nil {
		return nil, errors.New("nmi client not configured")
	}
	return prober.ProbeSubscription(ctx, subj)
}

// StripeRemoteStatus maps a Stripe-owned subscription's status. Stripe runs
// the retries of the subscriptions it owns, so its word is final: unpaid
// grants nothing, and past_due is live only while Stripe will still retry the
// open invoice.
func StripeRemoteStatus(status string, retryExhausted bool) SubscriptionStatus {
	switch status {
	case "active", "trialing":
		return SubscriptionStatusActive
	case "canceled":
		return SubscriptionStatusCanceled
	case "incomplete_expired", "unpaid":
		return SubscriptionStatusExpired
	case "past_due":
		if retryExhausted {
			return SubscriptionStatusExpired
		}
		return SubscriptionStatusPastDue
	default: // incomplete, anything new
		return SubscriptionStatusUnknown
	}
}

// StripeCancelKind is why Stripe says a subscription ended, in OpenRails'
// cancel vocabulary; "" when it does not say.
func StripeCancelKind(reason string) string {
	switch reason {
	case "cancellation_requested":
		return string(models.CancelTypeUser)
	case "payment_failed":
		return string(models.CancelTypeExpired)
	case "payment_disputed":
		return string(models.CancelTypeChargeback)
	}
	return ""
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
		Status:             StripeRemoteStatus(rec.Status, rec.LatestInvoiceRetryExhausted),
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
		sub.CancelKind = StripeCancelKind(rec.CancellationReason)
	}
	snap.Subscriptions = []RemoteSubscription{sub}
	// Invoice settlement is an obligation fact, not a fabricated Charge.
	// Actual cash is verified and recorded from each invoice payment.
	if rec.LatestBill != nil {
		snap.Transactions = append(snap.Transactions, StripeBillFact(*rec.LatestBill))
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
