package riverjobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// SettingsFollowWorker follows one recorded change of a merchant's settings
// into its work in flight: the usage accounts the new terms put due are
// marked, the delinquency transitions they make are announced, open dunning
// cases move onto the current policy, accounts on a changed default low line
// are checked again, and a vault whose card settings changed has its renewing
// cards looked at.
type SettingsFollowWorker struct {
	WorkerDefaults[merchants.SettingsFollowArgs]
	DB     *db.DB
	Ledger *ledger.Service
	Clock  clockwork.Clock
	// Reload reads the merchant's configuration fresh: the work marked here
	// reads the settings from this process's cache.
	Reload func(context.Context, billing.MerchantID) error
}

func (w *SettingsFollowWorker) Work(ctx context.Context, job *river.Job[merchants.SettingsFollowArgs]) error {
	args := job.Args
	mid := billing.MerchantID(args.MerchantID)
	if w.Reload != nil {
		if err := w.Reload(ctx, mid); err != nil {
			return fmt.Errorf("settings follow: reload: %w", err)
		}
	}
	return w.DB.RunInMerchantScope(ctx, mid, "settings follow", func(ctx context.Context) error {
		if args.After != nil {
			if err := w.followMerchant(ctx, args); err != nil {
				return err
			}
		}
		// Due once every replica serves the change.
		due := workerNow(w.Clock).Add(merchantdocs.Recheck)
		for _, key := range args.Vaults {
			for after := uuid.Nil; ; {
				marked, err := w.DB.Gen(ctx).MarkVaultStoredCardChecks(ctx, gen.MarkVaultStoredCardChecksParams{MerchantID: args.MerchantID, CustodianKey: key, Custodians: custodians.KindsAskingForUpdates(), DueAt: due, AfterPaymentMethodID: after, RowLimit: storedCardBatch})
				if err != nil {
					return fmt.Errorf("settings follow: mark vault %s's cards: %w", key, err)
				}
				if len(marked) < storedCardBatch {
					break
				}
				after = slices.MaxFunc(marked, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
			}
		}
		return nil
	})
}

func (w *SettingsFollowWorker) followMerchant(ctx context.Context, args merchants.SettingsFollowArgs) error {
	after, err := settingsOf(args.After)
	if err != nil {
		return nil // a document that does not normalize is not served
	}
	if w.Ledger != nil {
		if err := w.Ledger.MarkUsageAccountsDue(ctx, after); err != nil {
			return fmt.Errorf("settings follow: usage accounts: %w", err)
		}
	}
	// Steps that compare need the settings before; unreadable, they are skipped.
	var before *merchantconfig.Settings
	var lines, dues map[string]int64
	if args.Before != nil {
		b, err := settingsOf(args.Before)
		if err != nil {
			return nil
		}
		before, lines, dues = &b, b.Config.BalanceNotices.LowAmounts, b.Config.BalanceNotices.DueAmounts
		if err := delinquency.MerchantPolicyChange(ctx, w.DB, b, after, args.ChangedAt); err != nil {
			return fmt.Errorf("settings follow: delinquency: %w", err)
		}
	}
	if err := w.replanDunning(ctx, args, before); err != nil {
		return fmt.Errorf("settings follow: dunning: %w", err)
	}
	if w.Ledger == nil {
		return nil
	}
	if err := w.Ledger.FollowDefaultLowLines(ctx, lines, after.Config.BalanceNotices.LowAmounts, args.RecordedAt); err != nil {
		return err
	}
	return w.Ledger.FollowDefaultDueLines(ctx, dues, after.Config.BalanceNotices.DueAmounts, args.RecordedAt)
}

// replanDunning moves open dunning cases onto the merchant's current policy
// from their next step, when it differs from the policy before the change: in
// whatever order follow-ups run, and however often, the cases end on the
// current one. An unknown before re-derives everything. A held-renewal edit
// then re-derives active engine members' access, each in its own transaction;
// a created document has no member on an older rule.
func (w *SettingsFollowWorker) replanDunning(ctx context.Context, args merchants.SettingsFollowArgs, before *merchantconfig.Settings) error {
	var was *collection.Policy
	var current collection.Policy
	if err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := w.DB.NewWithPgxTx(tx)
		var err error
		current, err = subscriptions.DunningPolicy(ctx, d)
		if err != nil {
			return err
		}
		if before != nil {
			if p, err := collection.PolicyOf(before.Config.DunningPolicy); err == nil {
				was = &p
			}
		}
		return subscriptions.ReplanDunningPolicy(ctx, d, args.MerchantID, was, current, args.ChangedAt)
	}); err != nil {
		return err
	}
	if before != nil && (was == nil || was.SuspendWhenHeld != current.SuspendWhenHeld) {
		return subscriptions.ReapplyHeldRenewalAccess(ctx, w.DB, args.MerchantID, args.ChangedAt)
	}
	return nil
}

// settingsOf is a merchant document's settings from its recorded fields,
// whose amounts are native units (config.WireMerchantAmounts reads them).
func settingsOf(fields map[string]json.RawMessage) (merchantconfig.Settings, error) {
	tree := make(map[string]any, len(fields))
	for field, value := range fields {
		decoder := json.NewDecoder(bytes.NewReader(value))
		decoder.UseNumber()
		var v any
		if err := decoder.Decode(&v); err != nil {
			return merchantconfig.Settings{}, err
		}
		tree[field] = v
	}
	if err := config.WireMerchantAmounts(tree); err != nil {
		return merchantconfig.Settings{}, err
	}
	raw, err := json.Marshal(tree)
	if err != nil {
		return merchantconfig.Settings{}, err
	}
	var doc merchantdocs.Merchant
	if err := json.Unmarshal(raw, &doc); err != nil {
		return merchantconfig.Settings{}, err
	}
	return merchantconfig.Normalize(doc.DisplayName, doc.MerchantSettings)
}
