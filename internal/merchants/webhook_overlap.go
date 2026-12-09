package merchants

import (
	"strings"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/secretset"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// A rotated-out PSP webhook signing secret or token keeps verifying for 24 h,
// so callbacks signed before the rotation don't fail; revoke_webhook_secret_id
// ends a retiring entry early.
const webhookSecretOverlap = 24 * time.Hour

// A managed Stripe endpoint's outgoing secret keeps verifying for a week.
const managedEndpointOverlap = 7 * 24 * time.Hour

// WithClock sets the clock that bounds webhook secret overlaps.
func (s *Service) WithClock(clock clockwork.Clock) *Service {
	if s != nil && clock != nil {
		s.clock = clock
	}
	return s
}

func (s *Service) now() time.Time {
	if s == nil {
		return timeutil.FirstClock().Now()
	}
	return timeutil.FirstClock(s.clock).Now()
}

// webhookSecretKey is the rail's rotating webhook secret slot; "" when the rail
// has none.
func webhookSecretKey(rail string) string {
	if m, ok := rails.As[rails.WebhookOverlapMatcher](rails.DefaultStatic(), models.Rail(rail)); ok {
		return m.WebhookSecretKey()
	}
	return ""
}

// resolveWebhookRing returns a deep copy of p's webhook secret ring synced with
// p.Secrets[webhookKey] and any file-declared RetiringWebhookSecrets. Returns
// nil when the rail has no rotating webhook secret or none is configured.
func resolveWebhookRing(p merchantdocs.PSP, updatedAt time.Time) *secretset.Ring {
	key := webhookSecretKey(p.Rail)
	if key == "" {
		return nil
	}
	ring := p.WebhookSecretRing.Clone()
	if ring == nil {
		ring = &secretset.Ring{}
	}
	scope := p.Rail + ":" + p.AccountID
	created := updatedAt.UTC().Truncate(time.Microsecond)
	secretVal := strings.TrimSpace(p.Secrets[key])
	if secretVal != "" {
		if ring.Current == nil || strings.TrimSpace(ring.Current.Value) != secretVal {
			ring.Current = &secretset.Entry{
				ID:        secretset.DeterministicEntryID(scope+":current", secretVal),
				Value:     secretVal,
				Hint:      secretset.MaskHint(secretVal),
				CreatedAt: created,
			}
		} else {
			if ring.Current.ID == "" {
				ring.Current.ID = secretset.DeterministicEntryID(scope+":current", secretVal)
			}
			if ring.Current.Hint == "" {
				ring.Current.Hint = secretset.MaskHint(secretVal)
			}
		}
	} else {
		ring.Current = nil
	}
	if len(ring.Retiring) == 0 && len(p.RetiringWebhookSecrets) > 0 {
		for _, r := range p.RetiringWebhookSecrets {
			val := strings.TrimSpace(r.Value)
			if val == "" || r.ExpiresAt.IsZero() {
				continue
			}
			exp := r.ExpiresAt.UTC().Truncate(time.Microsecond)
			ring.Retiring = append(ring.Retiring, secretset.Entry{
				ID:        secretset.DeterministicEntryID(scope+":retiring:"+exp.Format(time.RFC3339Nano), val),
				Value:     val,
				Hint:      secretset.MaskHint(val),
				CreatedAt: created,
				ExpiresAt: &exp,
			})
		}
	}
	if ring.IsEmpty() {
		return nil
	}
	return ring
}
