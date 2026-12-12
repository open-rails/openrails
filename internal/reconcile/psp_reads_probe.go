package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/retry"
)

// probePSPReader reads a rail that looks up subscriptions one at a time.
type probePSPReader struct {
	provider Provider
	psp      uuid.UUID
	prober   SubscriptionProber
	fetcher  RailFetcher
}

func (r probePSPReader) Batch() int { return 50 }

func (r probePSPReader) Read(ctx context.Context, subs []*models.Subscription, now time.Time) map[uuid.UUID]*PSPRead {
	out := make(map[uuid.UUID]*PSPRead, len(subs))
	for _, sub := range subs {
		read := &PSPRead{}
		out[sub.ID] = read
		snap, err := r.prober.ProbeSubscription(ctx, ProbeSubject{LocalID: sub.ID, RailSubscriptionID: sub.RailSubscriptionID,
			Subaccount: sub.CCBillSubacc(), PeriodStart: sub.CurrentPeriodStartsAt, PeriodEnd: sub.CurrentPeriodEndsAt, ObservedAt: now})
		if err != nil {
			read.Err = fmt.Errorf("%s probe: %w", r.provider, err)
			if _, ok := BackoffUntil(err); ok {
				return out
			}
			continue
		}
		// A record a cycle past the one we hold may name only its latest bill.
		// If the account is paced, the regular transaction pull reads the gap.
		if since, ok := missedCycles(sub, snap); ok && r.fetcher != nil && !Paced(r.fetcher) {
			snap, err = r.fetcher.Fetch(ctx, FetchParams{Since: since, Until: now, ObservedAt: now, SubscriptionID: sub.RailSubscriptionID,
				CustomerID: snap.Subscriptions[0].CustomerID, PspID: r.psp.String(), Scope: FetchScopeSkipPlanDiscovery})
			if err != nil {
				read.Err = fmt.Errorf("%s history read: %w", r.provider, err)
				if _, ok := BackoffUntil(err); ok {
					return out
				}
				continue
			}
		}
		read.Snapshot = snap
	}
	return out
}

// ErrWrongProviderAccount marks a per-subscription provider answer stating
// that the subscription does not belong to the configured provider account
// or subaccount (such as CCBill DataLink viewSubscriptionStatus results="-4").
// It is never a provider-wide outage and never auto-cancels the subscription;
// instead, reads isolate the affected subscription into a drift.wrong_account
// merchant incident so catch-up can complete cleanly.
var ErrWrongProviderAccount = errors.New("subscription not on this provider account")

// IsWrongAccount reports whether err indicates that a specific subscription
// does not belong to the configured provider account or subaccount.
func IsWrongAccount(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrWrongProviderAccount) {
		return true
	}
	var wa interface{ WrongProviderAccount() bool }
	return errors.As(err, &wa) && wa.WrongProviderAccount()
}

// isProviderReadOutage reports whether err represents a provider-wide
// transport/outage/auth/rate-limit failure rather than a per-subscription error.
func isProviderReadOutage(err error) bool {
	if err == nil || IsWrongAccount(err) {
		return false
	}
	if _, ok := BackoffUntil(err); ok {
		return true
	}
	if status, ok := httpStatusOf(err); ok && isRetryableHTTPStatus(status) {
		return true
	}
	return retry.IsTransient(err) || isCredentialsRefused(err) || errors.Is(err, ErrProviderUnread)
}

// Verify is Read: a probe is already one subscription's decision read. When
// any row hits a provider backoff, Verify surfaces that backoff so the batch
// pauses cleanly without retrying through lockout/pacing. When no row
// succeeded, Verify fails closed (returning a batch error) unless every failed
// row is a proven permanent per-subscription error.
func (r probePSPReader) Verify(ctx context.Context, subs []*models.Subscription, now time.Time) (map[uuid.UUID]*PSPRead, error) {
	reads := r.Read(ctx, subs, now)
	var firstErr, firstOutage error
	succeeded := false
	allPermanent := true
	for _, sub := range subs {
		read := reads[sub.ID]
		if read == nil {
			allPermanent = false
			continue
		}
		if read.Err == nil {
			succeeded = true
			continue
		}
		if _, ok := BackoffUntil(read.Err); ok {
			return nil, read.Err
		}
		if firstErr == nil {
			firstErr = read.Err
		}
		if !isPermanentPSPReadError(read.Err) && !IsWrongAccount(read.Err) {
			allPermanent = false
			if firstOutage == nil && isProviderReadOutage(read.Err) {
				firstOutage = read.Err
			}
		}
	}
	if succeeded || firstErr == nil {
		return reads, nil
	}
	if allPermanent {
		return reads, nil
	}
	if firstOutage != nil {
		return nil, firstOutage
	}
	return nil, firstErr
}

func (r probePSPReader) ChargeSchedules(context.Context, []string) (map[string]string, error) {
	return nil, errors.New("the PSP cannot identify a schedule by its charge")
}

// missedCycles finds the period before the provider's latest cycle that has
// not been recorded. An unknown local period has its history read from the
// start the provider states.
func missedCycles(sub *models.Subscription, snap *RemoteSnapshot) (time.Time, bool) {
	if snap == nil || len(snap.Subscriptions) != 1 {
		return time.Time{}, false
	}
	remote := snap.Subscriptions[0]
	start := remote.PeriodStart
	if start == nil {
		start = remote.LastBilledAt
	}
	if start == nil {
		return time.Time{}, false
	}
	if sub.CurrentPeriodEndsAt == nil {
		if remote.StartedAt == nil || !start.After(*remote.StartedAt) {
			return time.Time{}, false
		}
		return remote.StartedAt.Add(-48 * time.Hour), true
	}
	if !start.After(*sub.CurrentPeriodEndsAt) {
		return time.Time{}, false
	}
	return sub.CurrentPeriodEndsAt.Add(-48 * time.Hour), true
}
