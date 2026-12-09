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

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const credentialProbeTimeout = 15 * time.Second

// Deps supplies the runtime collaborators used by the CCBill rail adapter.
type Deps struct {
	DB             *db.DB
	MerchantsFn    func() *merchants.Service
	RailConfigsFn  func() railresolve.Source
	DataLinkURL    string
	DataLinkPacing ccbillint.Pacing
	WebhookSources []string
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
	if scope.Archived {
		return "", fmt.Errorf("CCBill PSP %s: %w: %w", scope.ID, railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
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
	if err := config.ValidateRailAccountID(models.RailCCBill, req.AccountID); err != nil {
		return false, apperr.Invalidf("merchants: validate ccbill account id: %v", err)
	}
	subaccounts, defaultSubacc, err := config.CCBillSubaccounts(req.Settings)
	if err != nil {
		return false, apperr.Invalidf("merchants: validate ccbill subaccounts: %v", err)
	}
	client := ccbillint.NewDataLinkClient(r.deps.Log, &config.CCBillConfig{
		ClientAccNum:      strings.TrimSpace(req.AccountID),
		Subaccounts:       subaccounts,
		DefaultSubaccount: defaultSubacc,
		DataLinkUsername:  username,
		DataLinkPassword:  password,
		Sandbox:           req.Environment == config.EnvironmentSandbox,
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
				"CCBill could not verify your DataLink credentials (results=-7). Check the username, password, subaccount, and IP allowlist, or try again shortly.")
		}
		if errors.Is(err, ccbillint.ErrDataLinkAuth) {
			var refusal *ccbillint.DataLinkRefusalError
			if errors.As(err, &refusal) {
				return false, rails.CredentialsRejected(refusal)
			}
			logx.Or(r.deps.Log).WarnContext(ctx, "ccbill credential probe rejected", logx.Err(err))
			return false, rails.CredentialsRejected(&ccbillint.DataLinkRefusalError{
				Reason: "CCBill rejected the DataLink credentials",
			})
		}
		logx.Or(r.deps.Log).WarnContext(ctx, "ccbill credential probe failed", logx.Err(err))
		return false, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable,
			"CCBill could not verify your DataLink credentials right now. Try again shortly.")
	}
	return true, nil
}

// CheckArmed verifies whether a declared CCBill PSP has its DataLink credentials
// available. Returns (false, nil) when target is not a CCBill PSP; preserves
// *psphold.Held when declared credentials are missing.
func (r *Rail) CheckArmed(ctx context.Context, target rails.PSPTarget) (bool, error) {
	if target.ID == uuid.Nil {
		return false, nil
	}
	svc := r.merchants()
	if svc == nil {
		return false, nil
	}
	scope, ok, err := svc.PSPScopeByID(ctx, target.MerchantID, target.ID)
	if err != nil {
		return false, err
	}
	if !ok || scope.Rail != string(models.RailCCBill) {
		return false, nil
	}
	if scope.Archived {
		return false, fmt.Errorf("CCBill PSP %s: %w: %w", scope.ID, railresolve.ErrPSPArchived, railresolve.ErrRailNotArmed)
	}
	for _, key := range []string{"datalink_username", "datalink_password"} {
		_, err := r.pspSecret(ctx, target, key)
		if errors.Is(err, merchants.ErrSecretNotFound) {
			if !scope.Declared {
				return false, fmt.Errorf("merchant %s: %w", target.MerchantID.String(), scope.ErrUndeclared())
			}
			name, _ := merchants.PSPSecretName(scope.Rail, scope.Environment, scope.AccountID, key)
			return false, psphold.Missing(target.MerchantID.UUID(), scope.ID, scope.Key, scope.Rail, name)
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// CheckWritable verifies that target is armed and not in readonly mode.
func (r *Rail) CheckWritable(ctx context.Context, target rails.PSPTarget) error {
	armed, err := r.CheckArmed(ctx, target)
	if err != nil {
		return err
	}
	if !armed {
		return rails.ErrAccountNotArmed
	}
	if (controls.View{DB: r.deps.DB}).Posture(ctx, target.MerchantID.UUID()).ReadOnly() {
		return ccbillint.ErrProviderReadOnly
	}
	return nil
}

// DataLinkPacing is the pacing its DataLink reads keep.
func (r *Rail) DataLinkPacing() ccbillint.Pacing { return r.deps.DataLinkPacing }

var (
	_ rails.Rail                  = (*Rail)(nil)
	_ rails.PostureVerifier       = (*Rail)(nil)
	_ rails.WriteReadinessChecker = (*Rail)(nil)
	_ rails.CredentialProber      = (*Rail)(nil)
	_ rails.ImportSourceProvider  = (*Rail)(nil)
	_ rails.WebhookIngestor       = (*Rail)(nil)
	_ rails.OrphanEventReplayer   = (*Rail)(nil)
)
