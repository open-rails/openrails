package merchants

import (
	"fmt"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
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
