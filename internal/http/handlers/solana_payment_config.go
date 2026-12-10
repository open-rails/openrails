package handlers

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/logx"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/railresolve"
)

// effectiveSolanaRailConfig resolves the ctx merchant's armed Solana rail
// config: its PSP's network and treasury. nil = not armed.
func effectiveSolanaRailConfig(r *httprequest.Request) (*billing.SolanaPSP, error) {
	if r.State.RailConfigs == nil {
		return nil, nil
	}
	proc, err := r.State.RailConfigs.RailConfig(r.Request.Context(), string(models.RailSolana), "")
	if err != nil {
		if errors.Is(err, railresolve.ErrRailNotArmed) {
			return nil, nil
		}
		return nil, fmt.Errorf("resolve merchant solana account: %w", err)
	}
	return proc.Solana, nil
}

// acceptedSolanaTokens lists the tokens the merchant accepts on its network,
// dropping any whose mint decimals cannot be read. A token rebills only while
// the deployment has a cranker.
func acceptedSolanaTokens(r *httprequest.Request, solanaConf *billing.SolanaPSP) []billing.SolanaPaymentToken {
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
		decimals, err := solanamodule.RequireMintDecimals(r.Request.Context(), r.State.SolanaMintDecimals, mint)
		if err != nil {
			r.Log.WarnContext(r.Request.Context(), "solana token dropped: mint decimals unreadable on-chain", logx.Err(err), "token", symbol)
			continue
		}
		tokens = append(tokens, billing.SolanaPaymentToken{
			Symbol:            symbol,
			Name:              name,
			Mint:              mint,
			Decimals:          decimals,
			Preferred:         symbol == solanatokens.PreferredStablecoin,
			RecurringEligible: r.State.SolanaRebillingArmed() && recurring.IsRecurringStablecoinSymbol(symbol),
		})
	}
	return tokens
}

// solanaPaymentConfig projects the armed Solana rail onto the merchant's
// payment setup; nil when Solana is not armed for the merchant.
func solanaPaymentConfig(r *httprequest.Request) (*billing.SolanaPaymentConfig, error) {
	solanaConf, err := effectiveSolanaRailConfig(r)
	if err != nil || solanaConf == nil {
		return nil, err
	}
	network := normalizeSolanaNetwork(string(solanaConf.Environment))
	return &billing.SolanaPaymentConfig{Network: network, Chain: "solana:" + network,
		PreferredToken: solanatokens.PreferredStablecoin, Tokens: acceptedSolanaTokens(r, solanaConf)}, nil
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
