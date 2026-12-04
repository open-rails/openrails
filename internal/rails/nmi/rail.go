// Package nmi implements the NMI payment rail adapter and its runtime
// capabilities.
package nmi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

const credentialProbeTimeout = 15 * time.Second

// Deps supplies the runtime collaborators used by the NMI rail adapter.
type Deps struct {
	DB           *db.DB
	MerchantsFn  func() *merchants.Service
	NMIClients   *railresolve.NMIFactory
	NMIClientsFn func() *railresolve.NMIFactory
	DispatcherFn func() *webhooks.WebhookDispatcher
	Log          *slog.Logger
}

// Rail is the concrete NMI payment rail adapter.
type Rail struct {
	rails.StaticRail
	deps   Deps
	vaults reconcile.NMIVaultRosters
}

// New constructs the NMI rail adapter.
func New(deps Deps) *Rail {
	return &Rail{
		StaticRail: rails.StaticRailFor(models.RailNMI),
		deps:       deps,
	}
}

func (r *Rail) merchants() *merchants.Service {
	if r == nil || r.deps.MerchantsFn == nil {
		return nil
	}
	return r.deps.MerchantsFn()
}

func (r *Rail) dispatcher() *webhooks.WebhookDispatcher {
	if r == nil || r.deps.DispatcherFn == nil {
		return nil
	}
	return r.deps.DispatcherFn()
}

func (r *Rail) nmiClients() *railresolve.NMIFactory {
	if r == nil {
		return nil
	}
	if r.deps.NMIClientsFn != nil {
		return r.deps.NMIClientsFn()
	}
	return r.deps.NMIClients
}

func (r *Rail) resolveScope(ctx context.Context, target rails.PSPTarget) (merchants.PSPScope, error) {
	svc := r.merchants()
	if svc == nil {
		return merchants.PSPScope{}, errors.New("merchant configuration is not wired")
	}
	scope, ok, err := svc.PSPScopeByID(ctx, target.MerchantID, target.ID)
	if err != nil {
		return merchants.PSPScope{}, err
	}
	if !ok {
		return merchants.PSPScope{
			ID:          target.ID,
			Key:         target.Key,
			Rail:        string(target.Rail),
			Environment: target.Environment,
			AccountID:   target.AccountID,
			Declared:    target.Declared,
			Settings:    target.Settings,
		}, nil
	}
	return scope, nil
}

func (r *Rail) armer() *railresolve.NMIArmer {
	return &railresolve.NMIArmer{
		DB:          r.deps.DB,
		MerchantsFn: r.deps.MerchantsFn,
		Factory:     r.nmiClients(),
		Log:         r.deps.Log,
	}
}

// VerifiesPosture reports true: every NMI account proves its environment.
func (r *Rail) VerifiesPosture(string) bool { return true }

// ProbeWrites reports true for NMI sandbox accounts, which prove themselves
// with an authorization and its void.
func (r *Rail) ProbeWrites(environment string) bool {
	return environment == config.EnvironmentSandbox
}

// VerifyPosture proves an NMI PSP's credentials against its declared environment.
func (r *Rail) VerifyPosture(ctx context.Context, target rails.PSPTarget) (rails.PostureResult, error) {
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return rails.PostureResult{CredentialsUnavailable: true}, err
	}
	client, err := r.armer().NMIClient(ctx, target.MerchantID, scope)
	if err != nil {
		return rails.PostureResult{CredentialsUnavailable: true}, err
	}
	if client.LoopbackFixture && !client.Live() {
		return rails.PostureResult{Settled: true}, nil
	}
	return rails.PostureResult{
		Status:  client.VerifyPosture(ctx),
		Check:   client.PostureCheck(),
		Tracked: true,
	}, nil
}

// CheckHeld reports whether the NMI PSP's credentials prevent its writes.
func (r *Rail) CheckHeld(ctx context.Context, target rails.PSPTarget) (bool, error) {
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return true, err
	}
	if _, err := r.armer().NMIClient(ctx, target.MerchantID, scope); err != nil {
		if _, held := psphold.As(err); held {
			return true, nil
		}
		return true, err
	}
	return false, nil
}

// ProbeCredentials checks candidate NMI credentials against the declared
// environment and performs a read-only credential probe.
func (r *Rail) ProbeCredentials(ctx context.Context, req rails.CredentialProbeRequest) (bool, error) {
	securityKey := strings.TrimSpace(req.Secrets["security_key"])
	if securityKey == "" {
		return false, nil
	}
	client, err := nmiint.NewAccountClient(r.deps.Log, req.MerchantID.UUID(), req.PSPID, req.AccountID, &config.NMIProviderSettings{
		SecurityKey: securityKey,
		Environment: req.Environment,
	})
	if err != nil {
		return false, fmt.Errorf("merchants: build nmi credential probe: %w", err)
	}
	if clients := r.nmiClients(); clients != nil {
		clients.Wire(client)
	}
	if err := nmiint.CheckEnvironmentArm(ctx, client); err != nil {
		return false, classifyCredentialErr(fmt.Errorf("merchants: rail %q account %q: %w", models.RailNMI, req.AccountID, err))
	}
	probeCtx, cancel := context.WithTimeout(ctx, credentialProbeTimeout)
	defer cancel()
	if err := client.ProbeCredentials(probeCtx); err != nil {
		return false, classifyCredentialErr(fmt.Errorf("merchants: validate nmi credentials: %w", err))
	}
	return true, nil
}

// classifyCredentialErr types NMI refusing the credentials, or answering for
// another environment; any other outcome (transport, indeterminate) stays an
// internal failure.
func classifyCredentialErr(err error) error {
	if errors.Is(err, nmiint.ErrCredentialsRejected) || errors.Is(err, nmiint.ErrEnvironmentMismatch) {
		return rails.CredentialsRejected(err)
	}
	return err
}

var (
	_ rails.Rail                  = (*Rail)(nil)
	_ rails.PostureVerifier       = (*Rail)(nil)
	_ rails.CredentialProber      = (*Rail)(nil)
	_ rails.CatalogReaderProvider = (*Rail)(nil)
	_ rails.ImportSourceProvider  = (*Rail)(nil)
	_ rails.WebhookIngestor       = (*Rail)(nil)
	_ rails.OrphanEventReplayer   = (*Rail)(nil)
)
