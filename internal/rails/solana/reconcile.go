package solana

import (
	"context"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/reconcile"
)

func (r *Rail) merchants() *merchants.Service {
	if r == nil || r.deps.MerchantsFn == nil {
		return nil
	}
	return r.deps.MerchantsFn()
}

// ArmPull builds the read-only Solana fetcher for scope. Solana pulls read
// public chain state, so the rail needs no pull credential: its rpc_url first,
// the network's public endpoint as fallback.
func (r *Rail) ArmPull(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, opts reconcile.ArmOptions) reconcile.ArmedRail {
	database := opts.DB
	if database == nil {
		database = r.deps.DB
	}
	if database == nil {
		return reconcile.ArmedRail{}
	}
	merch := opts.Merchants
	if merch == nil {
		merch = r.merchants()
	}
	if merch == nil {
		return reconcile.ArmedRail{}
	}
	rpcURL, err := merch.OptionalPSPSecret(ctx, mid, scope, config.SolanaSecretRPCURL)
	if err != nil {
		if opts.WarnScopeError != nil {
			opts.WarnScopeError(ctx, err)
		}
		return reconcile.ArmedRail{}
	}
	logger := opts.Log
	if logger == nil {
		logger = r.deps.Log
	}
	// A loopback fake RPC replaces the public one here as it does for the
	// runtime's own Solana clients (hermetic CI never reaches devnet).
	rpc := solanaint.RPCClientFor(logger, solanaint.RPCClientConfig{
		Network:   scope.Environment,
		URL:       rpcURL,
		PublicURL: r.deps.SolanaRPCURL,
		ReadOnly:  true,
	})
	fetcher := reconcile.NewSolanaFetcher(logger, rpc, reconcile.SolanaSubscriptionSourceFromDB(database))
	// The PSP's treasury is the wallet the discovery lanes scan.
	fetcher.MerchantWallet = scope.AccountID
	plans := reconcile.SolanaPlanSourceFromDB(database)
	fetcher.Plans = func(ctx context.Context) ([]string, error) { return plans(db.WithPSPID(ctx, scope.ID)) }
	fetcher.Due = reconcile.SolanaDueSubscriptionSourceFromDB(database) // due-window bulk-fetch filter
	fetcher.Resolve = reconcile.SolanaLocalRecordResolverFromDB(database)
	return reconcile.ArmedRail{Fetcher: fetcher}
}

var _ reconcile.FetcherProvider = (*Rail)(nil)
