package solana

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	solrpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/config"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
	"github.com/open-rails/openrails/internal/logx"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/reconcile"
)

// SubscriptionRef identifies one locally-known on-chain subscription:
// the subscription PDA (which is also the local
// subscriptions.rail_subscription_id for solana memberships) and its
// plan PDA, its price's Solana plan.
type SubscriptionRef struct {
	SubscriptionPDA  string
	PlanPDA          string
	SubscriberWallet string
}

// SubscriptionSource lists the locally-known solana subscriptions whose
// on-chain accounts the fetcher should read.
type SubscriptionSource func(ctx context.Context) ([]SubscriptionRef, error)

// PlanSource lists our plan PDAs (locally-known subscriptions plus the
// catalog's solana plan_pda links) for the permissionless-subscriber
// enumeration. Nil disables that scan.
type PlanSource func(ctx context.Context) ([]string, error)

// DueSubscriptionSource returns the locally-known subscription PDAs
// whose next_pull_at is at or before `before`, answered server-side so the
// read stays due-proportional. Only the routine bulk fetch consults it; Source
// stays exhaustive because narrowed probes and the discovery de-dup set need
// every known ref. Nil disables due-window filtering (every ref every tick).
type DueSubscriptionSource func(ctx context.Context, before time.Time) (map[string]struct{}, error)

// LocalKindPullIntent is the local record a pull's memo names: its
// operation. A Solana Pay transfer settles through its reference ledger and
// its collection, never a memo.
const LocalKindPullIntent = "pull_intent"

// LocalRecord is what a memo local-id resolves to locally.
type LocalRecord struct {
	Kind string // LocalKindPullIntent
	Rail string

	SubscriptionPDA string
}

// LocalRecordResolver resolves a memo local-id against local records.
// (nil, nil) = no local record with that id exists.
type LocalRecordResolver func(ctx context.Context, localID uuid.UUID) (*LocalRecord, error)

// Fetcher reports the on-chain state of the merchant's Solana rail:
// subscriptions and transactions only (no refunds, chargebacks or vault).
// Three lanes:
//
//  1. Locally-known subscription PDAs (Source): account decode plus per-PDA
//     signature classification. The routine bulk fetch reads only the
//     due-window cohort (Due): a cancel/resume has no billing effect before
//     the period boundary. A narrowed probe always reads.
//  2. Per-plan enumeration (Plans): `subscribe` is permissionless, so
//     subscriptions under our plans are enumerated via getProgramAccounts;
//     discovered-not-local ones are marked in Raw and never auto-create
//     billing state. A bulk refresh enumerates all plans on its final
//     window because the scan reads present account state.
//  3. Merchant-wallet scan: the wallet's signature history within
//     Since/Until. Only transactions carrying an `openrails:` memo count, and
//     the memo is a discovery hint, never money truth: money comes from the
//     transfer (pull instruction data or the balance delta), kind from tx
//     shape, and the local-id must resolve consistently and uniquely. Any
//     mismatch or duplicate parks the finding (verify-not-decline).
//
// Normalization:
//   - Status comes from the decoded SubscriptionDelegation account
//     (expires_at_ts 0 => active; future => cancel-at-period-end, normalized
//     active like Stripe; past => canceled). A missing PDA is canceled (revoke
//     closes it). Undecodable bytes fall back to presence inference; the raw
//     bytes stay in Raw either way.
//   - Transactions classify by instruction discriminator: pulls => sale or
//     decline with the instruction's amount; subscribe/cancel/resume/revoke =>
//     lifecycle types. An unfetchable tx falls back to success=>sale /
//     failure=>decline with a note, never an error that kills the window.
//   - Amounts are mint base units, normalized to AmountCents only for
//     registry USD stablecoins at exactly cent-representable values;
//     otherwise AmountCents is 0 and base units stay in Raw. Never rounded.
//   - These are bulk point-in-time reads, not post-tx reads, so plain reads
//     (no *AtSlot / ReadUntilConsistent) are correct.
type Fetcher struct {
	RPC    *solanaint.RPCClient
	Source SubscriptionSource
	// Plans feeds the per-plan subscription enumeration. Nil disables it.
	Plans PlanSource
	// Due feeds the due-window filter for the routine bulk fetch. Nil reads
	// every locally-known ref every tick; narrowed probes always bypass it.
	Due DueSubscriptionSource
	// DueWindowLead extends the due window this far before a subscription's
	// local next_pull_at, so a bulk read includes subscriptions that could be
	// pulled soon (default 4h). Past-due refs stay in-window.
	DueWindowLead time.Duration
	// Resolve resolves memo local-ids against local records for the wallet
	// scan. Nil parks every memo-recognized discovery (unverifiable).
	Resolve LocalRecordResolver
	// MerchantWallet is the PSP's account_id (the receiving wallet) the
	// wallet scan walks. reconcile.FetchParams.AccountID overrides.
	MerchantWallet string
	// SignatureLimit is the per-page size for per-subscription signature
	// listings (default 100, RPC max 1000).
	SignatureLimit int
	// SignatureCap bounds total signatures walked per subscription PDA in a
	// single fetch before flagging truncation (default 1000).
	SignatureCap int
	// mintDecimalsCache memoizes on-chain mint decimals for this fetcher's
	// lifetime; mint decimals are immutable.
	mintDecimalsCache map[string]int
	// WalletScanPageSize / WalletScanCap bound the wallet signature walk
	// (defaults 1000 per page / 10000 signatures per window).
	WalletScanPageSize int
	WalletScanCap      int
	// WalletScanTxCap bounds total GetTransaction calls made by the merchant
	// wallet scan per window (default 500) even under memo spam.
	WalletScanTxCap int
	// Now returns the current time; overridable in tests (nil uses time.Now).
	Now func() time.Time
	Log *slog.Logger
}

// NewFetcher builds a fetcher over the shared RPC client and a local
// subscription source.
func NewFetcher(logger *slog.Logger, rpc *solanaint.RPCClient, source SubscriptionSource) *Fetcher {
	return &Fetcher{RPC: rpc, Source: source, Log: logger}
}

func (f *Fetcher) log() *slog.Logger {
	if f != nil && f.Log != nil {
		return f.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (f *Fetcher) Name() string { return string(reconcile.ProviderSolana) }

func (f *Fetcher) Capabilities() reconcile.Capabilities {
	return reconcile.Capabilities{
		Subscriptions: true,
		Transactions:  true,
		Refunds:       false,
		Chargebacks:   false,
		Vault:         false,
	}
}

const (
	solanaMaxSignaturesPage   = 1000
	defaultSignaturePageSize  = 100
	defaultSignatureCap       = 1000
	defaultWalletScanPageSize = 1000
	defaultWalletScanCap      = 10_000
	defaultWalletScanTxCap    = 500
)

func (f *Fetcher) signaturePageSize() int {
	if f.SignatureLimit > 0 {
		return min(f.SignatureLimit, solanaMaxSignaturesPage)
	}
	return defaultSignaturePageSize
}

func (f *Fetcher) signatureCap() int {
	if f.SignatureCap > 0 {
		return f.SignatureCap
	}
	return max(defaultSignatureCap, f.signaturePageSize())
}

func (f *Fetcher) walletScanPageSize() int {
	if f.WalletScanPageSize > 0 {
		return min(f.WalletScanPageSize, solanaMaxSignaturesPage)
	}
	return defaultWalletScanPageSize
}

func (f *Fetcher) walletScanCap() int {
	if f.WalletScanCap > 0 {
		return f.WalletScanCap
	}
	return defaultWalletScanCap
}

func (f *Fetcher) walletScanTxCap() int {
	if f.WalletScanTxCap > 0 {
		return f.WalletScanTxCap
	}
	return defaultWalletScanTxCap
}

func (f *Fetcher) dueWindowLead() time.Duration {
	if f.DueWindowLead > 0 {
		return f.DueWindowLead
	}
	return 4 * time.Hour
}

func (f *Fetcher) now() time.Time {
	if f.Now != nil {
		return f.Now().UTC()
	}
	return time.Now().UTC() //openrails:clock default when no clock is supplied
}

func (f *Fetcher) Fetch(ctx context.Context, params reconcile.FetchParams) (*reconcile.RemoteSnapshot, error) {
	// Mark all reconciliation RPC reads as bulk so they use dedicated pacing
	// and never cool live checkout/renewal endpoints on HTTP 429.
	ctx = solanaint.Bulk(ctx)

	now := f.now()
	if !params.ObservedAt.IsZero() {
		now = params.ObservedAt.UTC()
	}
	snap := &reconcile.RemoteSnapshot{
		Provider:     reconcile.ProviderSolana,
		FetchedAt:    now,
		Capabilities: f.Capabilities(),
	}

	refs, err := f.Source(ctx)
	if err != nil {
		return nil, fmt.Errorf("solana subscription source: %w", err)
	}

	// Plan accounts are shared across subscribers; decode each once.
	planCache := map[string]*subscriptions.PlanAccount{}
	// A narrowed fetch (one subscription/customer) always reads, bypassing
	// the due-window filter.
	narrowed := params.SubscriptionID != "" || params.CustomerID != ""

	// Due window: bound the routine bulk fetch's chain reads to subs near, at
	// or past their local next_pull_at. dueSet == nil means no filtering (Due
	// not wired, or a narrowed probe).
	var dueSet map[string]struct{}
	if f.Due != nil && !narrowed {
		dueSet, err = f.Due(ctx, now.Add(f.dueWindowLead()))
		if err != nil {
			return nil, fmt.Errorf("solana due-subscription source: %w", err)
		}
	}

	known := make(map[string]struct{}, len(refs))
	var dueRefs []SubscriptionRef
	var duePDAs []solanago.PublicKey
	var duePlanPDAs []string
	for _, ref := range refs {
		// Marked known before the due-window skip: a ref not read this tick is
		// still locally-known, so the discovery lane must not re-surface it as
		// discovered_not_local.
		known[ref.SubscriptionPDA] = struct{}{}
		if params.SubscriptionID != "" && ref.SubscriptionPDA != params.SubscriptionID {
			continue
		}
		if params.CustomerID != "" && ref.SubscriberWallet != params.CustomerID {
			continue
		}
		if dueSet != nil {
			if _, ok := dueSet[ref.SubscriptionPDA]; !ok {
				continue // outside the due window this tick
			}
		}
		subPDA, err := solanago.PublicKeyFromBase58(ref.SubscriptionPDA)
		if err != nil {
			return nil, fmt.Errorf("solana: invalid subscription PDA %q: %w", ref.SubscriptionPDA, err)
		}
		dueRefs = append(dueRefs, ref)
		duePDAs = append(duePDAs, subPDA)
		if p := strings.TrimSpace(ref.PlanPDA); p != "" {
			duePlanPDAs = append(duePlanPDAs, p)
		}
	}

	emittedSigs := map[string]struct{}{}
	anyTruncated := false
	if len(dueRefs) > 0 {
		// Batch-read all due subscription PDAs (chunked at 100 per RPC call)
		// instead of 1-by-1 getAccountInfo loops.
		subDatas, err := f.RPC.GetMultipleAccounts(ctx, duePDAs)
		if err != nil {
			return nil, fmt.Errorf("solana: read subscription accounts (%d): %w", len(duePDAs), err)
		}
		if err := f.prefetchPlans(ctx, duePlanPDAs, planCache); err != nil {
			return nil, err
		}

		for i, ref := range dueRefs {
			sub := f.buildSubscriptionFromData(ctx, ref, subDatas[i], planCache, now)
			snap.Subscriptions = append(snap.Subscriptions, sub)

			txns, truncated, err := f.fetchSignatures(ctx, ref, params)
			if err != nil {
				return nil, err
			}
			if truncated {
				anyTruncated = true
			}
			snap.Transactions = append(snap.Transactions, txns...)
			for j := range txns {
				emittedSigs[txns[j].TransactionID] = struct{}{}
			}
		}
	}

	// Discovery scans are bulk lanes; a narrowed fetch (per-subscription or
	// per-customer probe) skips them.
	if !narrowed {
		if f.Plans != nil && !params.Scope.Has(reconcile.FetchScopeSkipPlanDiscovery) {
			discovered, err := f.enumeratePlanSubscriptions(ctx, known, planCache, now)
			if err != nil {
				return nil, err
			}
			snap.Subscriptions = append(snap.Subscriptions, discovered...)
		}
		txns, truncated, err := f.scanMerchantWallet(ctx, params, emittedSigs)
		if err != nil {
			return nil, err
		}
		if truncated {
			anyTruncated = true
		}
		snap.Transactions = append(snap.Transactions, txns...)
	}

	snap.Coverage.TransactionsPaginatedComplete = !anyTruncated
	if !params.Since.IsZero() {
		since := params.Since.UTC()
		snap.Coverage.TransactionWindowSince = &since
	}
	if !params.Until.IsZero() {
		until := params.Until.UTC()
		snap.Coverage.TransactionWindowUntil = &until
	}

	return snap, nil
}

// maxSanePeriodHours bounds on-chain period_hours before it is turned into a
// time.Duration (100 years; a corrupt value must not overflow the math).
const maxSanePeriodHours = 24 * 366 * 100

func (f *Fetcher) buildSubscriptionFromData(ctx context.Context, ref SubscriptionRef, data []byte, planCache map[string]*subscriptions.PlanAccount, now time.Time) reconcile.RemoteSubscription {
	raw := map[string]any{
		"source":              "solana_subscription_account",
		"subscription_pda":    ref.SubscriptionPDA,
		"plan_pda":            ref.PlanPDA,
		"subscriber_wallet":   ref.SubscriberWallet,
		"account_exists":      len(data) > 0,
		"account_data_base64": base64.StdEncoding.EncodeToString(data),
	}

	sub := reconcile.RemoteSubscription{
		RailSubscriptionID: ref.SubscriptionPDA,
		CustomerID:         ref.SubscriberWallet,
		PlanID:             ref.PlanPDA,
	}
	if len(data) == 0 {
		// The program closes the subscription account on revoke; absence of a
		// once-known account is the on-chain canceled state.
		sub.Status = reconcile.SubscriptionStatusCanceled
		sub.RawStatus = "account_closed"
		sub.Raw = reconcile.RawJSON(raw)
		return sub
	}

	dec, decErr := subscriptions.DecodeSubscriptionAccount(data)
	if decErr != nil {
		// Fall back to presence inference; the base64 in Raw keeps the evidence.
		raw["subscription_decode_error"] = decErr.Error()
		sub.Status = reconcile.SubscriptionStatusActive
		sub.RawStatus = "account_open"
	} else {
		applyDecodedSubscription(&sub, dec, raw, now)
	}

	f.applyPlanAndFiat(ctx, &sub, dec, ref.PlanPDA, raw, planCache, now)

	sub.Raw = reconcile.RawJSON(raw)
	return sub
}

// applyDecodedSubscription maps a decoded SubscriptionDelegation account onto
// the normalized reconcile.RemoteSubscription (status doctrine + next billing window).
// The chain's own declarations override any local ref (drift between them is
// exactly what the diff engine exists to surface).
func applyDecodedSubscription(sub *reconcile.RemoteSubscription, dec *subscriptions.SubscriptionAccount, raw map[string]any, now time.Time) {
	raw["subscription"] = map[string]any{
		"version":                 dec.Version,
		"delegator":               dec.Delegator.String(),
		"delegatee":               dec.Delegatee.String(),
		"payer":                   dec.Payer.String(),
		"init_id":                 dec.InitID,
		"amount":                  strconv.FormatUint(dec.Amount, 10), // mint base units
		"period_hours":            dec.PeriodHours,
		"created_at":              dec.CreatedAt,
		"amount_pulled_in_period": strconv.FormatUint(dec.AmountPulledInPeriod, 10),
		"current_period_start_ts": dec.CurrentPeriodStartTs,
		"expires_at_ts":           dec.ExpiresAtTs,
	}
	sub.CustomerID = dec.Delegator.String()
	sub.PlanID = dec.Delegatee.String()

	switch {
	case dec.ExpiresAtTs == 0:
		sub.Status = reconcile.SubscriptionStatusActive
		sub.RawStatus = "active"
	case now.Unix() < dec.ExpiresAtTs:
		// cancel_subscription set a future valid-until boundary: the
		// on-chain cancel-at-period-end. Normalized active for card-rail
		// parity (Stripe cancel_at_period_end subs stay "active" too).
		sub.Status = reconcile.SubscriptionStatusActive
		sub.RawStatus = "cancel_at_period_end"
	default:
		sub.Status = reconcile.SubscriptionStatusCanceled
		sub.RawStatus = "expires_at_passed"
	}

	if dec.ExpiresAtTs == 0 && dec.PeriodHours > 0 && dec.PeriodHours <= maxSanePeriodHours {
		// Next billing window opens at the current period's end. Not set
		// for canceled subs: no billing follows expires_at_ts.
		next := time.Unix(dec.CurrentPeriodStartTs, 0).UTC().Add(time.Duration(dec.PeriodHours) * time.Hour)
		sub.NextBillingAt = &next
	}
}

// applyPlanAndFiat enriches the subscription with the plan account's
// declarations (plan_ended => expired) and the fiat normalization of the
// recurring amount (the subscription's own terms snapshot, denominated in the
// plan's mint — the subscription account does not store the mint).
func (f *Fetcher) applyPlanAndFiat(ctx context.Context, sub *reconcile.RemoteSubscription, dec *subscriptions.SubscriptionAccount, planPDA string, raw map[string]any, planCache map[string]*subscriptions.PlanAccount, now time.Time) {
	plan, planErr := f.planFor(ctx, planPDA, planCache)
	if planErr == nil && plan != nil {
		raw["plan"] = map[string]any{
			"status":       plan.Status,
			"plan_id":      plan.PlanID,
			"mint":         plan.Mint.String(),
			"amount":       strconv.FormatUint(plan.Amount, 10), // mint base units, NOT cents
			"period_hours": plan.PeriodHours,
			"end_ts":       plan.EndTs,
		}
		if sub.Status == reconcile.SubscriptionStatusActive && plan.EndTs > 0 && time.Unix(plan.EndTs, 0).Before(now) {
			sub.Status = reconcile.SubscriptionStatusExpired
			sub.RawStatus = "plan_ended"
		}
	}

	amountBase := uint64(0)
	if dec != nil {
		amountBase = dec.Amount
	} else if plan != nil {
		amountBase = plan.Amount
	}
	if plan != nil && amountBase > 0 {
		if cents, ok := f.solanaFiatCentsForMint(ctx, plan.Mint.String(), amountBase); ok {
			sub.AmountCents = cents
			sub.Currency = "USD"
		} else {
			raw["fiat_note"] = "unnormalized: mint is not a registry USD stablecoin or amount has sub-cent precision"
		}
	}
}

// prefetchPlans batch-reads uncached plan PDAs via getMultipleAccounts so
// per-subscription normalization avoids N individual getAccountInfo calls.
// Transient RPC failures are non-fatal (matching planFor's resilience), while
// caller context cancellation is propagated immediately.
func (f *Fetcher) prefetchPlans(ctx context.Context, planPDAs []string, cache map[string]*subscriptions.PlanAccount) error {
	var toFetch []string
	var pks []solanago.PublicKey
	seen := make(map[string]struct{}, len(planPDAs))
	for _, p := range planPDAs {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, cached := cache[p]; cached {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		pk, err := solanago.PublicKeyFromBase58(p)
		if err != nil {
			cache[p] = nil
			continue
		}
		toFetch = append(toFetch, p)
		pks = append(pks, pk)
	}
	if len(pks) == 0 {
		return nil
	}
	datas, err := f.RPC.GetMultipleAccounts(ctx, pks)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("solana: prefetch plans (%d): %w", len(pks), ctx.Err())
		}
		f.log().DebugContext(ctx, "solana reconcile: plan batch prefetch failed; falling back to on-demand reads", logx.Err(err), "count", len(pks))
		return nil
	}
	for i, p := range toFetch {
		if len(datas[i]) == 0 {
			cache[p] = nil
			continue
		}
		plan, decErr := subscriptions.DecodePlanAccount(datas[i])
		if decErr != nil {
			cache[p] = nil
			continue
		}
		cache[p] = plan
	}
	return nil
}

// planFor decodes the plan account once per PDA, caching results (nil entries
// cache misses/undecodable accounts so they are not refetched).
func (f *Fetcher) planFor(ctx context.Context, planPDA string, cache map[string]*subscriptions.PlanAccount) (*subscriptions.PlanAccount, error) {
	if planPDA == "" {
		return nil, nil
	}
	if plan, ok := cache[planPDA]; ok {
		return plan, nil
	}
	pk, err := solanago.PublicKeyFromBase58(planPDA)
	if err != nil {
		cache[planPDA] = nil
		return nil, err
	}
	data, err := f.RPC.GetAccountData(ctx, pk)
	if err != nil {
		// Do not cache transient RPC failures.
		return nil, err
	}
	if len(data) == 0 {
		cache[planPDA] = nil
		return nil, nil
	}
	plan, err := subscriptions.DecodePlanAccount(data)
	if err != nil {
		cache[planPDA] = nil
		return nil, err
	}
	cache[planPDA] = plan
	return plan, nil
}

// enumeratePlanSubscriptions lists (getProgramAccounts with dataSlice={0,0})
// every subscription pubkey under our plans, filters out locally-known PDAs,
// and batch-reads only the unknown ones via getMultipleAccounts. Discovered
// accounts are marked discovered_not_local in Raw for operator triage and are
// never auto-materialized.
func (f *Fetcher) enumeratePlanSubscriptions(ctx context.Context, known map[string]struct{}, planCache map[string]*subscriptions.PlanAccount, now time.Time) ([]reconcile.RemoteSubscription, error) {
	plans, err := f.Plans(ctx)
	if err != nil {
		return nil, fmt.Errorf("solana plan source: %w", err)
	}
	seen := map[string]struct{}{}
	var planPDAs []string
	for _, p := range plans {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		planPDAs = append(planPDAs, p)
	}
	sort.Strings(planPDAs)

	var out []reconcile.RemoteSubscription
	for _, planPDA := range planPDAs {
		pk, err := solanago.PublicKeyFromBase58(planPDA)
		if err != nil {
			// A corrupt catalog link must not kill the scan; the other plans
			// still enumerate.
			f.log().WarnContext(ctx, "solana reconcile: skipping undecodable plan PDA in enumeration", logx.Err(err), "plan_pda", planPDA)
			continue
		}
		keys, err := f.RPC.GetProgramAccountKeys(ctx, subscriptions.ProgramID, []solanaint.ProgramAccountFilter{
			{Offset: 0, Bytes: []byte{subscriptions.SubscriptionAccountDiscriminator}},
			{Offset: subscriptions.SubscriptionAccountDelegateeOffset, Bytes: pk.Bytes()},
		})
		if err != nil {
			return nil, fmt.Errorf("solana: enumerate subscriptions for plan %s: %w", planPDA, err)
		}
		var unknownKeys []solanago.PublicKey
		for _, key := range keys {
			if _, ok := known[key.String()]; ok {
				continue // locally-known: lane 1 already normalized it
			}
			unknownKeys = append(unknownKeys, key)
		}
		if len(unknownKeys) == 0 {
			continue
		}
		// Ensure plan account is prefetched before normalizing unknown subs.
		if err := f.prefetchPlans(ctx, []string{planPDA}, planCache); err != nil {
			return nil, err
		}

		datas, err := f.RPC.GetMultipleAccounts(ctx, unknownKeys)
		if err != nil {
			return nil, fmt.Errorf("solana: read discovered subscriptions for plan %s (%d): %w", planPDA, len(unknownKeys), err)
		}
		for i, key := range unknownKeys {
			data := datas[i]
			if len(data) == 0 {
				continue // closed between key listing and batched account read
			}
			pda := key.String()
			raw := map[string]any{
				"source":               "solana_program_scan",
				"discovered_not_local": true,
				"subscription_pda":     pda,
				"plan_pda":             planPDA,
				"account_exists":       true,
				"account_data_base64":  base64.StdEncoding.EncodeToString(data),
			}
			sub := reconcile.RemoteSubscription{RailSubscriptionID: pda, PlanID: planPDA}
			dec, decErr := subscriptions.DecodeSubscriptionAccount(data)
			if decErr != nil {
				raw["subscription_decode_error"] = decErr.Error()
				sub.Status = reconcile.SubscriptionStatusActive
				sub.RawStatus = "account_open"
			} else {
				applyDecodedSubscription(&sub, dec, raw, now)
			}
			f.applyPlanAndFiat(ctx, &sub, dec, planPDA, raw, planCache, now)
			sub.Raw = reconcile.RawJSON(raw)
			out = append(out, sub)
		}
	}
	return out, nil
}

func (f *Fetcher) fetchSignatures(ctx context.Context, ref SubscriptionRef, params reconcile.FetchParams) ([]reconcile.RemoteTransaction, bool, error) {
	var sigs []solanaint.SignatureInfo
	before := ""
	listed := 0
	truncated := false
	pageSize := f.signaturePageSize()
	capLimit := f.signatureCap()

pageLoop:
	for {
		limit := pageSize
		if remaining := capLimit - listed; remaining < limit {
			limit = remaining
		}
		if limit <= 0 {
			truncated = true
			break
		}
		page, err := f.RPC.GetSignaturesForAddressPage(ctx, ref.SubscriptionPDA, before, limit)
		if err != nil {
			return nil, false, fmt.Errorf("solana: signatures for %s: %w", ref.SubscriptionPDA, err)
		}
		if len(page) == 0 {
			break
		}
		listed += len(page)
		for _, sig := range page {
			if sig.BlockTime != nil {
				// Date-window filtering is only possible when the node reported a
				// block time. Listings are newest-first: stop once below Since.
				if !params.Since.IsZero() && sig.BlockTime.Before(params.Since) {
					break pageLoop
				}
				if !params.Until.IsZero() && sig.BlockTime.After(params.Until) {
					continue
				}
			}
			sigs = append(sigs, sig)
		}
		if len(page) < limit {
			break // end of history
		}
		nextBefore := page[len(page)-1].Signature
		if nextBefore == "" || nextBefore == before {
			return nil, false, fmt.Errorf("solana: stalled signature pagination cursor for %s at %q", ref.SubscriptionPDA, before)
		}
		before = nextBefore
	}
	if truncated {
		f.log().WarnContext(ctx, "solana reconcile: subscription signature scan hit safety cap; older signatures truncated",
			"subscription_pda", ref.SubscriptionPDA, "cap", capLimit, "listed", listed, "since", params.Since, "cursor_before", before)
	}

	var out []reconcile.RemoteTransaction
	for _, sig := range sigs {
		txn := reconcile.RemoteTransaction{
			TransactionID:  sig.Signature,
			SubscriptionID: ref.SubscriptionPDA,
			Success:        !sig.HasError,
		}
		if sig.BlockTime != nil {
			txn.OccurredAt = *sig.BlockTime
		}

		raw := map[string]any{
			"source":           "solana_signature",
			"subscription_pda": ref.SubscriptionPDA,
			"signature":        sig.Signature,
			"has_error":        sig.HasError,
		}

		class, meta, cerr := f.classifySignature(ctx, sig.Signature)
		if cerr != nil {
			if ctx.Err() != nil {
				return nil, false, fmt.Errorf("solana: classify %s: %w", sig.Signature, ctx.Err())
			}
			// Resilient fallback: classification is best-effort, the window
			// must survive an unfetchable/unparseable tx.
			raw["classification"] = "signature_only"
			raw["classification_note"] = cerr.Error()
			txn.Type = reconcile.TransactionTypeSale
			if sig.HasError {
				txn.Type = reconcile.TransactionTypeDecline
				txn.DeclineReason = "transaction failed on-chain"
			}
			txn.Raw = reconcile.RawJSON(raw)
			out = append(out, txn)
			continue
		}

		raw["instruction"] = string(class.Kind)
		if len(class.Kinds) > 1 {
			raw["instructions"] = class.Kinds
		}

		switch class.Kind {
		case subscriptions.KindTransferSubscription:
			txn.Type = reconcile.TransactionTypeSale
			if class.Transfer != nil {
				raw["amount_base_units"] = strconv.FormatUint(class.Transfer.Amount, 10)
				raw["mint"] = class.Transfer.Mint.String()
				if cents, ok := f.solanaFiatCentsForMint(ctx, class.Transfer.Mint.String(), class.Transfer.Amount); ok {
					txn.AmountCents = cents
					txn.Currency = "USD"
				} else {
					raw["fiat_note"] = "unnormalized: mint is not a registry USD stablecoin or amount has sub-cent precision"
				}
			}
			if sig.HasError {
				txn.Type = reconcile.TransactionTypeDecline
				txn.DeclineReason = "transaction failed on-chain"
				if meta != nil && meta.Err != nil {
					txn.DeclineReason = fmt.Sprintf("on-chain failure: %v", meta.Err)
				}
			}
		case subscriptions.KindSubscribe:
			txn.Type = reconcile.TransactionTypeSubscribe
		case subscriptions.KindCancelSubscription:
			txn.Type = reconcile.TransactionTypeCancel
		case subscriptions.KindResumeSubscription:
			txn.Type = reconcile.TransactionTypeResume
		case subscriptions.KindRevokeDelegation:
			txn.Type = reconcile.TransactionTypeRevoke
		default:
			// A recognized program instruction that is not a subscription
			// event (create/update plan, init authority) should not appear on
			// a subscription PDA; map it to a sale with the kind noted.
			txn.Type = reconcile.TransactionTypeSale
			if sig.HasError {
				txn.Type = reconcile.TransactionTypeDecline
				txn.DeclineReason = "transaction failed on-chain"
			}
		}

		txn.Raw = reconcile.RawJSON(raw)
		out = append(out, txn)
	}
	return out, truncated, nil
}

// solanaTxClass is the subscriptions-program classification of one fetched
// transaction: the primary instruction kind (a pull wins over lifecycle when a
// tx carries both), its decoded transfer payload for pulls, and every program
// instruction kind seen (for Raw).
type solanaTxClass struct {
	Kind     subscriptions.InstructionKind
	Transfer *subscriptions.TransferData
	// SubscriptionPDA is the pull instruction's first account (the
	// subscription PDA), when resolvable from the static account keys.
	SubscriptionPDA string
	Kinds           []string
}

// classifySignature fetches the transaction and classifies it. Any error is a
// signal to fall back to signature-only classification, never to fail the fetch.
func (f *Fetcher) classifySignature(ctx context.Context, signature string) (solanaTxClass, *solrpc.TransactionMeta, error) {
	tx, meta, err := f.fetchParsedTx(ctx, signature)
	if err != nil {
		return solanaTxClass{}, nil, err
	}
	class, ok := classifySolanaTx(tx)
	if !ok {
		return solanaTxClass{}, meta, fmt.Errorf("no subscriptions-program instruction")
	}
	return class, meta, nil
}

// fetchParsedTx fetches and decodes one transaction.
func (f *Fetcher) fetchParsedTx(ctx context.Context, signature string) (*solanago.Transaction, *solrpc.TransactionMeta, error) {
	tx, meta, _, err := f.fetchParsedTxAt(ctx, signature)
	return tx, meta, err
}

// errMalformedTxPayload distinguishes an unparseable or missing transaction
// body (returned cleanly by RPC) from transient RPC/DB transport errors.
var errMalformedTxPayload = errors.New("malformed transaction payload")

// fetchParsedTxAt is fetchParsedTx with the transaction's block time, nil
// when the chain gives none.
func (f *Fetcher) fetchParsedTxAt(ctx context.Context, signature string) (*solanago.Transaction, *solrpc.TransactionMeta, *time.Time, error) {
	sig, err := solanago.SignatureFromBase58(signature)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: invalid signature: %v", errMalformedTxPayload, err)
	}
	res, err := f.RPC.GetTransaction(ctx, sig)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("get transaction: %w", err)
	}
	if res == nil || res.Transaction == nil {
		return nil, nil, nil, fmt.Errorf("%w: empty transaction result", errMalformedTxPayload)
	}
	tx, err := res.Transaction.GetTransaction()
	if err != nil || tx == nil {
		return nil, nil, nil, fmt.Errorf("%w: decode transaction: %v", errMalformedTxPayload, err)
	}
	var at *time.Time
	if res.BlockTime != nil {
		t := res.BlockTime.Time().UTC()
		at = &t
	}
	return tx, res.Meta, at, nil
}

// classifySolanaTx scans the top-level instructions for the subscriptions
// program and classifies by discriminator. ok=false when the tx carries no
// recognizable program instruction.
func classifySolanaTx(tx *solanago.Transaction) (solanaTxClass, bool) {
	var class solanaTxClass
	for _, ix := range tx.Message.Instructions {
		prog, err := tx.Message.Program(ix.ProgramIDIndex)
		if err != nil || !prog.Equals(subscriptions.ProgramID) {
			continue
		}
		kind, ok := subscriptions.ParseInstructionKind(ix.Data)
		if !ok {
			continue
		}
		class.Kinds = append(class.Kinds, string(kind))
		if kind == subscriptions.KindTransferSubscription {
			// The pull is the money event; it wins as the primary kind.
			class.Kind = kind
			if td, err := subscriptions.DecodeTransferData(ix.Data); err == nil {
				class.Transfer = td
			}
			if len(ix.Accounts) > 0 && int(ix.Accounts[0]) < len(tx.Message.AccountKeys) {
				class.SubscriptionPDA = tx.Message.AccountKeys[ix.Accounts[0]].String()
			}
		} else if class.Kind == "" {
			class.Kind = kind
		}
	}
	return class, class.Kind != ""
}

// wrappedSOLMint is the canonical wrapped-SOL mint; native SOL is named "" or
// this mint.
const wrappedSOLMint = "So11111111111111111111111111111111111111112"

func isNativeSolanaMint(mint string) bool {
	mint = strings.TrimSpace(mint)
	return mint == "" || mint == wrappedSOLMint
}

// walletTransfer is the single asset a transaction moved INTO the merchant
// wallet. Mint == "" means native SOL (BaseUnits are lamports).
type walletTransfer struct {
	Mint      string
	BaseUnits uint64
}

// walletScanCandidate is one memo-recognized wallet transaction awaiting the
// duplicate-local-id pass.
type walletScanCandidate struct {
	txn       reconcile.RemoteTransaction
	raw       map[string]any
	disc      *reconcile.SolanaDiscovery // nil for lifecycle/failed txs (no money claim)
	localID   uuid.UUID
	multiMemo bool
	kind      string
	transfer  walletTransfer
	hasMoney  bool
	moneyNote string
	subPDA    string
	failed    bool
}

// scanMerchantWallet walks the declared merchant wallet's signature history
// inside the Since/Until window, pre-filtering on sig.Memo so GetTransaction is
// only called for transactions carrying a recognized openrails purchase memo.
// Random deposits and foreign memos produce zero GetTransaction calls and zero
// findings by design. Returns (txns, truncated, err) where truncated=true when
// either the signature-walk cap or GetTransaction cap was hit before reaching
// params.Since.
func (f *Fetcher) scanMerchantWallet(ctx context.Context, params reconcile.FetchParams, emitted map[string]struct{}) ([]reconcile.RemoteTransaction, bool, error) {
	wallet := strings.TrimSpace(params.AccountID)
	if wallet == "" {
		wallet = strings.TrimSpace(f.MerchantWallet)
	}
	if wallet == "" {
		return nil, false, nil // no declared wallet: the scan is disarmed
	}
	walletPK, err := solanago.PublicKeyFromBase58(wallet)
	if err != nil {
		return nil, false, fmt.Errorf("solana: merchant wallet account_id %q is not a wallet address: %w", wallet, err)
	}

	// Bounded newest-first pagination; stop at the window floor or either cap.
	var sigs []solanaint.SignatureInfo
	before := ""
	var oldestBlockTime *time.Time
	listed := 0
	capHit := false
	txCapHit := false
	pageSize := f.walletScanPageSize()
	scanCap := f.walletScanCap()
	txCap := f.walletScanTxCap()

pageLoop:
	for {
		limit := pageSize
		if remaining := scanCap - listed; remaining < limit {
			limit = remaining
		}
		if limit <= 0 {
			capHit = true
			break
		}
		page, err := f.RPC.GetSignaturesForAddressPage(ctx, wallet, before, limit)
		if err != nil {
			return nil, false, fmt.Errorf("solana: wallet signatures for %s: %w", wallet, err)
		}
		if len(page) == 0 {
			break
		}
		listed += len(page)
		for _, sig := range page {
			if sig.BlockTime != nil {
				bt := *sig.BlockTime
				oldestBlockTime = &bt
				if !params.Since.IsZero() && bt.Before(params.Since) {
					break pageLoop // listings are newest-first: everything below is out of window
				}
				if !params.Until.IsZero() && bt.After(params.Until) {
					continue
				}
			} else if !params.Since.IsZero() || !params.Until.IsZero() {
				continue // no block time: cannot be proven in-window
			}
			if _, ok := emitted[sig.Signature]; ok {
				continue // already normalized by the per-PDA lane
			}
			if !solanaint.HasPurchaseMemoHint(sig.Memo) {
				continue // no openrails purchase memo: skip GetTransaction
			}
			if len(sigs) >= txCap {
				txCapHit = true
				break pageLoop
			}
			sigs = append(sigs, sig)
		}
		if len(page) < limit {
			break // end of history
		}
		nextBefore := page[len(page)-1].Signature
		if nextBefore == "" || nextBefore == before {
			return nil, false, fmt.Errorf("solana: stalled wallet pagination cursor for %s at %q", wallet, before)
		}
		before = nextBefore
	}
	truncated := capHit || txCapHit
	if truncated {
		f.log().WarnContext(ctx, "solana reconcile: wallet scan hit safety cap before reaching window start; snapshot marked incomplete",
			"wallet", wallet, "listed", listed, "sig_cap", scanCap, "sig_cap_hit", capHit,
			"matched_memos", len(sigs), "tx_cap", txCap, "tx_cap_hit", txCapHit,
			"since", params.Since, "cursor_before", before, "oldest_block_time", oldestBlockTime)
	}

	skipped := 0
	var candidates []*walletScanCandidate
	for _, sig := range sigs {
		c, drop, err := f.buildWalletCandidate(ctx, sig, wallet, walletPK)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, fmt.Errorf("solana: wallet scan %s: %w", sig.Signature, ctx.Err())
			}
			// Every signature in sigs passed HasPurchaseMemoHint: transient RPC
			// or DB resolution errors must fail the window so the watermark does
			// not advance past a missed OpenRails payment. Only genuinely
			// unparseable/empty transaction payloads are skipped, and skipping
			// one marks the snapshot incomplete (truncated = true).
			if errors.Is(err, errMalformedTxPayload) {
				skipped++
				truncated = true
				f.log().WarnContext(ctx, "solana reconcile: wallet scan skipped unparseable memo-matched transaction; snapshot marked incomplete",
					"wallet", wallet, "signature", sig.Signature, logx.Err(err))
				continue
			}
			return nil, false, fmt.Errorf("solana: wallet scan %s: %w", sig.Signature, err)
		}
		if drop {
			continue
		}
		candidates = append(candidates, c)
	}
	if skipped > 0 {
		f.log().WarnContext(ctx, "solana reconcile: wallet scan skipped unparseable memo-matched transactions; snapshot marked incomplete", "wallet", wallet, "skipped", skipped)
	}

	// Duplicate pass: one local-id on several SUCCESSFUL money-bearing
	// signatures can never auto-land — park them all (verify-not-decline).
	counts := map[uuid.UUID]int{}
	for _, c := range candidates {
		if c.disc != nil && !c.failed && c.hasMoney {
			counts[c.localID]++
		}
	}
	out := make([]reconcile.RemoteTransaction, 0, len(candidates))
	for _, c := range candidates {
		if c.disc != nil && !c.failed && c.hasMoney && counts[c.localID] > 1 {
			c.disc.Verdict = "park"
			c.disc.ParkReason = fmt.Sprintf("local-id %s is claimed by %d successful transactions in this window", c.localID, counts[c.localID])
			c.disc.CustomerID, c.disc.PriceID = "", "" // never backfill a duplicate
		}
		if c.disc != nil {
			c.raw["solana_discovery"] = c.disc
		}
		c.txn.Raw = reconcile.RawJSON(c.raw)
		out = append(out, c.txn)
	}
	return out, truncated, nil
}

// buildWalletCandidate fetches, memo-gates, shape-classifies and verifies one
// wallet-history signature. drop=true means the tx is deliberately invisible
// (no recognized memo, or a valueless memo claiming nothing local).
func (f *Fetcher) buildWalletCandidate(ctx context.Context, sig solanaint.SignatureInfo, wallet string, walletPK solanago.PublicKey) (*walletScanCandidate, bool, error) {
	tx, meta, err := f.fetchParsedTx(ctx, sig.Signature)
	if err != nil {
		return nil, false, err
	}

	ids := distinctUUIDs(solanaint.PurchaseMemoLocalIDs(tx))
	if len(ids) == 0 {
		return nil, true, nil // no recognized openrails memo: not ours, by design
	}

	c := &walletScanCandidate{localID: ids[0], multiMemo: len(ids) > 1}
	raw := map[string]any{
		"source":        "solana_wallet_scan",
		"wallet":        wallet,
		"signature":     sig.Signature,
		"has_error":     sig.HasError,
		"memo_local_id": ids[0].String(),
	}
	if len(ids) > 1 {
		all := make([]string, 0, len(ids))
		for _, id := range ids {
			all = append(all, id.String())
		}
		raw["memo_local_ids"] = all
	}
	if len(tx.Message.AccountKeys) > 0 {
		raw["fee_payer"] = tx.Message.AccountKeys[0].String()
	}

	txn := reconcile.RemoteTransaction{TransactionID: sig.Signature, Success: !sig.HasError}
	if sig.BlockTime != nil {
		txn.OccurredAt = *sig.BlockTime
	}

	class, hasClass := classifySolanaTx(tx)
	if hasClass {
		raw["instruction"] = string(class.Kind)
		if len(class.Kinds) > 1 {
			raw["instructions"] = class.Kinds
		}
	}
	switch {
	case hasClass && class.Kind == subscriptions.KindTransferSubscription:
		// Pull: money truth is the instruction's transferData.
		c.kind = reconcile.SolanaDiscoveryKindPull
		c.subPDA = class.SubscriptionPDA
		txn.Type = reconcile.TransactionTypeSale
		txn.SubscriptionID = class.SubscriptionPDA
		if class.Transfer != nil {
			c.transfer = walletTransfer{Mint: class.Transfer.Mint.String(), BaseUnits: class.Transfer.Amount}
			c.hasMoney = true
			raw["amount_base_units"] = strconv.FormatUint(class.Transfer.Amount, 10)
			raw["mint"] = c.transfer.Mint
			raw["payer_wallet"] = class.Transfer.Delegator.String()
		} else {
			c.moneyNote = "pull instruction data undecodable"
		}
	case hasClass:
		// Memo'd lifecycle tx (subscribe/cancel/resume/revoke reference the
		// merchant account): no money moved; evidence only, no verdict.
		switch class.Kind {
		case subscriptions.KindSubscribe:
			txn.Type = reconcile.TransactionTypeSubscribe
		case subscriptions.KindCancelSubscription:
			txn.Type = reconcile.TransactionTypeCancel
		case subscriptions.KindResumeSubscription:
			txn.Type = reconcile.TransactionTypeResume
		case subscriptions.KindRevokeDelegation:
			txn.Type = reconcile.TransactionTypeRevoke
		default:
			return nil, true, nil // plan admin traffic: not a purchase claim
		}
		if sig.HasError {
			txn.Type = reconcile.TransactionTypeDecline
			txn.DeclineReason = "transaction failed on-chain"
		}
		c.txn, c.raw = txn, raw
		return c, false, nil
	default:
		// Plain transfer: money truth is the balance delta into the wallet.
		c.kind = reconcile.SolanaDiscoveryKindOneOff
		txn.Type = reconcile.TransactionTypeSale
		if t, ok, note := walletTransferMoney(meta, tx, walletPK); ok {
			c.transfer = t
			c.hasMoney = true
			if t.Mint == "" {
				raw["lamports"] = t.BaseUnits
				raw["fiat_note"] = "unnormalized: native SOL needs operator pricing (no FX inside reconcile)"
			} else {
				raw["mint"] = t.Mint
				raw["amount_base_units"] = strconv.FormatUint(t.BaseUnits, 10)
			}
		} else {
			c.moneyNote = note
		}
	}

	if sig.HasError {
		// A failed purchase attempt moved no money; keep it as decline
		// evidence without a discovery verdict.
		txn.Type = reconcile.TransactionTypeDecline
		txn.DeclineReason = "transaction failed on-chain"
		if meta != nil && meta.Err != nil {
			txn.DeclineReason = fmt.Sprintf("on-chain failure: %v", meta.Err)
		}
		c.failed = true
		c.txn, c.raw = txn, raw
		return c, false, nil
	}

	if c.hasMoney && c.transfer.Mint != "" {
		if cents, ok := f.solanaFiatCentsForMint(ctx, c.transfer.Mint, c.transfer.BaseUnits); ok {
			txn.AmountCents = cents
			txn.Currency = "USD"
		} else {
			raw["fiat_note"] = "unnormalized: mint is not a registry USD stablecoin or amount has sub-cent precision"
		}
	}

	c.txn, c.raw = txn, raw
	drop, err := f.verifyWalletDiscovery(ctx, c, wallet)
	if err != nil {
		return nil, false, err
	}
	return c, drop, nil
}

// verifyWalletDiscovery applies the memo trust model to one candidate: the
// memo is a discovery hint, never money truth. The local-id must resolve
// consistently and uniquely, and the resolved record's bound expectations
// (recipient wallet, mint, base units) must agree with the on-chain transfer;
// any disagreement parks the finding. drop=true only for a valueless memo
// claiming nothing local (a costless forgery must produce zero noise).
func (f *Fetcher) verifyWalletDiscovery(ctx context.Context, c *walletScanCandidate, wallet string) (bool, error) {
	d := &reconcile.SolanaDiscovery{Verdict: "clean", Kind: c.kind, MemoLocalID: c.localID.String(), LocalKind: "none"}
	c.disc = d
	park := func(reason string) {
		d.Verdict = "park"
		d.ParkReason = reason
	}

	if c.multiMemo {
		park("multiple distinct purchase memos in one transaction")
		return false, nil
	}

	var rec *LocalRecord
	if f.Resolve != nil {
		var rerr error
		rec, rerr = f.Resolve(ctx, c.localID)
		if rerr != nil {
			return false, fmt.Errorf("solana: resolve memo local-id %s: %w", c.localID, rerr)
		}
	}

	if rec == nil {
		if !c.hasMoney {
			return true, nil // no money and no local claim: invisible
		}
		if f.Resolve == nil {
			park("memo local-id resolution is not wired; cannot verify against local records")
			return false, nil
		}
		park("memo names no local record (possible lost local state); importing is an operator decision")
		return false, nil
	}

	switch rec.Kind {
	case LocalKindPullIntent:
		d.LocalKind = rec.Kind
		switch {
		case c.kind != reconcile.SolanaDiscoveryKindPull:
			park("memo resolves to a pull intent but the transaction is not a subscription pull")
		case rec.Rail != "" && rec.Rail != string(reconcile.ProviderSolana):
			park(fmt.Sprintf("memo resolves to a %s intent, not a solana one", rec.Rail))
		case !c.hasMoney:
			park("memo claims a pull but the instruction carries no decodable transfer amount")
		case rec.SubscriptionPDA != "" && rec.SubscriptionPDA != c.subPDA:
			park(fmt.Sprintf("pull intent addresses subscription %s but the transaction pulls %s", rec.SubscriptionPDA, c.subPDA))
		}
		// A clean pull routes through the generic PS-4 correlator lane by
		// subscription PDA; the intent only had to agree.
	default:
		park(fmt.Sprintf("memo resolves to an unrecognized local record kind %q", rec.Kind))
	}
	return false, nil
}

func assetName(mint string) string {
	if isNativeSolanaMint(mint) {
		return "SOL"
	}
	return mint
}

// u64ToI64 converts a uint64 balance/amount to int64, refusing values above
// math.MaxInt64 rather than silently wrapping to negative. Real Solana
// balances never approach this (total SOL supply and any sane SPL mint sit
// many orders of magnitude below it), so a rejection here means the data is
// bogus — safer to treat the transfer as unusable than trust a wrapped delta.
func u64ToI64(u uint64) (int64, bool) {
	if u > math.MaxInt64 {
		return 0, false
	}
	return int64(u), true
}

// i64Delta converts a pre/post uint64 pair to int64 in one call, propagating
// failure if either side overflows.
func i64Delta(post, pre uint64) (int64, int64, bool) {
	p, ok := u64ToI64(post)
	if !ok {
		return 0, 0, false
	}
	q, ok := u64ToI64(pre)
	if !ok {
		return 0, 0, false
	}
	return p, q, true
}

// walletTransferMoney extracts the ONE asset a transaction moved into the
// wallet from the balance metas (the transfer IS the money truth — never the
// memo). ok=false with a note when nothing moved in, several assets did, or
// the meta is unusable.
func walletTransferMoney(meta *solrpc.TransactionMeta, tx *solanago.Transaction, wallet solanago.PublicKey) (walletTransfer, bool, string) {
	if meta == nil {
		return walletTransfer{}, false, "transaction meta unavailable"
	}

	// SPL deltas: sum post-pre over token accounts owned by the wallet, per mint.
	type tokenSnap struct {
		mint   string
		amount uint64
	}
	readTokenBalances := func(balances []solrpc.TokenBalance) map[uint16]tokenSnap {
		out := map[uint16]tokenSnap{}
		for _, tb := range balances {
			if tb.Owner == nil || !tb.Owner.Equals(wallet) || tb.UiTokenAmount == nil {
				continue
			}
			amt, err := strconv.ParseUint(tb.UiTokenAmount.Amount, 10, 64)
			if err != nil {
				continue
			}
			out[tb.AccountIndex] = tokenSnap{mint: tb.Mint.String(), amount: amt}
		}
		return out
	}
	pre := readTokenBalances(meta.PreTokenBalances)
	post := readTokenBalances(meta.PostTokenBalances)
	deltas := map[string]int64{}
	for idx, p := range post {
		postAmt, preAmt, ok := i64Delta(p.amount, pre[idx].amount)
		if !ok {
			return walletTransfer{}, false, "token amount exceeds representable range"
		}
		deltas[p.mint] += postAmt - preAmt
	}
	for idx, p := range pre {
		if _, ok := post[idx]; !ok {
			amt, ok := u64ToI64(p.amount)
			if !ok {
				return walletTransfer{}, false, "token amount exceeds representable range"
			}
			deltas[p.mint] -= amt // account emptied/closed
		}
	}

	var received []walletTransfer
	for mint, delta := range deltas {
		if delta > 0 {
			received = append(received, walletTransfer{Mint: mint, BaseUnits: uint64(delta)})
		}
	}

	// Native SOL delta at the wallet's own account index.
	if tx != nil {
		for i, key := range tx.Message.AccountKeys {
			if !key.Equals(wallet) {
				continue
			}
			if i < len(meta.PreBalances) && i < len(meta.PostBalances) {
				postLamports, preLamports, ok := i64Delta(meta.PostBalances[i], meta.PreBalances[i])
				if !ok {
					return walletTransfer{}, false, "lamport balance exceeds representable range"
				}
				if delta := postLamports - preLamports; delta > 0 {
					received = append(received, walletTransfer{Mint: "", BaseUnits: uint64(delta)})
				}
			}
			break
		}
	}

	switch len(received) {
	case 1:
		return received[0], true, ""
	case 0:
		return walletTransfer{}, false, "no transfer into the merchant wallet"
	default:
		sort.Slice(received, func(i, j int) bool { return received[i].Mint < received[j].Mint })
		names := make([]string, 0, len(received))
		for _, r := range received {
			names = append(names, assetName(r.Mint))
		}
		return walletTransfer{}, false, "ambiguous: multiple assets moved into the wallet (" + strings.Join(names, ", ") + ")"
	}
}

func distinctUUIDs(ids []uuid.UUID) []uuid.UUID {
	seen := map[uuid.UUID]struct{}{}
	var out []uuid.UUID
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// mintDecimals reads a mint's on-chain base-unit precision, memoized for the
// fetcher's lifetime: `decimals` is written once by InitializeMint.
func (f *Fetcher) mintDecimals(ctx context.Context, mint string) (int, bool) {
	mint = strings.TrimSpace(mint)
	if mint == "" || f.RPC == nil {
		return 0, false
	}
	if d, ok := f.mintDecimalsCache[mint]; ok {
		return d, true
	}
	pk, err := solanago.PublicKeyFromBase58(mint)
	if err != nil {
		return 0, false
	}
	d, err := solanaint.ReadMintDecimals(ctx, f.RPC, pk)
	if err != nil {
		return 0, false
	}
	if f.mintDecimalsCache == nil {
		f.mintDecimalsCache = make(map[string]int)
	}
	f.mintDecimalsCache[mint] = d
	return d, true
}

// isUSDStablecoinMint reports whether the mint is USDC: devnet's normalizes
// too, so a sandbox merchant on devnet reconciles as a live one does.
func isUSDStablecoinMint(mint string) bool {
	mint = strings.TrimSpace(mint)
	return mint == solanatokens.MainnetUSDCMint || mint == solanatokens.DevnetUSDCMint
}

// solanaFiatCents converts mint base units to integer cents (the fetchers'
// AmountCents unit) when the mint is a registry USD stablecoin and the value
// is exactly cent-representable at the mint's on-chain decimals. Sub-cent
// precision is never rounded; the caller keeps base units in Raw instead.
func solanaFiatCents(mint string, decimals int, baseUnits uint64) (int64, bool) {
	if !isUSDStablecoinMint(mint) || decimals < 2 || decimals > config.MaxTokenDecimals {
		return 0, false
	}
	perCent := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals-2)), nil)
	cents, rem := new(big.Int).QuoRem(new(big.Int).SetUint64(baseUnits), perCent, new(big.Int))
	if rem.Sign() != 0 || !cents.IsInt64() {
		return 0, false
	}
	return cents.Int64(), true
}

// solanaFiatCentsForMint resolves the mint's on-chain decimals and normalizes.
func (f *Fetcher) solanaFiatCentsForMint(ctx context.Context, mint string, baseUnits uint64) (int64, bool) {
	if !isUSDStablecoinMint(mint) {
		return 0, false
	}
	decimals, ok := f.mintDecimals(ctx, mint)
	if !ok {
		return 0, false
	}
	return solanaFiatCents(mint, decimals, baseUnits)
}
