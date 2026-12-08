package merchants

import (
	"maps"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/rails"
)

// PostureConfigs converts a merchant's PSP document set into the rail-agnostic
// posture config map consumed by rails.ConfigPostureRegistrar.
func PostureConfigs(set merchantdocs.Set) map[string]rails.PSPPostureConfig {
	if len(set.PSPs) == 0 {
		return nil
	}
	out := make(map[string]rails.PSPPostureConfig, len(set.PSPs))
	for key, doc := range set.PSPs {
		p := doc.Value
		out[key] = rails.PSPPostureConfig{
			Key:         key,
			ID:          PspID(p.Rail, p.Environment, p.AccountID),
			Rail:        models.Rail(p.Rail),
			Environment: p.Environment,
			AccountID:   p.AccountID,
			CardVault:   p.Custodian,
			Archived:    p.Archived,
			Secrets:     maps.Clone(p.Secrets),
		}
	}
	return out
}

// SyncConfigPosture notifies every registered rails.ConfigPostureRegistrar of
// a merchant's loaded/changed PSP declarations.
func SyncConfigPosture(reg *rails.Registry, id billing.MerchantID, previous, current merchantdocs.Set) {
	if reg == nil {
		return
	}
	prevCfg := PostureConfigs(previous)
	currCfg := PostureConfigs(current)
	for _, registrar := range rails.WithCapability[rails.ConfigPostureRegistrar](reg) {
		registrar.SyncConfigPosture(id, prevCfg, currCfg)
	}
}

// SyncConfigPosture notifies this service's registered rails of loaded/changed
// PSP declarations.
func (s *Service) SyncConfigPosture(id billing.MerchantID, previous, current merchantdocs.Set) {
	if s == nil {
		return
	}
	SyncConfigPosture(s.rails, id, previous, current)
}
