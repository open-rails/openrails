package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/solana/change"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
)

// ArmSolanaRecurringServices assembles Solana rebilling around a dynamic
// cranker set populated from the effective deployment configuration. With zero
// crankers, Solana rebilling is disarmed (one-time Solana payments still work);
// adding crankers via Vault hot-reloads the set in place without restarting.
func (r *Runtime) ArmSolanaRecurringServices(transit solanaint.TransitClient) {
	if r == nil || r.DB == nil || r.Config == nil || r.SolanaRPCResolver == nil {
		return
	}
	crankers, err := recurring.BuildCrankers(config.SolanaCrankers(r.EffectiveConfig()), transit, controls.View{DB: r.DB})
	if err != nil {
		r.Log.Error("solana: the crankers are not armed; Solana rebilling is off", logx.Err(err))
		crankers = recurring.NewCrankers(controls.View{DB: r.DB})
	}
	if crankers.Len() == 0 {
		r.Log.Debug("solana: no solana.crankers; Solana rebilling is off, one-time Solana payments work")
	}
	r.SolanaCrankers = crankers
	submitter := recurring.NewSignerSubmitter(crankers, r.SolanaRPCResolver.Resolve)
	// The mint lookup of the network each merchant's Solana PSP pays on.
	tokens := recurring.Tokens(r.SolanaRPCResolver.RecurringTokens)
	r.SolanaCranker = recurring.NewCrankService(submitter)

	if r.SubscriptionLifecycleService == nil {
		return
	}
	chainReader := r.SolanaRPCResolver.ChainReader()
	plan := recurring.NewPlanServiceWithReader(submitter, chainReader, tokens, r.SolanaRPCResolver.Treasury)
	enroll := recurring.NewEnrollService(chainReader, tokens)
	r.SolanaPlanService = plan
	r.SolanaPrepareCancelService = recurring.NewPrepareCancelService(solanasubs.NewSolanaSubscriptionRepo(r.DB), chainReader)
	r.SolanaPrepareTierChangeService = recurring.NewPrepareTierChangeService(submitter, chainReader, tokens)

	if r.Collector == nil {
		return
	}
	prepare := recurring.NewPrepareSubscribeService(r.Log, submitter, chainReader, tokens)
	r.Collector.SetSolanaRecurring(prepare, enroll)
}

// ReloadSolanaCrankers rebuilds and atomically swaps the deployment's Solana
// cranker set after a live deployment configuration reload.
func (r *Runtime) ReloadSolanaCrankers(cfgs []billing.SolanaCrankerConfig) {
	if r == nil || r.SolanaCrankers == nil || r.DB == nil {
		return
	}
	var transit solanaint.TransitClient
	if r.Vault != nil {
		transit = r.Vault.SolanaTransit
	}
	next, err := recurring.BuildCrankers(cfgs, transit, controls.View{DB: r.DB})
	if err != nil {
		r.Log.Error("solana: reload crankers failed; keeping previous crankers", logx.Err(err))
		return
	}
	r.SolanaCrankers.Replace(next)
}

// SolanaPlanChanges records Solana plan changes from the chain: the
// Solana tier_change operation, and what the change route records and hints
// through. It needs no cranker; without a chain reader or lifecycle it parks.
func (r *Runtime) SolanaPlanChanges(clock clockwork.Clock) *change.Handler {
	h := &change.Handler{DB: r.DB, Clock: clock, Store: intents.NewStore(r.DB), Log: r.Log}
	if r.SubscriptionLifecycleService != nil {
		h.Lifecycle = r.SubscriptionLifecycleService
	}
	if r.SolanaRPCResolver != nil {
		h.Chain = r.SolanaRPCResolver.ChainReader()
		h.Tokens = recurring.Tokens(r.SolanaRPCResolver.RecurringTokens)
	}
	return h
}

// solanaPlanOwnerUnheld reports whether no listed cranker holds a plan
// owner's key now: the truth of its block's cause.
func (r *Runtime) solanaPlanOwnerUnheld(ctx context.Context, owner string) (bool, error) {
	key, err := solanago.PublicKeyFromBase58(owner)
	if err != nil {
		return true, nil
	}
	if r.SolanaCrankers.Len() == 0 {
		return true, nil
	}
	_, err = r.SolanaCrankers.Owner(ctx, key)
	if errors.Is(err, recurring.ErrUnheldPlan) {
		return true, nil
	}
	return err != nil, err
}

// SolanaCrankersCheck reports signer, ownership and funding warnings.
// It is optional: these warnings never stop the engine.
func (r *Runtime) SolanaCrankersCheck(ctx context.Context) error {
	ownershipErr := r.solanaCrankerOwnershipCheck(ctx)
	balances, balanceErr := r.SolanaCrankerBalances(ctx)
	errs := []error{ownershipErr, balanceErr}
	for _, balance := range balances {
		if balance.Low() {
			errs = append(errs, errors.New(balance.String()))
		}
	}
	return errors.Join(errs...)
}

func (r *Runtime) solanaCrankerOwnershipCheck(ctx context.Context) error {
	if r == nil || r.DB == nil {
		return nil
	}
	// Every plan with live subscriptions must be owned by a key a listed
	// cranker holds now; those of any other key wait, blocked on it.
	held, err := r.SolanaCrankers.Keys(ctx)
	if err != nil {
		return err
	}
	owners, err := solanasubs.NewSolanaSubscriptionRepo(r.DB).ListActiveMerchantWallets(ctx)
	if err != nil {
		return fmt.Errorf("solana crankers: count subscriptions: %w", err)
	}
	var subs, plans int64
	var unheld []string
	for _, o := range owners {
		if slices.ContainsFunc(held, func(k solanago.PublicKey) bool { return k.String() == o.MerchantAddress }) {
			continue
		}
		subs, plans = subs+o.Subscriptions, plans+o.Plans
		if !slices.Contains(unheld, o.MerchantAddress) {
			unheld = append(unheld, o.MerchantAddress)
		}
	}
	if subs == 0 {
		return nil
	}
	slices.Sort(unheld)
	return fmt.Errorf("%w: %d active subscriptions on %d plans are owned by %s", recurring.ErrUnheldPlan, subs, plans, strings.Join(unheld, ", "))
}
