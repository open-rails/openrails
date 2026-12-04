package merchants

import (
	"slices"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// SEC-29: a rotated-out webhook signing secret verifies only until an explicit
// expiry, the PSP's webhook_overlap_expires_at setting. Rotation records it; a
// declared previous secret must carry it too. No expiry, or an unparsable one,
// means the old secret is refused.
const WebhookOverlapExpiresKey = "webhook_overlap_expires_at"

// A rotated-out PSP webhook signing secret keeps verifying for 24 h, so
// callbacks signed before the rotation don't fail; retire_webhook_overlap
// ends it early.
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

// overlapOpen reports whether the PSP's rotated-out webhook secret still
// verifies.
func (s *Service) overlapOpen(scope PSPScope) bool {
	return !scope.WebhookOverlapUntil.IsZero() && s.now().Before(scope.WebhookOverlapUntil)
}

// webhookSecretKey is the rail's webhook secret slot, which rotation keeps
// verifying as its _previous slot; "" when the rail keeps none.
func webhookSecretKey(reg *rails.Registry, rail string) (current, previous string) {
	if m, ok := rails.As[rails.WebhookOverlapMatcher](reg, models.Rail(rail)); ok {
		return m.WebhookSecretKey(), m.PreviousWebhookSecretKey()
	}
	return "", ""
}

// PreviousWebhookSecretKeys names the webhook secret slots retained during rotation.
var PreviousWebhookSecretKeys = func() []string {
	var out []string
	for _, m := range rails.WithCapability[rails.WebhookOverlapMatcher](rails.DefaultStatic()) {
		if prev := m.PreviousWebhookSecretKey(); prev != "" && !slices.Contains(out, prev) {
			out = append(out, prev)
		}
	}
	return out
}()

// suppliedPrevious refuses a _previous webhook secret: rotation retains it.
func suppliedPrevious(credentials map[string]string) error {
	for _, key := range PreviousWebhookSecretKeys {
		if _, supplied := credentials[key]; supplied {
			return apperr.Invalidf("%s is retained by rotation and cannot be supplied", key).WithParam("credentials")
		}
	}
	return nil
}
