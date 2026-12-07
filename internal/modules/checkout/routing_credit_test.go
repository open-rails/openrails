package checkout

import (
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/stretchr/testify/require"
)

func TestRailSkipReasonRecurringCreditGrant(t *testing.T) {
	require.True(t, rails.SupportsRecurringCreditGrant(models.RailStripe))
	require.True(t, rails.SupportsRecurringCreditGrant(models.RailNMI))
	require.False(t, rails.SupportsRecurringCreditGrant(models.RailSolana))
	require.False(t, rails.SupportsRecurringCreditGrant(models.RailCCBill))

	days90 := 90
	hours720 := 720
	creditProduct := &models.Product{
		ID:  uuid.New(),
		Key: "pro-credits",
		CreditGrant: &models.CreditGrant{
			Currency:         "USD",
			Amount:           new(int64(25_000_000)),
			ExpiresAfterDays: &days90,
		},
	}
	accessProduct := &models.Product{
		ID:  uuid.New(),
		Key: "pro-access",
	}

	solanaPSPID := uuid.New()
	ccbillPSPID := uuid.New()
	stripePSPID := uuid.New()
	nmiPSPID := uuid.New()

	solanaPlanLink := map[string]string{
		models.RailKeyRail:  string(models.RailSolana),
		models.RailKeyPSPID: solanaPSPID.String(),
		"plan_id":           "1",
		"amount_base_units": "20000000",
		"period_hours":      "720",
		"merchant_address":  "CrankerOwner1111111111111111111111111111111",
		"mint_symbol":       "USDC",
		"treasury":          "Treasury11111111111111111111111111111111111",
	}
	ccbillLink := map[string]string{
		models.RailKeyRail:                         string(models.RailCCBill),
		models.RailKeyPSPID:                        ccbillPSPID.String(),
		models.RailKeyCCBillFlexID:                 "flex-1",
		models.RailKeyCCBillRecurringBillingOption: "opt-1",
	}

	recurringPrice := &models.Price{
		ID:                   uuid.New(),
		ProductID:            creditProduct.ID,
		Currency:             "USD",
		Amount:               20_000_000,
		BillingIntervalHours: &hours720,
		PSPLinks:             map[string]map[string]string{"solana": solanaPlanLink},
	}
	oneOffPrice := &models.Price{
		ID:        uuid.New(),
		ProductID: creditProduct.ID,
		Currency:  "USD",
		Amount:    20_000_000,
	}
	ccbillRecurringPrice := &models.Price{
		ID:                   uuid.New(),
		ProductID:            creditProduct.ID,
		Currency:             "USD",
		Amount:               20_000_000,
		BillingIntervalHours: &hours720,
		ProviderOwned:        true,
		ProviderPSPID:        &ccbillPSPID,
		PSPLinks:             map[string]map[string]string{"ccbill": ccbillLink},
	}

	svc := NewCollector(Deps{
		SolanaTransactions: &solanamodule.SolanaTransactionService{},
	})
	svc.SetSolanaRecurring(&recurring.PrepareSubscribeService{}, &recurring.EnrollService{})

	stripeCfg := &config.ResolvedPSP{Stripe: &config.StripeRailConfig{SecretKey: "sk_test"}}
	nmiCfg := &config.ResolvedPSP{NMI: &config.NMIRailConfig{SecurityKey: "nmi_test"}}
	solanaCfg := &config.ResolvedPSP{Solana: &config.SolanaRailConfig{Tokens: map[string]config.TokenConfig{"USDC": {}}}}
	ccbillCfg := &config.ResolvedPSP{CCBill: &config.CCBillRailConfig{Salt: "salt_test"}}

	stripeTarget := railTarget{PSP: "stripe", Rail: string(models.RailStripe), Scope: &merchants.PSPScope{ID: stripePSPID, Key: "stripe", Rail: string(models.RailStripe)}}
	nmiTarget := railTarget{PSP: "nmi", Rail: string(models.RailNMI), Scope: &merchants.PSPScope{ID: nmiPSPID, Key: "nmi", Rail: string(models.RailNMI)}}
	solanaTarget := railTarget{PSP: "solana", Rail: string(models.RailSolana), Scope: &merchants.PSPScope{ID: solanaPSPID, Key: "solana", Rail: string(models.RailSolana)}}
	ccbillTarget := railTarget{PSP: "ccbill", Rail: string(models.RailCCBill), Scope: &merchants.PSPScope{ID: ccbillPSPID, Key: "ccbill", Rail: string(models.RailCCBill)}}

	// Recurring credit product: Stripe and NMI eligible; Solana and CCBill skipped with mode_unsupported.
	require.Empty(t, svc.railSkipReason(recurringPrice, creditProduct, stripeTarget, stripeCfg, models.PurchaseSubscription))
	require.Empty(t, svc.railSkipReason(recurringPrice, creditProduct, nmiTarget, nmiCfg, models.PurchaseSubscription))
	require.Equal(t, models.PSPRoutingSkipModeUnsupported, svc.railSkipReason(recurringPrice, creditProduct, solanaTarget, solanaCfg, models.PurchaseSubscription))
	require.Equal(t, models.PSPRoutingSkipModeUnsupported, svc.railSkipReason(ccbillRecurringPrice, creditProduct, ccbillTarget, ccbillCfg, models.PurchaseSubscription))

	// One-off credit product: Stripe, NMI, and Solana remain eligible.
	require.Empty(t, svc.railSkipReason(oneOffPrice, creditProduct, stripeTarget, stripeCfg, models.PurchaseOneOff))
	require.Empty(t, svc.railSkipReason(oneOffPrice, creditProduct, nmiTarget, nmiCfg, models.PurchaseOneOff))
	require.Empty(t, svc.railSkipReason(oneOffPrice, creditProduct, solanaTarget, solanaCfg, models.PurchaseOneOff))

	// Recurring non-credit access product: Solana and CCBill remain eligible.
	require.Empty(t, svc.railSkipReason(recurringPrice, accessProduct, solanaTarget, solanaCfg, models.PurchaseSubscription))
	require.Empty(t, svc.railSkipReason(ccbillRecurringPrice, accessProduct, ccbillTarget, ccbillCfg, models.PurchaseSubscription))
}
