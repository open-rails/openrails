package merchants

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/gen"
)

// WithFakeProviders names the fake providers this deployment wires (loopback
// gateways, test transports): beside any of them a live PSP is refused.
func (s *Service) WithFakeProviders(names ...string) *Service {
	if s != nil {
		s.fakeProviders = append(s.fakeProviders, names...)
	}
	return s
}

// WithEffectiveConfig installs a live deployment configuration reader so
// fake-provider guards (e.g. loopback HyperSwitch fixture URLs updated in
// Vault) stay current across hot reloads.
func (s *Service) WithEffectiveConfig(fn func() *billing.Config) *Service {
	if s != nil {
		s.effectiveConfigFn = fn
	}
	return s
}

func (s *Service) currentFakeProviders() []string {
	if s == nil {
		return nil
	}
	var cfgFakes []string
	if s.effectiveConfigFn != nil {
		cfgFakes = config.FakeProviders(s.effectiveConfigFn())
	} else {
		cfgFakes = s.bootFakeProviders
	}
	if len(cfgFakes) == 0 && len(s.fakeProviders) == 0 {
		return nil
	}
	out := make([]string, 0, len(cfgFakes)+len(s.fakeProviders))
	out = append(out, cfgFakes...)
	out = append(out, s.fakeProviders...)
	slices.Sort(out)
	return slices.Compact(out)
}

// environmentRefusal is why a PSP on rail in environment cannot serve: a
// live PSP never talks to a fake provider. "" when it can.
func (s *Service) environmentRefusal(rail, environment string) string {
	if fakes := s.currentFakeProviders(); config.LiveEnvironment(rail, environment) && len(fakes) > 0 {
		return fmt.Sprintf("a live PSP never talks to a fake provider (%s)", strings.Join(fakes, ", "))
	}
	return ""
}

// MerchantEnvironment returns the merchant book's environment (live or test)
// and its paired twin ID, if any, serving warm reads from the write-invalidated
// merchant cache.
func (s *Service) MerchantEnvironment(ctx context.Context, id billing.MerchantID) (billing.MerchantEnvironment, *billing.MerchantID, error) {
	if s == nil || s.database == nil {
		return billing.MerchantEnvironmentLive, nil, nil
	}
	entry, found, err := s.loadDirectoryEntry(ctx, id)
	if err != nil {
		return "", nil, err
	}
	if !found {
		return "", nil, billing.ErrMerchantNotFound
	}
	return entry.env, cloneMerchantIDPtr(entry.pairedID), nil
}

// merchantEnvironmentFresh reads the merchant book's environment directly from
// the directory table without consulting the read cache, used by admin write
// guards.
func (s *Service) merchantEnvironmentFresh(ctx context.Context, id billing.MerchantID) (billing.MerchantEnvironment, *billing.MerchantID, error) {
	if s == nil || s.database == nil {
		return billing.MerchantEnvironmentLive, nil, nil
	}
	row, err := s.database.GenDirectory().GetMerchantEnvironment(ctx, id.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, billing.ErrMerchantNotFound
	}
	if err != nil {
		return "", nil, err
	}
	env, err := billing.NormalizeMerchantEnvironment(billing.MerchantEnvironment(row.Environment))
	if err != nil {
		return "", nil, err
	}
	return env, pairedMerchantID(row.PairedMerchantID), nil
}

// merchantEnvironmentRefusal checks the merchant book's live/test firewall
// and deployment fake-provider guards for rail in environment.
func (s *Service) merchantEnvironmentRefusal(ctx context.Context, id billing.MerchantID, rail, environment string) (string, error) {
	if s != nil && s.database != nil && !id.IsZero() {
		merchantEnv, _, err := s.merchantEnvironmentFresh(ctx, id)
		if err != nil && !errors.Is(err, billing.ErrMerchantNotFound) {
			return "", err
		}
		if err == nil {
			if verr := config.ValidatePSPMerchantEnvironment(merchantEnv, rail, environment); verr != nil {
				return verr.Error(), nil
			}
		}
	}
	if why := s.environmentRefusal(rail, environment); why != "" {
		return why, nil
	}
	return "", nil
}

// sameOrPairedMerchant reports whether a and b are the same merchant book or a
// paired live/test twin sharing one merchant identity.
func (s *Service) sameOrPairedMerchant(ctx context.Context, q *gen.Queries, a, b uuid.UUID) (bool, error) {
	if a == b {
		return true, nil
	}
	if q == nil || a == uuid.Nil || b == uuid.Nil {
		return false, nil
	}
	row, err := q.GetMerchantEnvironment(ctx, a)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return row.PairedMerchantID != nil && *row.PairedMerchantID == b, nil
}
