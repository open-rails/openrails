package app

import (
	"context"
	"fmt"

	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

// NewDestructiveAdmissions is the shared admission owner: its trips and
// erasure holds are holding incidents.
func (r *Runtime) NewDestructiveAdmissions(clock clockwork.Clock) *destructive.Admissions {
	return destructive.NewAdmissions(r.DB, clock, intents.BreakerOperations())
}

// WireOneOffDestructiveAdmissions arms a one-off operator runtime (CLI tools
// that write catalog or configuration without starting the server): the
// admission owner, the River producer its incidents' notices and releases
// need, and a writable Vault configuration's fingerprint key.
func (r *Runtime) WireOneOffDestructiveAdmissions(ctx context.Context) error {
	r.DestructiveAdmissions = r.NewDestructiveAdmissions(nil)
	if err := r.BindRiverProducer(ctx); err != nil {
		return fmt.Errorf("destructive admission: %w", err)
	}
	if r.MerchantConfig == nil {
		return nil
	}
	vault, ok := r.MerchantConfig.Source().(*merchantdocs.VaultSource)
	if !ok {
		return nil
	}
	key, err := vault.FingerprintKey(ctx)
	if err != nil {
		return fmt.Errorf("configuration admission: %w", err)
	}
	return r.MerchantConfig.SetDestructiveAdmissions(r.DestructiveAdmissions, key)
}
