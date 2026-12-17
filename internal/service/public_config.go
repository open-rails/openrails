package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/railresolve"
)

// ErrCustomerConfigUnavailable reports that merchant configuration cannot be
// served (missing merchant binding or uninitialized merchants service).
var ErrCustomerConfigUnavailable = errors.New("merchant configuration is unavailable")

// CustomerConfigFor builds GET /v1/me/config directly for mid without running
// HTTP authentication, so embedded hosts and the HTTP handler share one
// single-snapshot path.
func CustomerConfigFor(ctx context.Context, rt *app.Runtime, log *slog.Logger, mid billing.MerchantID, clientCountry string) (billing.CustomerConfig, error) {
	if mid.IsZero() || rt == nil || rt.Merchants == nil {
		return billing.CustomerConfig{}, ErrCustomerConfigUnavailable
	}
	ctx = merchant.WithID(ctx, mid)
	payment, err := loadPaymentConfig(ctx, rt, log, mid)
	if err != nil {
		return billing.CustomerConfig{}, err
	}
	who, units, fields, err := loadPublicMerchant(ctx, rt, log, mid)
	if err != nil {
		return billing.CustomerConfig{}, err
	}
	payment.BillingFields = fields
	return billing.CustomerConfig{
		Payment:       payment,
		Merchant:      who,
		ClientCountry: clientCountry,
		PricingUnits:  units,
	}, nil
}

// CustomerConfigFor builds the customer configuration document for the context
// merchant.
func (s *Service) CustomerConfigFor(ctx context.Context, clientCountry string) (billing.CustomerConfig, error) {
	if s == nil || s.rt == nil {
		return billing.CustomerConfig{}, ErrCustomerConfigUnavailable
	}
	mid, ok := merchant.FromContext(ctx)
	if !ok {
		return billing.CustomerConfig{}, ErrCustomerConfigUnavailable
	}
	return CustomerConfigFor(ctx, s.rt, s.Log, mid, clientCountry)
}

func loadPaymentConfig(ctx context.Context, rt *app.Runtime, log *slog.Logger, mid billing.MerchantID) (billing.PaymentConfig, error) {
	psps, err := rt.Merchants.PublicPSPs(ctx, mid, PSPArmed(rt.RailConfigs))
	if err != nil {
		if log != nil {
			log.ErrorContext(ctx, "payment config: PSPs could not be loaded", logx.Err(err), "merchant_id", mid.String())
		}
		return billing.PaymentConfig{}, fmt.Errorf("failed to load payment configuration: %w", err)
	}
	var solana *billing.SolanaPaymentConfig
	if hasArmedSolanaPSP(psps) {
		solana, err = solanaPaymentConfig(ctx, rt, log)
		if err != nil {
			if log != nil {
				log.ErrorContext(ctx, "payment config: Solana acceptance could not be loaded", logx.Err(err), "merchant_id", mid.String())
			}
			return billing.PaymentConfig{}, fmt.Errorf("failed to load solana payment configuration: %w", err)
		}
	}
	return billing.PaymentConfig{PSPs: psps, Solana: solana}, nil
}

func hasArmedSolanaPSP(psps []billing.PSPPaymentConfig) bool {
	for _, psp := range psps {
		if psp.Rail == billing.RailSolana && psp.Status == "" {
			return true
		}
	}
	return false
}

func loadPublicMerchant(ctx context.Context, rt *app.Runtime, log *slog.Logger, mid billing.MerchantID) (billing.PublicMerchant, []billing.PricingUnit, billing.BillingFieldSettings, error) {
	name, settings, err := rt.Merchants.MerchantSettings(ctx, mid)
	var units currency.Registry
	if err == nil {
		units, err = merchantconfig.NormalizeCurrencies(settings.PricingUnits)
	}
	if err != nil {
		if log != nil {
			log.ErrorContext(ctx, "customer config: merchant settings could not be loaded", logx.Err(err), "merchant_id", mid.String())
		}
		return billing.PublicMerchant{}, nil, billing.BillingFieldSettings{}, fmt.Errorf("failed to load the merchant: %w", err)
	}
	env := billing.MerchantEnvironmentLive
	if mEnv, _, envErr := rt.Merchants.MerchantEnvironment(ctx, mid); envErr == nil {
		env = mEnv
	}
	who := billing.PublicMerchant{DisplayName: name, Environment: env, EmbedOrigins: merchantconfig.EmbedOrigins(settings)}
	if rt.NetworkEnabled() {
		if mode := billing.CustomerAccountMode(strings.ToLower(strings.TrimSpace(string(settings.CustomerAccountMode)))); mode == billing.CustomerAccountModeShared {
			who.NetworkEnabled = true
			who.CustomerAccountMode = billing.CustomerAccountModeShared
		}
	}
	if p := settings.Profile; p != nil {
		who.LogoURL, who.SupportURL = httpsURL(p.LogoURL), httpsURL(p.SupportURL)
		who.TermsURL, who.PrivacyURL = httpsURL(p.TermsURL), httpsURL(p.PrivacyURL)
		if d := strings.TrimSpace(p.StatementDescriptor); d != "" {
			who.StatementDescriptor = &d
		}
	}
	return who, merchantconfig.Currencies(units), merchantconfig.BillingFields(settings), nil
}

func httpsURL(raw string) *string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil
	}
	out := u.String()
	return &out
}

func effectiveSolanaRailConfig(ctx context.Context, rt *app.Runtime) (*billing.SolanaPSP, error) {
	if rt == nil || rt.RailConfigs == nil {
		return nil, nil
	}
	proc, err := rt.RailConfigs.RailConfig(ctx, string(models.RailSolana), "")
	if err != nil {
		if errors.Is(err, railresolve.ErrRailNotArmed) {
			return nil, nil
		}
		return nil, fmt.Errorf("resolve merchant solana account: %w", err)
	}
	return proc.Solana, nil
}

func acceptedSolanaTokens(ctx context.Context, rt *app.Runtime, log *slog.Logger, solanaConf *billing.SolanaPSP) []billing.SolanaPaymentToken {
	tokenMap := normalizeTokenMap(solanatokens.Accepted(string(solanaConf.Environment)))
	symbols := make([]string, 0, len(tokenMap))
	for symbol := range tokenMap {
		symbols = append(symbols, symbol)
	}
	sort.Strings(symbols)

	tokens := make([]billing.SolanaPaymentToken, 0, len(symbols))
	for _, symbol := range symbols {
		t := tokenMap[symbol]
		name := t.Name
		if name == "" {
			name = symbol
		}
		mint := strings.TrimSpace(t.Mint)
		decimals, err := solanamodule.RequireMintDecimals(ctx, rt.SolanaMintDecimals, mint)
		if err != nil {
			if log != nil {
				log.WarnContext(ctx, "solana token dropped: mint decimals unreadable on-chain", logx.Err(err), "token", symbol)
			}
			continue
		}
		tokens = append(tokens, billing.SolanaPaymentToken{
			Symbol:            symbol,
			Name:              name,
			Mint:              mint,
			Decimals:          decimals,
			Preferred:         symbol == solanatokens.PreferredStablecoin,
			RecurringEligible: rt.SolanaRebillingArmed() && recurring.IsRecurringStablecoinSymbol(symbol),
		})
	}
	return tokens
}

func solanaPaymentConfig(ctx context.Context, rt *app.Runtime, log *slog.Logger) (*billing.SolanaPaymentConfig, error) {
	solanaConf, err := effectiveSolanaRailConfig(ctx, rt)
	if err != nil || solanaConf == nil {
		return nil, err
	}
	network := normalizeSolanaNetwork(string(solanaConf.Environment))
	return &billing.SolanaPaymentConfig{
		Network:        network,
		Chain:          "solana:" + network,
		PreferredToken: solanatokens.PreferredStablecoin,
		Tokens:         acceptedSolanaTokens(ctx, rt, log, solanaConf),
	}, nil
}

func normalizeSolanaNetwork(network string) string {
	switch strings.ToLower(strings.TrimSpace(network)) {
	case "devnet":
		return "devnet"
	case "testnet":
		return "testnet"
	default:
		return "mainnet"
	}
}

func normalizeTokenMap(tokens map[string]config.TokenConfig) map[string]config.TokenConfig {
	normalized := make(map[string]config.TokenConfig, len(tokens))
	for symbol, token := range tokens {
		normalizedSymbol := strings.ToUpper(strings.TrimSpace(symbol))
		if normalizedSymbol == "" {
			continue
		}
		normalized[normalizedSymbol] = token
	}
	return normalized
}
