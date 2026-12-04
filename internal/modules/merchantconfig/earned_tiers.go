package merchantconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

var errTierRulesChanged = errors.New("merchant trust rules changed during refresh")

// ErrTierPending is an account whose first tier waits for a replica that can
// evaluate the active rules: it has no last tier to serve.
var ErrTierPending = apperr.New(http.StatusServiceUnavailable, billing.CodeTrustTierPending, "customer trust tier is awaiting its first evaluation")

// EffectiveTier resolves an account's stored tiers: the higher of its
// assigned tier and its last earned tier (which serves while a refresh is
// due), never evaluated earning DefaultTrustLevel. Its source is explicit
// while the assigned tier is strictly higher. An assigned tier is a lower
// bound for a first evaluation pending; with neither, the tier is pending
// (ErrTierPending).
func (s Settings) EffectiveTier(assigned, earned *string, pending bool) (string, billing.TrustLevelSource, error) {
	if earned == nil && pending {
		if assigned == nil {
			return "", "", ErrTierPending
		}
		return *assigned, billing.TrustLevelExplicit, nil
	}
	tier := DefaultTrustLevel
	if earned != nil {
		tier = *earned
	}
	// A stale earned tier the rules no longer declare ranks as the default.
	earnedRank := s.tierRank(tier)
	if !slices.Contains(s.TierOrder, tier) {
		earnedRank = 0
	}
	switch {
	case assigned != nil && s.tierRank(*assigned) > earnedRank:
		return *assigned, billing.TrustLevelExplicit, nil
	case tier == DefaultTrustLevel:
		return tier, billing.TrustLevelDefault, nil
	}
	return tier, billing.TrustLevelRule, nil
}

// QualifyingTiers are the trust tiers a customer qualifies on in one
// currency, for an allowance's tier level and a tier's entitlement list: its
// effective tier and, beside one staff assigned, the tier it earns, so an
// assignment never lowers it. A first tier still pending is the default.
func (s Settings) QualifyingTiers(assigned, earned *string, pending bool) ([]string, error) {
	tier, _, err := s.EffectiveTier(assigned, earned, pending)
	if errors.Is(err, ErrTierPending) {
		tier, err = DefaultTrustLevel, nil
	}
	if err != nil {
		return nil, err
	}
	tiers := []string{tier}
	if earned != nil && *earned != tier {
		tiers = append(tiers, *earned)
	}
	return tiers, nil
}

func (s Settings) earnedTier(currency string, paid int64, first *time.Time, now time.Time) (string, *time.Time) {
	var next *time.Time
	for _, rule := range s.TrustRules[currency] {
		if paid < rule.NetPaidAmount || rule.Days != 0 && first == nil {
			continue
		}
		if rule.Days != 0 {
			at := first.Add(time.Duration(rule.Days) * 24 * time.Hour).UTC()
			if now.Before(at) {
				if next == nil || at.Before(*next) {
					next = &at
				}
				continue
			}
		}
		return rule.Tier, next
	}
	return DefaultTrustLevel, next
}

func (s Settings) tierRulesDigest() string {
	if len(s.TrustRules) == 0 {
		return ""
	}
	body, _ := json.Marshal(s.TrustRules) // String keys and scalar fields.
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// TierUpdate freezes the rules for one transaction under the merchant's
// shared rule lock.
type TierUpdate struct {
	q          *gen.Queries
	merchant   uuid.UUID
	settings   *Settings
	generation int64
	now        time.Time
}

// PrepareTierUpdate orders rule publication with tier evaluation. A writer
// serving other rules than the active ones keeps the last tiers and queues
// their refresh.
func PrepareTierUpdate(ctx context.Context, q *gen.Queries, merchant uuid.UUID, now time.Time) (TierUpdate, error) {
	u := TierUpdate{q: q, merchant: merchant, now: now}
	var settings Settings
	ready := false
	if cfg := db.MerchantConfigOf(q); cfg != nil {
		if name, doc, err := cfg.MerchantSettings(ctx, billing.MerchantID(merchant)); err == nil {
			settings, err = Normalize(name, doc)
			ready = err == nil
		}
	}
	if err := q.LockTierRulesForRead(ctx, merchant); err != nil {
		return u, err
	}
	active, err := q.GetActiveTierRules(ctx, merchant)
	if err != nil {
		return u, err
	}
	u.generation = active.TierRulesGeneration
	switch {
	case active.Digest == "":
		u.settings = &Settings{}
	case ready && settings.tierRulesDigest() == active.Digest:
		u.settings = &settings
	}
	return u, nil
}

// TierAccount identifies an earned tier independently of a billing account.
type TierAccount struct {
	CustomerID uuid.UUID `json:"customer_id"`
	Currency   string    `json:"currency"`
}

// TierPaymentInputs are the payment facts needed by the trust rules.
type TierPaymentInputs struct {
	NetPaidAmount int64
	FirstPaidAt   *time.Time
}

// PaymentTierInputs reads settled lifetime payments for evaluation or display.
func PaymentTierInputs(ctx context.Context, q *gen.Queries, merchant uuid.UUID, accounts []TierAccount) (map[TierAccount]TierPaymentInputs, error) {
	out := make(map[TierAccount]TierPaymentInputs, len(accounts))
	for page := range slices.Chunk(accounts, tierPage) {
		raw, err := json.Marshal(page)
		if err != nil {
			return nil, err
		}
		rows, err := q.ListPaymentTierInputs(ctx, gen.ListPaymentTierInputsParams{MerchantID: merchant, Accounts: raw})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			in := TierPaymentInputs{NetPaidAmount: row.NetPaidAmount}
			if row.HasFirstPaid {
				in.FirstPaidAt = new(row.FirstPaidAt.UTC())
			}
			out[TierAccount{row.CustomerID, row.Currency}] = in
		}
	}
	return out, nil
}

// Refresh recalculates tiers after a payment write changes their inputs.
// The tier row orders concurrent settlements before each history read.
func (u TierUpdate) Refresh(ctx context.Context, accounts []TierAccount) error {
	for page := range slices.Chunk(accounts, tierPage) {
		raw, err := json.Marshal(page)
		if err != nil {
			return err
		}
		if err := u.q.LockTierAccounts(ctx, gen.LockTierAccountsParams{MerchantID: u.merchant, Accounts: raw}); err != nil {
			return err
		}
		if err := u.evaluate(ctx, page); err != nil {
			return err
		}
	}
	return nil
}

func (u TierUpdate) evaluate(ctx context.Context, accounts []TierAccount) error {
	if len(accounts) == 0 {
		return nil
	}
	if u.settings == nil {
		raw, err := json.Marshal(accounts)
		if err != nil {
			return err
		}
		if err := u.q.MarkEarnedTiersDue(ctx, gen.MarkEarnedTiersDueParams{MerchantID: u.merchant, Accounts: raw, At: u.now}); err != nil {
			return err
		}
		return QueueTierRefresh(ctx, u.q, u.merchant)
	}
	var inputs map[TierAccount]TierPaymentInputs
	if len(u.settings.TrustRules) > 0 {
		var err error
		inputs, err = PaymentTierInputs(ctx, u.q, u.merchant, accounts)
		if err != nil {
			return err
		}
	}
	tiers := make([]earnedTierRow, 0, len(accounts))
	for _, account := range accounts {
		in := inputs[account]
		tiers = append(tiers, u.project(account.CustomerID, account.Currency, in.NetPaidAmount, in.FirstPaidAt))
	}
	return u.write(ctx, tiers)
}

type earnedTierRow struct {
	CustomerID uuid.UUID  `json:"customer_id"`
	Currency   string     `json:"currency"`
	Tier       *string    `json:"tier"`
	NextAt     *time.Time `json:"next_at"`
}

func (u TierUpdate) project(customer uuid.UUID, currency string, paid int64, first *time.Time) earnedTierRow {
	tier, next := u.settings.earnedTier(currency, paid, first, u.now)
	return earnedTierRow{CustomerID: customer, Currency: currency, Tier: &tier, NextAt: next}
}

func (u TierUpdate) write(ctx context.Context, tiers []earnedTierRow) error {
	raw, err := json.Marshal(tiers)
	if err != nil {
		return err
	}
	return u.q.SetEarnedTiers(ctx, gen.SetEarnedTiersParams{MerchantID: u.merchant, Tiers: raw, Generation: u.generation, Now: u.now})
}

const tierPage = 128

// PublishTierRules makes s's rules the active ones: a short write under
// the exclusive rule lock, which orders it with the payment writes that
// evaluate tiers. Changed rules start a generation; the tiers computed before
// it keep serving until openrails.tier_refresh recomputes them, a page per
// transaction.
func (s Settings) PublishTierRules(ctx context.Context, q *gen.Queries, merchant uuid.UUID, revision int64) error {
	if err := q.LockTierRulesForWrite(ctx, merchant); err != nil {
		return err
	}
	active, err := q.GetActiveTierRules(ctx, merchant)
	if err != nil {
		return err
	}
	if revision < active.TierRulesRevision {
		return errTierRulesChanged
	}
	digest := s.tierRulesDigest()
	if active.TierRulesRevision == revision && active.Digest == digest {
		return nil
	}
	if err := q.ActivateTierRules(ctx, gen.ActivateTierRulesParams{MerchantID: merchant, Revision: revision, Digest: digest}); err != nil {
		return err
	}
	if active.Digest == digest {
		return nil
	}
	if has, err := q.MerchantHasEarnedTiers(ctx, merchant); err != nil || !has {
		return err
	}
	return QueueTierRefresh(ctx, q, merchant)
}

// RefreshDueTiers is the billing pass's refresh of every merchant with a
// tier due (an age threshold, or a write a replica could not evaluate) or
// computed under rules since replaced.
func RefreshDueTiers(ctx context.Context, d *db.DB, now time.Time) error {
	failed := failures.New("refresh earned tiers")
	args := gen.ListDueTierMerchantsParams{At: now, RowLimit: tierPage}
	for {
		merchants, err := d.GenDirectory().ListDueTierMerchants(ctx, args)
		if err != nil {
			return errors.Join(failed.Err(), err)
		}
		for _, id := range merchants {
			failed.Add(id.String(), d.RunInMerchantScope(ctx, billing.MerchantID(id), "earned tier refresh", func(ctx context.Context) error {
				return RefreshMerchantTiers(ctx, d, id, now)
			}))
			args.AfterMerchant = id
		}
		if len(merchants) < tierPage {
			return failed.Err()
		}
	}
}

// RefreshMerchantTiers evaluates under the active rules the merchant's tiers
// computed under earlier ones, then its due tiers, a page per transaction.
// A row a payment write holds is left to that write. A replica serving other
// rules refuses it (errTierRulesChanged), so one that serves them takes it.
func RefreshMerchantTiers(ctx context.Context, d *db.DB, merchant uuid.UUID, now time.Time) error {
	for {
		more := false
		err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := d.NewWithPgxTx(tx).Gen(ctx)
			u, err := PrepareTierUpdate(ctx, q, merchant, now)
			if err != nil {
				return err
			}
			if u.settings == nil {
				return errTierRulesChanged
			}
			stale, err := q.ListStaleTierAccounts(ctx, gen.ListStaleTierAccountsParams{MerchantID: merchant, Generation: u.generation, RowLimit: tierPage})
			if err != nil {
				return err
			}
			accounts := make([]TierAccount, 0, tierPage)
			for _, row := range stale {
				accounts = append(accounts, TierAccount{row.CustomerID, row.Currency})
			}
			more = len(stale) == tierPage
			if !more {
				room := tierPage - len(stale)
				due, err := q.ListDueTierAccounts(ctx, gen.ListDueTierAccountsParams{MerchantID: merchant, At: now, RowLimit: int32(room)}) // #nosec G115 -- at most tierPage
				if err != nil {
					return err
				}
				for _, row := range due {
					if a := (TierAccount{row.CustomerID, row.Currency}); !slices.Contains(accounts, a) {
						accounts = append(accounts, a)
					}
				}
				more = len(due) == room
			}
			return u.evaluate(ctx, accounts)
		})
		if err != nil || !more {
			return err
		}
	}
}

// TierRefreshKind refreshes one merchant's due tiers as soon as a write
// leaves one due, rather than at the billing pass.
const TierRefreshKind = "openrails.tier_refresh"

// TierRefreshArgs names one merchant. After is the job already running when
// the write committed: it may have read before it, so this one reads again.
type TierRefreshArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	After      int64     `json:"after,omitempty" river:"unique"`
}

func (TierRefreshArgs) Kind() string { return TierRefreshKind }

// tierRefreshWaiting leaves out completed, so a finished job never absorbs
// the next write.
var tierRefreshWaiting = []rivertype.JobState{
	rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable,
	rivertype.JobStateRunning, rivertype.JobStateScheduled,
}

// InsertOpts coalesce the writes on one merchant into one refresh.
func (TierRefreshArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", Priority: 3, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: tierRefreshWaiting}}
}

// QueueTierRefresh commits a refresh of the merchant's tiers with q's
// transaction, bringing a waiting one forward. Without a River producer the
// billing pass takes them.
func QueueTierRefresh(ctx context.Context, q *gen.Queries, merchant uuid.UUID) error {
	args := TierRefreshArgs{MerchantID: merchant}
	opts := args.InsertOpts()
	for range 4 {
		res, err := db.InsertRiverJobWith(ctx, q, args, &opts)
		if errors.Is(err, db.ErrNoRiverProducer) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("queue tier refresh: %w", err)
		}
		if res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil {
			return nil
		}
		switch res.Job.State {
		case rivertype.JobStateRunning:
			args.After = res.Job.ID
			continue
		case rivertype.JobStateRetryable, rivertype.JobStateScheduled:
			if _, err := db.RetryRiverJobWith(ctx, q, res.Job.ID); err != nil && !errors.Is(err, rivertype.ErrNotFound) {
				return fmt.Errorf("queue tier refresh: %w", err)
			}
		}
		return nil
	}
	return fmt.Errorf("queue tier refresh: jobs already running for merchant %s", merchant)
}
