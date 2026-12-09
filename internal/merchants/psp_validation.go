package merchants

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/rails"
)

// probePaymentProviderCredentials checks the PSP's account credentials with
// its provider, read-only. It reports whether a check ran: a rail with no
// check, or a PSP without the credentials one reads, is not probed.
func (s *Service) probePaymentProviderCredentials(ctx context.Context, id billing.MerchantID, p merchantdocs.PSP) (bool, error) {
	if why, err := s.merchantEnvironmentRefusal(ctx, id, p.Rail, p.Environment); err != nil {
		return false, err
	} else if why != "" {
		return false, fmt.Errorf("%w: %s", ErrPSPEnvironmentRefused, why)
	}
	reg, err := s.railsRegistry()
	if err != nil {
		return false, err
	}
	prober, ok := rails.As[rails.CredentialProber](reg, models.Rail(p.Rail))
	if !ok {
		return false, nil
	}
	probed, err := prober.ProbeCredentials(ctx, rails.CredentialProbeRequest{
		MerchantID:  id,
		PSPID:       PspID(p.Rail, p.Environment, p.AccountID),
		Environment: p.Environment,
		AccountID:   p.AccountID,
		CardVault:   p.Custodian,
		Settings:    p.Settings,
		Secrets:     p.Secrets,
	})
	if err != nil {
		return false, mapProbeError(err)
	}
	return probed, nil
}

// mapProbeError turns a rail probe's verdict into this package's refusal,
// keeping the rail's reason.
func mapProbeError(err error) error {
	var limited *rails.ProbeLimitedError
	if errors.As(err, &limited) {
		return &ProbeLimitedError{RetryAfter: max(limited.RetryAfter, time.Second)}
	}
	if errors.Is(err, rails.ErrRawCardDataNotEnabled) {
		return fmt.Errorf("%w: %v", ErrStripeRawCardDataNotEnabled, err)
	}
	var probe *rails.ProbeError
	if errors.As(err, &probe) {
		if probe.Rejected {
			return fmt.Errorf("%w: %v", ErrPSPCredentialsRejected, probe.Err)
		}
		return fmt.Errorf("%w: %v", ErrConfigUnavailable, probe.Err)
	}
	return err
}

// validateCredentialValue applies a rail's format rules to one credential.
func validateCredentialValue(rail, key, value string) error {
	if value == "" {
		return errors.New("empty")
	}
	if validator, ok := rails.As[rails.CredentialValidator](rails.DefaultStatic(), models.Rail(rail)); ok {
		return validator.ValidateCredentialValue(key, value)
	}
	return nil
}
