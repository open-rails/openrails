package nmi

import (
	"context"
	"errors"
	"strings"
	"time"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// SubscriptionProber probes one NMI subscription: the period's sale actions
// by order reference (query.php) plus the remote recurring record (v5 GET).
type SubscriptionProber struct {
	Client *nmiint.NMIClient
}

func (p *SubscriptionProber) ProbeSubscription(ctx context.Context, subj reconcile.ProbeSubject) (*reconcile.RemoteSnapshot, error) {
	if p.Client == nil {
		return nil, errors.New("nmi client not configured")
	}
	if strings.TrimSpace(subj.RailSubscriptionID) == "" {
		return nil, errors.New("rail subscription id is required")
	}
	now := reconcile.ProbeObservedAt(subj)
	snap := &reconcile.RemoteSnapshot{
		Provider:  reconcile.ProviderNMI,
		FetchedAt: now,
		// Per-subscription scope: the v5 GET's tombstone IS authoritative
		// absence at NMI (canceled records are deleted), so this one-row
		// roster is exhaustive FOR THIS SUBJECT; its E_NOT_FOUND is not.
		Coverage:     reconcile.SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: reconcile.Capabilities{Subscriptions: true, Transactions: subj.PeriodEnd != nil},
	}

	if subj.PeriodEnd != nil {
		since := subj.PeriodEnd.UTC().Add(-reconcile.AlignmentSlack(subj.PeriodStart, subj.PeriodEnd))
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
		sub := reconcile.RemoteSubscription{RailSubscriptionID: subj.RailSubscriptionID, Status: reconcile.SubscriptionStatusUnknown}
		if liveness.Subscription != nil {
			sub.CustomerID = strings.TrimSpace(liveness.Subscription.CustomerVaultID)
			sub.Amount = liveness.Subscription.DeclaredAmount()
			sub.Paused = liveness.Subscription.Paused()
			sub.Raw = reconcile.RawJSON(map[string]any{"source": "nmi_recurring_v5", "subscription": *liveness.Subscription})
		}
		if liveness.Plan != nil {
			sub.PlanID = strings.TrimSpace(liveness.Plan.ID)
		}
		if sub.Paused {
			// A paused NMI schedule bills nothing and its rolling next_billing_date
			// is not a paid period end.
			sub.Status = reconcile.SubscriptionStatusUnknown
			sub.RawStatus = "paused"
		} else if !liveness.NextChargeDate.IsZero() {
			next := liveness.NextChargeDate
			sub.NextBillingAt = &next
			// Same convention as the bulk NMI fetcher: a next charge before
			// today's boundary means the record stalled (past_due).
			if next.Before(now.Truncate(24 * time.Hour)) {
				sub.Status = reconcile.SubscriptionStatusPastDue
			} else {
				sub.Status = reconcile.SubscriptionStatusActive
			}
		}
		snap.Subscriptions = []reconcile.RemoteSubscription{sub}
		for i := range snap.Transactions {
			snap.Transactions[i].NextBillingAt = sub.NextBillingAt
		}
	}
	return snap, nil
}

// probeSaleTransactions maps an order-reference sale probe onto snapshot
// transactions. Query filters modification time, so it cannot supply a missing
// action time or turn an older charge into payment for the current period.
func probeSaleTransactions(probe nmiint.SaleProbeResult, railSubID string) ([]reconcile.RemoteTransaction, error) {
	var out []reconcile.RemoteTransaction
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
		out = append(out, reconcile.RemoteTransaction{
			TransactionID:  probe.SuccessTransactionID,
			SubscriptionID: railSubID,
			Type:           reconcile.TransactionTypeSale,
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
		out = append(out, reconcile.RemoteTransaction{
			TransactionID:  probe.DeclineTransactionID,
			SubscriptionID: railSubID,
			Type:           reconcile.TransactionTypeDecline,
			Success:        false,
			AmountCents:    int64(amount),
			Currency:       probe.DeclineCurrency,
			OccurredAt:     probe.DeclineAt,
			DeclineReason:  probe.DeclineReason,
		})
	}
	return out, nil
}
