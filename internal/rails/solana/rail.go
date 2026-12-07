// Package solana implements the Solana payment rail adapter and its runtime
// capabilities.
package solana

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/rails"
)

// Deps supplies the runtime collaborators used by the Solana rail adapter.
type Deps struct {
	DB           *db.DB
	MerchantsFn  func() *merchants.Service
	RPCResolver  *solanamodule.MerchantRPCBuilder
	SolanaRPCURL string
	Log          *slog.Logger
}

// Rail is the concrete Solana payment rail adapter.
type Rail struct {
	rails.StaticRail
	deps Deps
}

// New constructs the Solana rail adapter.
func New(deps Deps) *Rail {
	return &Rail{
		StaticRail: rails.StaticRailFor(models.RailSolana),
		deps:       deps,
	}
}

// VerifiesPosture reports true: every Solana PSP proves its network.
func (r *Rail) VerifiesPosture(string) bool { return true }

// ProbeWrites reports false: Solana posture checks are read-only.
func (r *Rail) ProbeWrites(string) bool { return false }

// VerifyPosture proves the Solana RPC endpoint matches the PSP's declared network.
func (r *Rail) VerifyPosture(ctx context.Context, target rails.PSPTarget) (rails.PostureResult, error) {
	if r.deps.RPCResolver == nil {
		return rails.PostureResult{Settled: true, Armed: true}, nil
	}
	client, err := r.deps.RPCResolver.Resolve(ctx, target.MerchantID)
	if err == nil && client == nil {
		err = errors.New("no RPC client")
	}
	if err != nil {
		return rails.PostureResult{}, fmt.Errorf("solana rpc: %w", err)
	}
	return rails.PostureResult{
		Status:  client.VerifyPosture(ctx),
		Check:   client.CheckPosture,
		Tracked: true,
	}, nil
}

// CheckHeld reports false: Solana PSPs hold no merchant-supplied write secret
// outside the deployment cranker.
func (r *Rail) CheckHeld(context.Context, rails.PSPTarget) (bool, error) {
	return false, nil
}

var (
	_ rails.Rail            = (*Rail)(nil)
	_ rails.PostureVerifier = (*Rail)(nil)
)
