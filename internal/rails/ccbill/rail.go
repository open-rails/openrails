// Package ccbill implements the CCBill payment rail adapter and its runtime
// capabilities.
package ccbill

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const credentialProbeTimeout = 15 * time.Second

// Deps supplies the runtime collaborators used by the CCBill rail adapter.
type Deps struct {
	MerchantsFn    func() *merchants.Service
	DataLinkURL    string
	DataLinkPacing ccbillint.Pacing
	WebhookSources []string
	DispatcherFn   func() *webhooks.WebhookDispatcher
	Log            *slog.Logger
}

// Rail is the concrete CCBill payment rail adapter.
type Rail struct {
	rails.StaticRail
	deps Deps
}

// New constructs the CCBill rail adapter.
func New(deps Deps) *Rail {
	return &Rail{
		StaticRail: rails.StaticRailFor(models.RailCCBill),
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

func (r *Rail) pspSecret(ctx context.Context, target rails.PSPTarget, name string) (string, error) {
	svc := r.merchants()
	if svc == nil {
		return "", errors.New("merchant configuration is not wired")
	}
	scope, ok, err := svc.PSPScopeByID(ctx, target.MerchantID, target.ID)
	if err != nil {
		return "", err
	}
	if !ok {
		scope = merchants.PSPScope{
			ID:          target.ID,
			Key:         target.Key,
			Rail:        string(target.Rail),
			Environment: target.Environment,
			AccountID:   target.AccountID,
			Declared:    target.Declared,
			Settings:    target.Settings,
		}
	}
	ref, err := scope.SecretRef(name)
	if err != nil {
		return "", err
	}
	sec, err := merchants.ReadSecretRef(ctx, svc.Secrets(), target.MerchantID, ref)
	if err != nil {
		return "", fmt.Errorf("secret %s: %w", name, err)
	}
	if strings.TrimSpace(sec.Value) == "" {
		return "", fmt.Errorf("secret %s is empty: %w", name, merchants.ErrSecretNotFound)
	}
	return strings.TrimSpace(sec.Value), nil
}

// VerifiesPosture reports true only for non-live (sandbox) CCBill PSPs.
func (r *Rail) VerifiesPosture(environment string) bool {
	return !config.LiveEnvironment(string(models.RailCCBill), environment)
}

// ProbeWrites reports false for CCBill.
func (r *Rail) ProbeWrites(string) bool { return false }

// VerifyPosture emits CCBill's sandbox informational notice and settles.
func (r *Rail) VerifyPosture(context.Context, rails.PSPTarget) (rails.PostureResult, error) {
	return rails.PostureResult{
		Settled: true,
		Notice:  "provider posture: CCBill has no authoritative test-mode signal; a sandbox CCBill PSP's mutations are refused",
	}, nil
}

// CheckHeld reports false for CCBill.
func (r *Rail) CheckHeld(context.Context, rails.PSPTarget) (bool, error) { return false, nil }

// ProbeCredentials checks candidate CCBill DataLink credentials, read-only.
func (r *Rail) ProbeCredentials(ctx context.Context, req rails.CredentialProbeRequest) (bool, error) {
	username := strings.TrimSpace(req.Secrets["datalink_username"])
	password := strings.TrimSpace(req.Secrets["datalink_password"])
	if username == "" && password == "" {
		return false, nil
	}
	if username == "" || password == "" {
		return false, apperr.Invalidf("merchants: ccbill datalink_username and datalink_password are required together")
	}
	clientAccNum, clientSubAcc, err := config.SplitCCBillAccountID(req.AccountID)
	if err != nil {
		return false, apperr.Invalidf("merchants: validate ccbill account id: %v", err)
	}
	client := ccbillint.NewDataLinkClient(r.deps.Log, &config.CCBillConfig{
		ClientAccNum:     clientAccNum,
		ClientSubAcc:     clientSubAcc,
		DataLinkUsername: username,
		DataLinkPassword: password,
		Sandbox:          req.Environment == config.EnvironmentSandbox,
	})
	if r.deps.DataLinkURL != "" {
		client.BaseURL, client.LoopbackFixture = r.deps.DataLinkURL, true
	}
	client.Pacing = r.deps.DataLinkPacing
	probeCtx, cancel := context.WithTimeout(ctx, credentialProbeTimeout)
	defer cancel()
	if err := client.ProbeCredentials(probeCtx); err != nil {
		var limited *ccbillint.ProbeLimitedError
		if errors.As(err, &limited) {
			return false, &rails.ProbeLimitedError{RetryAfter: max(limited.Wait, time.Second)}
		}
		if errors.Is(err, ccbillint.ErrDataLinkIndeterminate) {
			return false, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable,
				"CCBill could not complete the credential check (results=-7); try again")
		}
		err = fmt.Errorf("merchants: validate ccbill credentials: %w", err)
		if errors.Is(err, ccbillint.ErrDataLinkAuth) {
			return false, rails.CredentialsRejected(err)
		}
		return false, err
	}
	return true, nil
}

// DataLinkPacing is the pacing its DataLink reads keep.
func (r *Rail) DataLinkPacing() ccbillint.Pacing { return r.deps.DataLinkPacing }

var (
	_ rails.Rail                 = (*Rail)(nil)
	_ rails.PostureVerifier      = (*Rail)(nil)
	_ rails.CredentialProber     = (*Rail)(nil)
	_ rails.ImportSourceProvider = (*Rail)(nil)
	_ rails.WebhookIngestor      = (*Rail)(nil)
	_ rails.OrphanEventReplayer  = (*Rail)(nil)
)
