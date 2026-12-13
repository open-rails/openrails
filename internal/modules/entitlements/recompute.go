package entitlements

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

const (
	renewalGraceCap      = 24 * time.Hour
	renewalGraceFloor    = 2 * time.Hour
	renewalGraceFraction = 10
)

// RenewalGraceDuration returns the bounded renewal grace allowance for a
// billing period: min(24h, max(2h, period/10)). An unknown or non-positive
// period defaults to the 24h cap (fail-open).
func RenewalGraceDuration(period time.Duration) time.Duration {
	if period <= 0 {
		return renewalGraceCap
	}
	return min(renewalGraceCap, max(renewalGraceFloor, period/renewalGraceFraction))
}

// DunningAccessPolicy holds the merchant's access rules during dunning and
// held engine renewals.
type DunningAccessPolicy struct {
	SuspendDuringDunning bool
	SuspendWhenHeld      bool
}

// LoadDunningAccessPolicy loads the merchant's dunning access policy from
// merchant configuration. Missing merchant settings default to fail-open
// (access kept during dunning and held renewals).
func LoadDunningAccessPolicy(ctx context.Context, d *db.DB) (DunningAccessPolicy, error) {
	if d == nil || d.MerchantConfig() == nil {
		return DunningAccessPolicy{}, nil
	}
	cfg, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		if errors.Is(err, merchantconfig.ErrNoSettings) {
			return DunningAccessPolicy{}, nil
		}
		return DunningAccessPolicy{}, fmt.Errorf("load dunning policy for access read: %w", err)
	}
	pol, err := collection.PolicyOf(cfg.DunningPolicy)
	if err != nil {
		return DunningAccessPolicy{}, fmt.Errorf("parse dunning policy for access read: %w", err)
	}
	return DunningAccessPolicy{
		SuspendDuringDunning: pol.SuspendAccess,
		SuspendWhenHeld:      pol.SuspendWhenHeld,
	}, nil
}

type paidSpan struct {
	start time.Time
	end   time.Time
}

type purchaseStackItem struct {
	idx      int
	anchor   time.Time
	sourceID string
	duration time.Duration
}

type stackedSlot struct {
	start time.Time
	end   time.Time
}

// stackDurationPurchases deterministically orders finite duration purchases by
// (anchor ASC, sourceID ASC) and stacks each sequentially after earlier
// purchases and any overlapping live finite paid non-purchase window.
func stackDurationPurchases(items []purchaseStackItem, paidSpans []paidSpan) []stackedSlot {
	if len(items) == 0 {
		return nil
	}
	ordered := make([]purchaseStackItem, len(items))
	copy(ordered, items)
	slices.SortFunc(ordered, func(a, b purchaseStackItem) int {
		if a.anchor.Before(b.anchor) {
			return -1
		}
		if a.anchor.After(b.anchor) {
			return 1
		}
		if a.sourceID < b.sourceID {
			return -1
		}
		if a.sourceID > b.sourceID {
			return 1
		}
		return a.idx - b.idx
	})
	slots := make([]stackedSlot, len(items))
	var cursor time.Time
	for _, it := range ordered {
		start := it.anchor.UTC()
		if !cursor.IsZero() && cursor.After(start) {
			start = cursor
		}
		for {
			advanced := false
			for _, sp := range paidSpans {
				if !sp.start.After(start) && sp.end.After(start) {
					start = sp.end
					advanced = true
				}
			}
			if !advanced {
				break
			}
		}
		end := start.Add(it.duration)
		slots[it.idx] = stackedSlot{start: start, end: end}
		cursor = end
	}
	return slots
}

func sameTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.UTC().Equal(b.UTC())
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
