package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/solana/change"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
)

// ArmSolanaRecurringServices assembles Solana rebilling around the
// deployment's listed crankers. With none, Solana rebilling is off: no plan is
// published, no recurring price is offered on Solana and nothing is pulled;
// one-time Solana payments still work. Both composition roots call this once
// merchant configuration is available.
func (r *Runtime) ArmSolanaRecurringServices(transit solanaint.TransitClient) {
	if r == nil || r.DB == nil || r.Config == nil || r.SolanaRPCResolver == nil {
		return
	}
	crankers, err := recurring.BuildCrankers(config.SolanaCrankers(r.Config), transit, CrankerPins{DB: r.DB}, controls.View{DB: r.DB})
	if err != nil {
		r.Log.Error("solana: the crankers are not armed; Solana rebilling is off", logx.Err(err))
		return
	}
	if crankers.Len() == 0 {
		r.Log.Debug("solana: no solana.crankers; Solana rebilling is off, one-time Solana payments work")
		return
	}
	r.SolanaCrankers = crankers
	submitter := recurring.NewSignerSubmitter(crankers, r.SolanaRPCResolver.Resolve)
	// The mint lookup of the network each merchant's Solana PSP pays on.
	tokens := recurring.Tokens(r.SolanaRPCResolver.RecurringTokens)
	r.SetSolanaCranker(recurring.NewCrankService(submitter))

	if r.SubscriptionLifecycleService == nil {
		return
	}
	chainReader := r.SolanaRPCResolver.ChainReader()
	subscriptions := solanasubs.NewSolanaSubscriptionRepo(r.DB)
	plan := recurring.NewPlanServiceWithReader(submitter, chainReader, tokens, r.SolanaRPCResolver.Treasury, r.DestructiveAdmissions)
	enroll := recurring.NewEnrollService(chainReader, tokens)
	r.SetSolanaPlanService(plan)
	r.SetSolanaPrepareCancelService(recurring.NewPrepareCancelService(subscriptions, chainReader))
	r.SetSolanaPrepareTierChangeService(recurring.NewPrepareTierChangeService(submitter, chainReader, tokens))

	if r.CollectionAttemptService == nil {
		return
	}
	prepare := recurring.NewPrepareSubscribeService(r.Log, submitter, chainReader, tokens)
	r.CollectionAttemptService.SetSolanaRecurring(prepare, enroll)
}

// SolanaPlanChanges records Solana plan changes from the chain: the
// solana_tier_change operation, and what the change route records and hints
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

// CrankerPins pins each listed cranker in billing.solana_crankers.
type CrankerPins struct{ DB *db.DB }

// Pin records key for the named cranker unless it is pinned, and answers its
// pin.
func (p CrankerPins) Pin(ctx context.Context, name string, key solanago.PublicKey) (solanago.PublicKey, error) {
	pinned, err := p.DB.Gen(ctx).PinSolanaCranker(ctx, gen.PinSolanaCrankerParams{Name: name, PublicKey: key.String()})
	if err != nil {
		return solanago.PublicKey{}, err
	}
	return solanago.PublicKeyFromBase58(pinned)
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
	// A cranker whose key changed is not served until restored.
	for name, err := range r.SolanaCrankers.Changed(ctx) {
		if err != nil {
			r.Refuse("solana.crankers."+name, err)
		} else {
			r.Unrefuse("solana.crankers." + name)
		}
	}
	var held []solanago.PublicKey
	if r.SolanaCrankers != nil {
		keys, err := r.SolanaCrankers.Keys(ctx)
		if err != nil {
			return err
		}
		held = keys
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
