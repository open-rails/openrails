package solana

import (
	"context"
	"fmt"
	"strings"

	solanago "github.com/gagliardetto/solana-go"

	solanarpc "github.com/open-rails/openrails/internal/integrations/solana"
)

// MintInfoSource reads a mint's current token program, fee and hook.
type MintInfoSource interface {
	MintInfo(ctx context.Context, mint solanago.PublicKey) (*solanarpc.MintInfo, error)
}

// RequireMintInfo reads a mint's current program, fee and hook through an
// armed reader.
func RequireMintInfo(ctx context.Context, chain MintInfoSource, mint string) (*solanarpc.MintInfo, error) {
	if chain == nil {
		return nil, fmt.Errorf("solana: no mint reader armed (mint %s)", mint)
	}
	key, err := solanago.PublicKeyFromBase58(strings.TrimSpace(mint))
	if err != nil {
		return nil, fmt.Errorf("solana: invalid mint %q: %w", mint, err)
	}
	return chain.MintInfo(ctx, key)
}
