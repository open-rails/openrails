package reconcile

import (
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestConcludeProvider(t *testing.T) {
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	sub := func(status models.SubscriptionStatus, access time.Duration) *AccessSubject {
		s := &models.Subscription{Status: status, Rail: models.RailNMI, RailSubscriptionID: "sched", StartedAt: at(-60 * day)}
		if status == models.StatusCanceled {
			s.EndedAt = at(access)
		} else {
			s.CurrentPeriodEndsAt = at(access)
		}
		return &AccessSubject{Sub: s, hours: 168}
	}
	live := func(next, paid *time.Time) billing.AccessProvider {
		return billing.AccessProvider{Status: billing.AccessProviderLive, NextChargeAt: next, PaidThrough: paid}
	}
	ended := func(paid *time.Time) billing.AccessProvider {
		return billing.AccessProvider{Status: billing.AccessProviderEnded, PaidThrough: paid}
	}
	for _, c := range []struct {
		name    string
		s       *AccessSubject
		v       billing.AccessProvider
		verdict billing.AccessVerdict
		change  billing.AccessChange
		ends    bool
		cut     *time.Time
		cover   *paidCover
	}{
		{"live schedule ahead", sub(models.StatusActive, 4*day), live(at(4*day), at(4*day)), billing.AccessCurrent, "", false, nil, nil},
		{"rebilling with no date", sub(models.StatusActive, 4*day), live(nil, nil), billing.AccessCurrent, "", false, nil, nil},
		{"next charge before the record", sub(models.StatusActive, 200*day), live(at(day), nil), billing.AccessConflict, billing.AccessChangeShorten, false, at(day), nil},
		{"payments short of the record", sub(models.StatusUnverified, 200*day), live(at(10*day), at(-3*day)), billing.AccessConflict, billing.AccessChangeShorten, false, at(0), nil},
		{"ended, its paid time kept", sub(models.StatusActive, 4*day), ended(at(4 * day)), billing.AccessEnded, "", true, nil, nil},
		{"ended past what was paid", sub(models.StatusActive, 30*day), ended(at(-5 * day)), billing.AccessEnded, billing.AccessChangeShorten, true, at(0), nil},
		{"runway no payment covers", sub(models.StatusCanceled, 200*day), ended(at(-13 * day)), billing.AccessEnded, billing.AccessChangeShorten, false, at(0), nil},
		{"ended here and there", sub(models.StatusCanceled, 3*day), ended(at(3 * day)), billing.AccessEnded, "", false, nil, nil},
		{"canceled here, billed there", sub(models.StatusCanceled, 3*day), live(at(3*day), at(3*day)), billing.AccessConflict, "", false, nil, nil},
		{"live, nothing covers now", sub(models.StatusActive, -2*day), live(at(-2*day), at(-2*day)), billing.AccessLegacyClaim, "", false, nil, nil},
		{"unknown state", sub(models.StatusActive, 4*day), billing.AccessProvider{Status: billing.AccessProviderUnknown}, billing.AccessLegacyClaim, "", false, nil, nil},
		{"live, no approved charge since its start", sub(models.StatusUnverified, 200*day), live(at(10*day), nil), billing.AccessLegacyClaim, "", false, nil, &paidCover{none: true}},
		{"paid by its latest charge", sub(models.StatusUnverified, 200*day), live(at(10*day), nil), billing.AccessConflict, billing.AccessChangeShorten, false, at(4 * day), &paidCover{start: now.Add(-3 * day), end: now.Add(4 * day)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := concludeProvider(c.s, c.v, &RemoteSnapshot{FetchedAt: now}, c.cover, now)
			if l.Verdict != c.verdict {
				t.Fatalf("verdict %s, want %s (%s)", l.Verdict, c.verdict, l.Reason)
			}
			if got := changeOf(l); got != c.change {
				t.Fatalf("change %q, want %q", got, c.change)
			}
			if l.ends != c.ends {
				t.Fatalf("ends %v, want %v", l.ends, c.ends)
			}
			if c.cut != nil && !l.AccessEndsAt.Equal(*c.cut) {
				t.Fatalf("access ends %s, want %s", l.AccessEndsAt, c.cut)
			}
			if c.cover != nil && !c.cover.none && (l.from == nil || !l.from.Equal(c.cover.start)) {
				t.Fatalf("paid from %v, want the paying charge %s", l.from, c.cover.start)
			}
		})
	}
}

func changeOf(l AccessLine) billing.AccessChange {
	if l.Change == nil {
		return ""
	}
	return *l.Change
}
