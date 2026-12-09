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
	"github.com/open-rails/openrails/internal/db/models"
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
	acc := strings.TrimSpace(scope.AccountID)
	if err := config.ValidateRailAccountID(models.RailCCBill, acc); err != nil {
		if opts.WarnOnce != nil {
			opts.WarnOnce(ctx, "ccbill-account", scope.ID.String(), scope.AccountID,
				"provider pull: rail not armed — CCBill account_id must be a digits-only client_accnum",
				"merchant_id", mid.String(), "rail", "ccbill", "account_id", scope.AccountID)
		}
		return reconcile.ArmedRail{}
	}
	subaccounts, defaultSubacc, err := config.CCBillSubaccounts(scope.Settings)
	if err != nil {
		if opts.WarnOnce != nil {
			opts.WarnOnce(ctx, "ccbill-account", scope.ID.String(), scope.AccountID,
				"provider pull: rail not armed — CCBill subaccounts are missing or invalid",
				"merchant_id", mid.String(), "rail", "ccbill", "account_id", scope.AccountID, "err", err)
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
		ClientAccNum:      acc,
		Subaccounts:       subaccounts,
		DefaultSubaccount: defaultSubacc,
		DataLinkUsername:  username,
		DataLinkPassword:  password,
		Sandbox:           scope.Environment == config.EnvironmentSandbox,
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
		Prober:        &SubscriptionProber{Client: dl, DB: opts.DB, MerchantID: mid.UUID()},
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
