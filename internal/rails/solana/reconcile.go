package solana

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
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
	fetcher := NewFetcher(logger, rpc, SubscriptionSourceFromDB(database))
	// The PSP's treasury is the wallet the discovery lanes scan.
	fetcher.MerchantWallet = scope.AccountID
	plans := PlanSourceFromDB(database)
	fetcher.Plans = func(ctx context.Context) ([]string, error) { return plans(db.WithPSPID(ctx, scope.ID)) }
	fetcher.Due = DueSubscriptionSourceFromDB(database) // due-window bulk-fetch filter
	fetcher.Resolve = LocalRecordResolverFromDB(database)
	return reconcile.ArmedRail{Fetcher: fetcher}
}

// SubscriptionSourceFromDB adapts the merchant's Solana subscriptions into the
// Fetcher's subscription source.
func SubscriptionSourceFromDB(d *db.DB) SubscriptionSource {
	return func(ctx context.Context) ([]SubscriptionRef, error) {
		scopeMerchantID, scopeErr := merchant.Require(ctx)
		if scopeErr != nil {
			return nil, scopeErr
		}
		rows, err := d.Gen(ctx).ListSolanaSubscriptionRefs(ctx, scopeMerchantID.UUID())
		if err != nil {
			return nil, err
		}
		refs := make([]SubscriptionRef, 0, len(rows))
		for _, row := range rows {
			refs = append(refs, SubscriptionRef{
				SubscriptionPDA:  row.SubscriptionPda,
				PlanPDA:          row.PlanPda,
				SubscriberWallet: row.SubscriberWallet,
			})
		}
		return refs, nil
	}
}

// PlanSourceFromDB lists our plan PDAs for enumeration: locally-known
// subscription rows plus the catalog's psps["solana"].plan_pda settings, so
// a fresh DB can still enumerate from the catalog alone.
func PlanSourceFromDB(d *db.DB) PlanSource {
	return func(ctx context.Context) ([]string, error) {
		set := map[string]struct{}{}
		scopeMerchantID, scopeErr := merchant.Require(ctx)
		if scopeErr != nil {
			return nil, scopeErr
		}
		refs, err := d.Gen(ctx).ListSolanaSubscriptionRefs(ctx, scopeMerchantID.UUID())
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			if pda := strings.TrimSpace(r.PlanPda); pda != "" {
				set[pda] = struct{}{}
			}
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		pspID, err := db.RequirePSPID(ctx)
		if err != nil {
			return nil, err
		}
		bindings, err := d.Gen(ctx).ListPricePSPBindings(ctx, gen.ListPricePSPBindingsParams{MerchantID: mid.UUID(), PspID: &pspID})
		if err != nil {
			return nil, err
		}
		for _, binding := range bindings {
			if binding.Rail == string(models.RailSolana) && binding.PlanPda != nil {
				set[*binding.PlanPda] = struct{}{}
			}
		}
		out := make([]string, 0, len(set))
		for pda := range set {
			out = append(out, pda)
		}
		sort.Strings(out)
		return out, nil
	}
}

// DueSubscriptionSourceFromDB is the due-window source: the program accounts
// of live subscriptions whose next pull is due at or before `before`, filtered
// server-side so the read is due-proportional.
func DueSubscriptionSourceFromDB(d *db.DB) DueSubscriptionSource {
	return func(ctx context.Context, before time.Time) (map[string]struct{}, error) {
		scopeMerchantID, scopeErr := merchant.Require(ctx)
		if scopeErr != nil {
			return nil, scopeErr
		}
		pdas, err := d.Gen(ctx).ListDueSolanaSubscriptionPDAs(ctx, gen.ListDueSolanaSubscriptionPDAsParams{
			MerchantID: scopeMerchantID.UUID(),
			Before:     before.UTC(),
		})
		if err != nil {
			return nil, err
		}
		out := make(map[string]struct{}, len(pdas))
		for _, pda := range pdas {
			out[pda] = struct{}{}
		}
		return out, nil
	}
}

// LocalRecordResolverFromDB resolves pull-intent memo ids. Solana Pay
// transfers settle through their reference ledger and collections; the
// retired price-purchase backfill is not reconstructed. (nil,nil) leaves an
// unmatched wallet scan for operator review.
func LocalRecordResolverFromDB(d *db.DB) LocalRecordResolver {
	return func(ctx context.Context, localID uuid.UUID) (*LocalRecord, error) {
		scopeMerchantID, scopeErr := merchant.Require(ctx)
		if scopeErr != nil {
			return nil, scopeErr
		}
		intent, err := d.Gen(ctx).GetProviderIntent(ctx, gen.GetProviderIntentParams{MerchantID: scopeMerchantID.UUID(), ID: localID})
		if err == nil && intent.IntentType != solanasubs.PullType {
			return nil, nil
		}
		if err == nil {
			rec := &LocalRecord{Kind: LocalKindPullIntent, Rail: intent.Rail}
			var payload struct {
				SubscriptionPDA string `json:"subscription_pda"`
			}
			if len(intent.Payload) > 0 {
				_ = json.Unmarshal(intent.Payload, &payload)
			}
			rec.SubscriptionPDA = strings.TrimSpace(payload.SubscriptionPDA)
			return rec, nil
		}
		if !db.IsNotFound(err) {
			return nil, err
		}
		return nil, nil
	}
}

var _ reconcile.FetcherProvider = (*Rail)(nil)
