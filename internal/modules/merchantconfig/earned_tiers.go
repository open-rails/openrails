package merchantconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

var errTierRulesChanged = errors.New("merchant trust rules changed during refresh")

// EffectiveTier resolves an account's stored tier.
func EffectiveTier(explicit, earned *string, waiting bool) (string, error) {
	if explicit != nil && *explicit != "" {
		return *explicit, nil
	}
	if earned != nil {
		return *earned, nil
	}
	if waiting {
		return "", apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "customer trust tier is awaiting refresh")
	}
	return DefaultTrustLevel, nil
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
	q        *gen.Queries
	merchant uuid.UUID
	settings *Settings
	now      time.Time
}

// PrepareTierUpdate locks the publication of new rules against updates to
// paid totals. A writer on a replica still serving old rules leaves the
// affected row pending for the due scan.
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
	switch {
	case active.Digest == "":
		u.settings = &Settings{}
	case ready && settings.tierRulesDigest() == active.Digest:
		u.settings = &settings
	}
	return u, nil
}

// Refresh updates a tier from the paid totals this transaction changed.
func (u TierUpdate) Refresh(ctx context.Context, customer uuid.UUID, currency string) error {
	in, err := u.q.GetPaidTierInputs(ctx, gen.GetPaidTierInputsParams{MerchantID: u.merchant, CustomerID: customer, Currency: currency})
	if err != nil {
		return err
	}
	return u.write(ctx, []earnedTierRow{u.project(customer, currency, in.NetPaidAmount, in.FirstPaidAt)})
}

type earnedTierRow struct {
	CustomerID uuid.UUID  `json:"customer_id"`
	Currency   string     `json:"currency"`
	Tier       *string    `json:"tier"`
	NextAt     *time.Time `json:"next_at"`
}

func (u TierUpdate) project(customer uuid.UUID, currency string, paid int64, first *time.Time) earnedTierRow {
	out := earnedTierRow{CustomerID: customer, Currency: currency}
	if u.settings == nil {
		out.NextAt = &u.now
	} else {
		tier, next := u.settings.earnedTier(currency, paid, first, u.now)
		out.Tier, out.NextAt = &tier, next
	}
	return out
}

func (u TierUpdate) write(ctx context.Context, tiers []earnedTierRow) error {
	if len(tiers) == 0 {
		return nil
	}
	raw, err := json.Marshal(tiers)
	if err != nil {
		return err
	}
	return u.q.SetCustomerEarnedTiers(ctx, gen.SetCustomerEarnedTiersParams{MerchantID: u.merchant, Tiers: raw})
}

const tierPage = 128

// PublishTierRules projects all affected accounts before the cache publishes
// the document. The exclusive lock orders the projection with payment writes.
func (s Settings) PublishTierRules(ctx context.Context, q *gen.Queries, merchant uuid.UUID, revision int64, now time.Time) error {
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
	if active.Digest != digest {
		u := TierUpdate{q: q, merchant: merchant, settings: &s, now: now}
		args := gen.ListTierProjectionInputsParams{MerchantID: merchant, RowLimit: tierPage}
		for {
			rows, err := q.ListTierProjectionInputs(ctx, args)
			if err != nil {
				return err
			}
			tiers := make([]earnedTierRow, 0, len(rows))
			for _, row := range rows {
				tiers = append(tiers, u.project(row.CustomerID, row.Currency, row.NetPaidAmount, row.FirstPaidAt))
				args.AfterCustomer, args.AfterCurrency = row.CustomerID, row.Currency
			}
			if err := u.write(ctx, tiers); err != nil {
				return err
			}
			if len(rows) < tierPage {
				break
			}
		}
	}
	if active.TierRulesRevision == revision && active.Digest == digest {
		return nil
	}
	return q.ActivateTierRules(ctx, gen.ActivateTierRulesParams{MerchantID: merchant, Revision: revision, Digest: digest})
}

// RefreshDueTiers handles earned-tier age thresholds and rows marked pending
// by replicas that were still serving the previous rules.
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
				return refreshMerchantTiers(ctx, d, id, now)
			}))
			args.AfterMerchant = id
		}
		if len(merchants) < tierPage {
			return failed.Err()
		}
	}
}

func refreshMerchantTiers(ctx context.Context, d *db.DB, merchant uuid.UUID, now time.Time) error {
	for {
		var count int
		err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := d.NewWithPgxTx(tx).Gen(ctx)
			u, err := PrepareTierUpdate(ctx, q, merchant, now)
			if err != nil {
				return err
			}
			if u.settings == nil {
				return errTierRulesChanged
			}
			rows, err := q.ListDueTierInputs(ctx, gen.ListDueTierInputsParams{MerchantID: merchant, At: now, RowLimit: tierPage})
			if err != nil {
				return err
			}
			count = len(rows)
			tiers := make([]earnedTierRow, 0, len(rows))
			for _, row := range rows {
				tiers = append(tiers, u.project(row.CustomerID, row.Currency, row.NetPaidAmount, row.FirstPaidAt))
			}
			return u.write(ctx, tiers)
		})
		if err != nil || count < tierPage {
			return err
		}
	}
}
