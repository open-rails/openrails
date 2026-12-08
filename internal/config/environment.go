package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
)

// A PSP's environment is its rail's own: nmi live | test | sandbox, stripe
// live | test, ccbill live | sandbox, solana mainnet | devnet | testnet. Each
// rail's real-money environment is the default, and OpenRails verifies the
// declared one with the provider before use.
const (
	// EnvironmentLive moves real money (nmi, stripe, ccbill).
	EnvironmentLive = "live"
	// EnvironmentTest is the provider's real system with no money moving: an
	// NMI account in test mode, Stripe test keys.
	EnvironmentTest = "test"
	// EnvironmentSandbox is the provider's separate sandbox system:
	// sandbox.nmi.com, CCBill's sandbox.
	EnvironmentSandbox = "sandbox"
	// EnvironmentMainnet is Solana's real-money network.
	EnvironmentMainnet = "mainnet"
	// EnvironmentDevnet is Solana's devnet.
	EnvironmentDevnet = "devnet"
	// EnvironmentTestnet is Solana's testnet.
	EnvironmentTestnet = "testnet"
)

// A money class is what a PSP's environment means for money: live, or test
// for every environment that moves none. A merchant book belongs to one money
// class (live or test) and admits only PSPs of that class.
const (
	ClassLive = "live"
	ClassTest = "test"
)

// LiveEnvironment reports whether environment moves real money on rail.
func LiveEnvironment(rail, environment string) bool {
	return rails.LiveEnvironment(models.Rail(strings.ToLower(strings.TrimSpace(rail))), environment)
}

// EnvironmentClass is the money class of a PSP on rail in environment.
func EnvironmentClass(rail, environment string) string {
	if LiveEnvironment(rail, environment) {
		return ClassLive
	}
	return ClassTest
}

// ValidatePSPMerchantEnvironment refuses a PSP whose money class does not
// match its merchant book's environment. Card/hosted rails (Stripe, NMI,
// CCBill) require live in a live book and test/sandbox in a test book; Solana
// requires mainnet in a live book and devnet/testnet in a test book.
func ValidatePSPMerchantEnvironment(merchantEnv billing.MerchantEnvironment, rail, pspEnv string) error {
	env, err := billing.NormalizeMerchantEnvironment(merchantEnv)
	if err != nil {
		return err
	}
	rail = strings.ToLower(strings.TrimSpace(rail))
	pspEnv = strings.TrimSpace(pspEnv)
	if pspEnv == "" {
		pspEnv = rails.DefaultEnvironment(models.Rail(rail))
	}
	if EnvironmentClass(rail, pspEnv) == string(env) {
		return nil
	}
	if env == billing.MerchantEnvironmentLive {
		if rail == string(models.RailSolana) {
			return fmt.Errorf("a live merchant refuses Solana %s PSPs (use mainnet in live, or declare %s in the merchant's test environment)", pspEnv, pspEnv)
		}
		return fmt.Errorf("a live merchant refuses %s %s PSPs (use live in live, or declare %s in the merchant's test environment)", rail, pspEnv, pspEnv)
	}
	if rail == string(models.RailSolana) {
		return fmt.Errorf("a test merchant refuses Solana %s PSPs (use devnet or testnet in test, or declare mainnet in the merchant's live environment)", pspEnv)
	}
	return fmt.Errorf("a test merchant refuses %s %s PSPs (use test or sandbox in test, or declare live in the merchant's live environment)", rail, pspEnv)
}

// ResolvePSPEnvironment is the environment a PSP on rail declares: its
// rail's real-money one when omitted. One the rail does not have is refused,
// naming the ones it has.
func ResolvePSPEnvironment(psp, rail, environment string) (string, error) {
	rail = strings.ToLower(strings.TrimSpace(rail))
	accepted := rails.Environments(models.Rail(rail))
	environment = strings.TrimSpace(environment)
	if environment == "" {
		return rails.DefaultEnvironment(models.Rail(rail)), nil
	}
	if !slices.Contains(accepted, environment) {
		return "", fmt.Errorf("psps.%s.environment: %s has no %q environment (%s)", psp, rail, environment, strings.Join(accepted, ", "))
	}
	return environment, nil
}

// FakeProviders names what cfg wires that no live PSP may sit beside: an
// http HyperSwitch fixture.
func FakeProviders(cfg *billing.Config) []string {
	if !HyperSwitchFixture(cfg) {
		return nil
	}
	return []string{"hyperswitch.api_base_url"}
}
