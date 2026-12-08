package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/solana/change"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
)

// ArmSolanaRecurringServices assembles Solana rebilling around a dynamic
// cranker set populated from the effective deployment configuration. With zero
// owners and crankers, Solana rebilling is disarmed (one-time Solana payments
// still work); adding keys via Vault hot-reloads the set in place without
// restarting.
func (r *Runtime) ArmSolanaRecurringServices(transit solanaint.TransitClient) {
	if r == nil || r.DB == nil || r.Config == nil || r.SolanaRPCResolver == nil {
		return
	}
	var solCfg billing.SolanaConfig
	if eff := r.EffectiveConfig(); eff != nil {
		solCfg = eff.Solana
	}
	crankers, err := recurring.BuildCrankers(solCfg, transit, controls.View{DB: r.DB})
	if err != nil {
		r.Log.Error("solana: the crankers are not armed; Solana rebilling is off", logx.Err(err))
		crankers = recurring.NewCrankers(controls.View{DB: r.DB})
	}
	if crankers.Len() == 0 {
		r.Log.Debug("solana: no solana.owners or solana.crankers; Solana rebilling is off, one-time Solana payments work")
	}
	r.SolanaCrankers = crankers
	submitter := recurring.NewSignerSubmitter(crankers, r.SolanaRPCResolver.Resolve)
	// The mint lookup of the network each merchant's Solana PSP pays on.
	tokens := recurring.Tokens(r.SolanaRPCResolver.RecurringTokens)
	chainReader := r.SolanaRPCResolver.ChainReader()
	r.SolanaCranker = recurring.NewCrankService(submitter, chainReader)

	if r.SubscriptionLifecycleService == nil {
		return
	}
	plan := recurring.NewPlanServiceWithReader(submitter, chainReader, tokens, r.SolanaRPCResolver.Treasury)
	enroll := recurring.NewEnrollService(chainReader, tokens)
	r.SolanaPlanService = plan
	r.SolanaPrepareCancelService = recurring.NewPrepareCancelService(solanasubs.NewSolanaSubscriptionRepo(r.DB), chainReader)
	r.SolanaPrepareTierChangeService = recurring.NewPrepareTierChangeService(submitter, chainReader, tokens)

	if r.Collector == nil {
		return
	}
	prepare := recurring.NewPrepareSubscribeService(r.Log, submitter, chainReader, tokens)
	r.Collector.SetSolanaRecurring(plan, prepare, enroll)
}

// ReloadSolanaCrankers rebuilds and atomically swaps the deployment's Solana
// plan owners and hot pullers after a live deployment configuration reload.
func (r *Runtime) ReloadSolanaCrankers(cfg billing.SolanaConfig) {
	if r == nil || r.SolanaCrankers == nil || r.DB == nil {
		return
	}
	var transit solanaint.TransitClient
	if r.Vault != nil {
		transit = r.Vault.SolanaTransit
	}
	next, err := recurring.BuildCrankers(cfg, transit, controls.View{DB: r.DB})
	if err != nil {
		r.Log.Error("solana: reload crankers failed; keeping previous crankers", logx.Err(err))
		return
	}
	r.SolanaCrankers.Replace(next)
}

// SolanaPlanPullerSyncItem reports the result of reconciling one Solana Plan
// PDA's on-chain Pullers[4] whitelist.
type SolanaPlanPullerSyncItem struct {
	MerchantID billing.MerchantID
	PSPID      uuid.UUID
	PlanPDA    string
	Owner      string
	Before     []string
	After      []string
	Changed    bool
	DryRun     bool
	Signature  string
	Err        error
}

// SyncSolanaPlanPullers reconciles on-chain Pullers[4] via update_plan across
// every active Solana plan of merchantID (sellable or backing a non-ended
// subscription). When dryRun is true, no transaction is signed or submitted.
func (r *Runtime) SyncSolanaPlanPullers(ctx context.Context, merchantID billing.MerchantID, dryRun bool) ([]SolanaPlanPullerSyncItem, error) {
	if r == nil || r.DB == nil || r.SolanaPlanService == nil {
		return nil, errors.New("solana: plan service is not armed")
	}
	mctx := merchant.WithID(ctx, merchantID)
	plans, err := r.DB.Gen(mctx).ListActiveSolanaPlans(mctx, merchantID.UUID())
	if err != nil {
		return nil, fmt.Errorf("solana: list active plans for merchant %s: %w", merchantID, err)
	}
	items := make([]SolanaPlanPullerSyncItem, 0, len(plans))
	var errs []error
	for _, p := range plans {
		item := SolanaPlanPullerSyncItem{
			MerchantID: merchantID,
			PSPID:      p.PspID,
			PlanPDA:    p.PlanPda,
			Owner:      p.Owner,
			DryRun:     dryRun,
		}
		pda, perr := solanago.PublicKeyFromBase58(strings.TrimSpace(p.PlanPda))
		if perr != nil {
			item.Err = fmt.Errorf("invalid plan_pda %q: %w", p.PlanPda, perr)
			errs = append(errs, item.Err)
			items = append(items, item)
			continue
		}
		pctx := db.WithPSPID(mctx, p.PspID)
		res, serr := r.SolanaPlanService.SyncPlanPullers(pctx, recurring.SyncPlanPullersInput{
			MerchantID: merchantID,
			PlanPDA:    pda,
			DryRun:     dryRun,
		})
		if serr != nil {
			item.Err = serr
			errs = append(errs, serr)
			items = append(items, item)
			continue
		}
		item.Owner = res.Owner.String()
		item.Before = formatNonZeroPubkeys(res.Before)
		item.After = formatNonZeroPubkeys(res.After)
		item.Changed = res.Changed
		item.Signature = res.Signature
		items = append(items, item)
	}
	return items, errors.Join(errs...)
}

func formatNonZeroPubkeys(in [4]solanago.PublicKey) []string {
	out := make([]string, 0, len(in))
	for _, k := range in {
		if !k.IsZero() {
			out = append(out, k.String())
		}
	}
	return out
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

// solanaPlanOwnerUnheld reports whether no listed owner or whitelisted puller
// can pull plans owned by owner now: the truth of its block's cause.
func (r *Runtime) solanaPlanOwnerUnheld(ctx context.Context, owner string) (bool, error) {
	key, err := solanago.PublicKeyFromBase58(owner)
	if err != nil {
		return true, nil
	}
	if r.SolanaCrankers.Len() == 0 {
		return true, nil
	}
	_, err = r.SolanaCrankers.Owner(ctx, key)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, recurring.ErrUnheldPlan) {
		return true, err
	}
	// Owner key itself is not held; check whether every active plan of this
	// owner for the scoped merchant has a held puller in its on-chain Pullers[4].
	if r.DB != nil && r.SolanaPlanService != nil && r.SolanaPlanService.HasReader() {
		if mid, ok := merchant.FromContext(ctx); ok {
			plans, qerr := r.DB.Gen(ctx).ListActiveSolanaPlans(ctx, mid.UUID())
			if qerr != nil {
				return true, qerr
			}
			checked := 0
			for _, p := range plans {
				if p.Owner != owner {
					continue
				}
				pda, perr := solanago.PublicKeyFromBase58(strings.TrimSpace(p.PlanPda))
				if perr != nil {
					return true, nil
				}
				acct, rerr := r.SolanaPlanService.ReadPlanAccount(db.WithPSPID(ctx, p.PspID), pda)
				if rerr != nil {
					return true, rerr
				}
				if perr := r.SolanaPlanService.CanPull(ctx, acct.Owner, acct.Pullers); perr != nil {
					if errors.Is(perr, recurring.ErrUnheldPlan) {
						return true, nil
					}
					return true, perr
				}
				checked++
			}
			if checked > 0 {
				return false, nil
			}
		}
	}
	return true, nil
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
	// Every plan with live subscriptions must have a held owner or whitelisted
	// puller; those of any other key wait, blocked on it.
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
		// Owner key is not held (for example, kept offline after whitelisting
		// hot pullers): check whether its active plans are pullable via Pullers[4].
		mctx := merchant.WithID(ctx, billing.MerchantID(o.MerchantID))
		if stillUnheld, uerr := r.solanaPlanOwnerUnheld(mctx, o.MerchantAddress); uerr == nil && !stillUnheld {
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
