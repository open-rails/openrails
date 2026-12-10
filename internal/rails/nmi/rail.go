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

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/identity"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
)

const credentialProbeTimeout = 15 * time.Second

// Deps supplies the runtime collaborators used by the NMI rail adapter.
type Deps struct {
	DB           *db.DB
	MerchantsFn  func() *merchants.Service
	NMIClients   *NMIFactory
	NMIClientsFn func() *NMIFactory
	ContactsFn   func() identity.Directory
	Log          *slog.Logger
}

// Rail is the concrete NMI payment rail adapter.
type Rail struct {
	rails.StaticRail
	deps   Deps
	vaults vaultRosters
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

func (r *Rail) nmiClients() *NMIFactory {
	if r == nil {
		return nil
	}
	if r.deps.NMIClientsFn != nil {
		return r.deps.NMIClientsFn()
	}
	return r.deps.NMIClients
}

func (r *Rail) contacts() identity.Directory {
	if r == nil || r.deps.ContactsFn == nil {
		return nil
	}
	return r.deps.ContactsFn()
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
	if scope.Archived {
		return merchants.PSPScope{}, fmt.Errorf("NMI PSP %s: %w: %w", scope.ID, railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
	}
	return scope, nil
}

func (r *Rail) armer() *NMIArmer {
	return &NMIArmer{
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
		return rails.PostureResult{Settled: true, Armed: true}, nil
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
		if _, held := holds.AsPSPHeld(err); held {
			return true, nil
		}
		return true, err
	}
	return false, nil
}

func (r *Rail) readOnly(ctx context.Context, mid billing.MerchantID) bool {
	if mid.IsZero() {
		return true
	}
	pctx := merchant.WithID(ctx, mid)
	if clients := r.nmiClients(); clients != nil && clients.Postures != nil {
		return clients.Postures.Posture(pctx, mid.UUID()).ReadOnly()
	}
	if r != nil && r.deps.DB != nil {
		return (controls.View{DB: r.deps.DB}).Posture(pctx, mid.UUID()).ReadOnly()
	}
	return true
}

// ProbeCredentials checks candidate NMI credentials against the declared
// environment and performs a read-only credential probe.
func (r *Rail) ProbeCredentials(ctx context.Context, req rails.CredentialProbeRequest) (bool, error) {
	securityKey := strings.TrimSpace(req.Secrets["security_key"])
	if securityKey == "" {
		return false, nil
	}
	clients := r.nmiClients()
	logger := r.deps.Log
	if logger == nil {
		if clients != nil && clients.Log != nil {
			logger = clients.Log
		} else {
			logger = slog.New(slog.DiscardHandler)
		}
	}
	client, err := nmiint.NewAccountClient(logger, req.MerchantID.UUID(), req.PSPID, req.AccountID, &billing.NMIPSP{
		SecurityKey: securityKey,
		Environment: billing.Environment(req.Environment),
	})
	if err != nil {
		return false, fmt.Errorf("merchants: build nmi credential probe: %w", err)
	}
	if clients != nil {
		clients.Wire(client)
	}
	client.ReadOnly = r.readOnly(ctx, req.MerchantID)
	// Skip the sandbox qualification probe (POST /api/v5/payments/auth + void)
	// when the merchant's write posture is read-only; the read-only query.php
	// probe still checks the security key, and sandbox posture is proven at the
	// first write once writes are enabled.
	if !(client.ReadOnly && r.ProbeWrites(req.Environment)) {
		if err := nmiint.CheckEnvironmentArm(ctx, client); err != nil {
			return false, classifyCredentialErr(fmt.Errorf("merchants: rail %q account %q: %w", models.RailNMI, req.AccountID, err))
		}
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
	_ rails.SubscriptionConverger = (*Rail)(nil)
	_ rails.ChargebackAttacher    = (*Rail)(nil)
)
