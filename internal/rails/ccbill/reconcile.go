package ccbill

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/reconcile"
)

func init() {
	reconcile.RegisterCredentialsRefusedMatcher(func(err error) bool {
		return errors.Is(err, ccbillint.ErrDataLinkAuth)
	})
}

// ArmPull builds the read-only CCBill DataLink fetcher and subscription prober
// for scope.
func (r *Rail) ArmPull(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, opts reconcile.ArmOptions) reconcile.ArmedRail {
	// CCBill account_id is dash-joined (clientAccnum-clientSubacc, e.g.
	// 999999-0000). Both parts are numeric, so the first dash splits.
	acc, sub, cut := strings.Cut(strings.TrimSpace(scope.AccountID), "-")
	if !cut || strings.TrimSpace(acc) == "" || strings.TrimSpace(sub) == "" {
		if opts.WarnOnce != nil {
			opts.WarnOnce(ctx, "ccbill-account", scope.ID.String(), scope.AccountID,
				"provider pull: rail not armed — CCBill account_id must be clientAccnum-clientSubacc (e.g. 999999-0000)",
				"merchant_id", mid.String(), "rail", "ccbill", "account_id", scope.AccountID)
		}
		return reconcile.ArmedRail{}
	}
	username, ok := opts.RequireSecret(ctx, "datalink_username")
	if !ok {
		return reconcile.ArmedRail{}
	}
	password, ok := opts.RequireSecret(ctx, "datalink_password")
	if !ok {
		return reconcile.ArmedRail{}
	}
	logger := opts.Log
	if logger == nil {
		logger = r.deps.Log
	}
	dl := ccbillint.NewDataLinkClient(logger, &config.CCBillConfig{
		ClientAccNum:         strings.TrimSpace(acc),
		ClientSubAcc:         strings.TrimSpace(sub),
		DataLinkUsername:     username,
		DataLinkPassword:     password,
		DataLinkAccountLevel: scope.BoolSetting(config.DataLinkAccountLevelKey),
		Sandbox:              scope.Environment == config.EnvironmentSandbox,
	})
	dl.ReadOnly = (controls.View{DB: opts.DB}).Posture(ctx, mid.UUID()).ReadOnly()
	dl.Pacing = r.deps.DataLinkPacing
	if r.deps.DataLinkURL != "" {
		dl.BaseURL = r.deps.DataLinkURL
		dl.LoopbackFixture = true
	}
	if opts.WireClient != nil {
		wire, ok := opts.WireClient.(func(*ccbillint.DataLinkClient))
		if !ok {
			panic(fmt.Sprintf("ccbill: ArmPull WireClient has type %T, want func(*ccbill.DataLinkClient)", opts.WireClient))
		}
		if wire != nil {
			wire(dl)
		}
	}
	return reconcile.ArmedRail{
		Fetcher:       NewFetcher(dl),
		Prober:        &SubscriptionProber{Client: dl},
		ClearWarnKeys: []string{"ccbill-account"},
	}
}

// StepHistory reads the PSP's next days of CCBill DataLink history backward.
func (r *Rail) StepHistory(ctx context.Context, req reconcile.HistoryStepRequest) (time.Duration, error) {
	prober, ok := req.Armed.Probers[reconcile.ProviderCCBill].(*SubscriptionProber)
	if !ok || prober.Client == nil {
		return 0, nil
	}
	return StepHistory(ctx, req.DB, req.MerchantID, req.PSPID, prober.Client, req.Now)
}

var (
	_ reconcile.FetcherProvider         = (*Rail)(nil)
	_ reconcile.HistoryProvider         = (*Rail)(nil)
	_ reconcile.CallbackRebillConfirmer = (*Fetcher)(nil)
	_ reconcile.SnapshotHistoryApplier  = (*Fetcher)(nil)
)
