package checkout

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/abuse"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/paymentpage"
)

// CardAttemptsBlockedError refuses a card attempt while the customer is
// blocked by the card-testing ledger.
type CardAttemptsBlockedError struct{ RetryAfter time.Duration }

func (e *CardAttemptsBlockedError) Error() string {
	return fmt.Sprintf("purchase: too many declined card attempts; retry after %s", e.RetryAfter)
}

// GuardCardAttempt refuses a card attempt while the customer or their client
// address is blocked by the card-testing ledger. Saved cards bypass it when
// the customer has no declines in either window.
func (s *Collector) GuardCardAttempt(ctx context.Context, user *CustomerIdentity, saved bool) error {
	if s == nil || s.deps == nil || s.deps.cardFailures == nil || user == nil {
		return nil
	}
	id, ok := merchant.FromContext(ctx)
	if !ok || id.IsZero() {
		return nil
	}
	if saved && !s.deps.cardFailures.HasFailures(ctx, id.UUID(), abuse.CustomerSubject(user.ID)) {
		return nil
	}
	if wait, blocked := s.deps.cardFailures.Blocked(ctx, id.UUID(), abuse.CustomerSubject(user.ID), abuse.AddressSubject(user.ClientIP)); blocked {
		return &CardAttemptsBlockedError{RetryAfter: wait}
	}
	return nil
}

// NoteCardAttempt counts a declined card against the customer, their client
// address and the merchant.
func (s *Collector) NoteCardAttempt(ctx context.Context, user *CustomerIdentity) {
	if s == nil || s.deps == nil || s.deps.cardFailures == nil || user == nil {
		return
	}
	id, ok := merchant.FromContext(ctx)
	if !ok || id.IsZero() {
		return
	}
	s.deps.cardFailures.Record(ctx, id.UUID(), abuse.CustomerSubject(user.ID), abuse.AddressSubject(user.ClientIP), abuse.MerchantSubject)
}

// clientNetwork is the keyed hash of the network the customer pays from,
// which their attempt records; empty when unknown.
func (s *Collector) clientNetwork(ctx context.Context, user *CustomerIdentity) string {
	if s == nil || s.deps == nil || s.deps.cardFailures == nil || user == nil {
		return ""
	}
	id, ok := merchant.FromContext(ctx)
	if !ok || id.IsZero() {
		return ""
	}
	return s.deps.cardFailures.Network(ctx, id.UUID(), user.ClientIP)
}

// cardAttemptFailed reports a provider refusal, never a transport ambiguity.
func cardAttemptFailed(err error) bool {
	var pmErr *payments.PaymentMethodError
	if errors.As(err, &pmErr) {
		return true
	}
	return false
}

// paymentPage reports an invoice page of the payment page (/pay/...): a
// redirect PSP or bank challenge started there comes back inside it, framed
// or not.
func (s *Collector) paymentPage(raw string) bool {
	if s == nil || s.deps == nil || s.deps.checkoutOrigin == nil {
		return false
	}
	origin, ok := config.URLOrigin(raw)
	u, err := url.Parse(strings.TrimSpace(raw))
	return ok && err == nil && u.User == nil && origin != "" && origin == s.deps.checkoutOrigin() && strings.HasPrefix(u.Path, paymentpage.PagePrefix)
}

// validateReturnURLs refuses redirect targets outside the merchant's return
// origins and the payment page.
func (s *Collector) validateReturnURLs(ctx context.Context, urls ...string) error {
	var allowed []string
	if s != nil && s.deps != nil && s.deps.returnOrigins == nil {
		allowed = config.ReturnOrigins(s.deps.config, "", nil)
	} else if s != nil && s.deps != nil {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		if allowed, err = s.deps.returnOrigins(ctx, mid); err != nil {
			return err
		}
	}
	for _, raw := range urls {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if s == nil || s.deps == nil || !config.ReturnURLAllowed(allowed, raw) && !s.paymentPage(raw) {
			return fmt.Errorf("%w: return URL origin is not allowed", ErrCollectionValidation)
		}
	}
	return nil
}
