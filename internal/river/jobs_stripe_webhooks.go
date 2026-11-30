package riverjobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/webhooks"
)

const KindStripeWebhookReconcile = "openrails.stripe_webhook_reconcile"

// StripeWebhookReconcileInterval is the backstop's cadence: Stripe disables
// or deletes an endpoint without telling OpenRails.
const StripeWebhookReconcileInterval = 24 * time.Hour

// stripeWebhookMerchantBatch bounds each page of the backstop. The work queue
// is the armed-PSP set, so it scales with merchants ON STRIPE, not the
// directory.
const stripeWebhookMerchantBatch = 1000

// FindingStripeWebhookEndpoint is the operator-facing record of a managed
// Stripe webhook endpoint that needs a human: a rollover in flight with
// superseded endpoints still live, or an exhausted endpoint budget.
const FindingStripeWebhookEndpoint = "consistency.stripe_webhook_endpoint"

// StripeWebhookReconcileArgs identifies one Stripe PSP's endpoint pass. A
// payload without a merchant is the fleet backstop.
type StripeWebhookReconcileArgs struct {
	MerchantID uuid.UUID `json:"merchant_id,omitempty"`
	PSPID      uuid.UUID `json:"psp_id,omitzero"`
	// AccountID remains readable by older workers during a rolling upgrade.
	AccountID string `json:"account_id,omitempty"`
}

func (StripeWebhookReconcileArgs) Kind() string { return KindStripeWebhookReconcile }

// InsertOpts keeps one pass of a PSP at a time: a pass queued while one waits
// coalesces with it. A failed one retries a few times; the daily backstop
// covers it after that.
func (a StripeWebhookReconcileArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueBilling, MaxAttempts: 5, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateScheduled, rivertype.JobStateRetryable,
	}}}
}

// QueueStripeWebhooks queues the PSPs' endpoint passes now, in tx. A pass
// waiting for a superseded endpoint's retirement is brought forward; it waits
// again after. Lock rows in PSP order so concurrent producers and workers
// settle the same PSP consistently.
func QueueStripeWebhooks(ctx context.Context, d *db.DB, tx pgx.Tx, mid billing.MerchantID, targets map[uuid.UUID]string) error {
	q := d.NewWithPgxTx(tx).Gen(ctx)
	for _, id := range slices.SortedFunc(maps.Keys(targets), func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) }) {
		_, err := q.LockStripePSPWebhook(ctx, gen.LockStripePSPWebhookParams{MerchantID: mid.UUID(), ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		args := StripeWebhookReconcileArgs{MerchantID: mid.UUID(), PSPID: id, AccountID: targets[id]}
		opts := args.InsertOpts()
		if err := d.QueueRiverJobNowTx(ctx, tx, args, &opts); err != nil {
			return err
		}
	}
	return nil
}

// StripeWebhookDigest is what a PSP's managed endpoint is settled at: the
// pinned API version, the handled events, its URL and the revision of the
// PSP's document. A pass whose digest is no longer current runs again, and a
// boot whose digest differs from the one a PSP was settled at reconciles it.
func StripeWebhookDigest(cfg *billing.Config, accountID, environment string, revision int64) string {
	url, _, _ := catalog.PublicStripeWebhookURL(cfg, accountID)
	events := slices.Sorted(slices.Values(webhooks.HandledStripeEventTypes))
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\n%s\n%s\n%s\n%d", stripeapi.APIVersion, strings.Join(events, ","), url, environment, revision))
	return hex.EncodeToString(sum[:])
}

type StripeWebhookReconcileWorker struct {
	StripeClients *stripeapi.Factory
	WorkerDefaults[StripeWebhookReconcileArgs]
	DB        *db.DB
	Config    *billing.Config
	Merchants *merchants.Service
	Clock     clockwork.Clock
	// Reload reads a merchant's configuration fresh before its pass.
	Reload func(context.Context, billing.MerchantID) error
	Log    *slog.Logger
}

func (StripeWebhookReconcileWorker) Kind() string { return KindStripeWebhookReconcile }

func (w StripeWebhookReconcileWorker) Work(ctx context.Context, job *river.Job[StripeWebhookReconcileArgs]) error {
	if w.DB == nil {
		return fmt.Errorf("stripe webhook reconcile: db not configured")
	}
	if w.Config == nil {
		return fmt.Errorf("stripe webhook reconcile: config not configured")
	}
	if w.Merchants == nil || w.Merchants.Secrets() == nil {
		// Managed webhook registration resolves only from the armed rail state
		// (psps + secret store): without it there is nothing to reconcile.
		w.Log.InfoContext(ctx, "StripeWebhookReconcile: merchants service not armed; skipping")
		return nil
	}
	if job.Args.MerchantID == uuid.Nil {
		return w.backstop(ctx)
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	if w.Reload != nil {
		if err := w.Reload(ctx, mid); err != nil {
			return fmt.Errorf("stripe webhook merchant %s: reload configuration: %w", mid, err)
		}
	}
	if job.Args.PSPID == uuid.Nil {
		if job.Args.AccountID == "" {
			return river.JobCancel(errors.New("stripe webhook reconcile: a merchant's pass names its Stripe PSP"))
		}
		return w.requeueLegacyPass(ctx, job, mid)
	}
	return w.reconcile(ctx, job, mid)
}

// A persisted account-only pass can name both money classes. Replace it with
// exact PSP passes without selecting a credential by the ambiguous account ID.
func (w StripeWebhookReconcileWorker) requeueLegacyPass(ctx context.Context, job *river.Job[StripeWebhookReconcileArgs], mid billing.MerchantID) error {
	ctx = merchant.WithID(ctx, mid)
	psps, err := w.Merchants.ActivePSPScopesForRail(ctx, mid, string(models.RailStripe))
	if err != nil {
		return err
	}
	targets := map[uuid.UUID]string{}
	for _, psp := range psps {
		if psp.AccountID == job.Args.AccountID {
			targets[psp.ID] = psp.AccountID
		}
	}
	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := QueueStripeWebhooks(ctx, w.DB, tx, mid, targets); err != nil {
			return err
		}
		_, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, db.RiverTx(tx), job)
		return err
	})
}

// backstop queues the endpoint pass of each active Stripe PSP of each armed
// merchant.
func (w StripeWebhookReconcileWorker) backstop(ctx context.Context) error {
	var after *uuid.UUID
	var errs error
	for {
		merchantIDs, err := w.DB.GenDirectory().ListRailArmedMerchants(ctx, gen.ListRailArmedMerchantsParams{
			Rails: []string{string(models.RailStripe)}, MerchantLimit: stripeWebhookMerchantBatch, AfterMerchantID: after,
		})
		if err != nil {
			return errors.Join(errs, fmt.Errorf("stripe webhook backstop: list armed merchants: %w", err))
		}
		for _, id := range merchantIDs {
			after = &id
			mid := billing.MerchantID(id)
			psps, err := w.Merchants.ActivePSPScopesForRail(merchant.WithID(ctx, mid), mid, string(models.RailStripe))
			if err == nil && len(psps) > 0 {
				targets := make(map[uuid.UUID]string, len(psps))
				for _, psp := range psps {
					targets[psp.ID] = psp.AccountID
				}
				err = w.DB.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
					return QueueStripeWebhooks(ctx, w.DB, tx, mid, targets)
				})
			}
			if err != nil {
				errs = errors.Join(errs, fmt.Errorf("stripe webhook backstop: merchant %s: %w", mid, err))
			}
		}
		if len(merchantIDs) < stripeWebhookMerchantBatch {
			return errs
		}
	}
}

// reconcile registers, patches or rolls over one PSP's managed endpoint and
// retires the superseded ones whose overlap ended, then settles the pass.
func (w StripeWebhookReconcileWorker) reconcile(ctx context.Context, job *river.Job[StripeWebhookReconcileArgs], mid billing.MerchantID) error {
	pspID := job.Args.PSPID
	// The operator kill switch governs the one destructive act: deleting an
	// endpoint a successor replaced. Registering and patching is additive and
	// always runs, so Stripe can always reach us.
	gate := destructive.New(w.DB)
	now := w.Clock.Now().UTC()
	var pass stripeWebhookPass
	err := w.DB.RunInMerchantScope(ctx, mid, "stripe webhook reconcile", func(ctx context.Context) error {
		psp, found, err := w.Merchants.PSPScopeByID(ctx, mid, pspID)
		if err != nil {
			return fmt.Errorf("load Stripe PSP: %w", err)
		}
		fields := []any{"merchant_id", mid.String(), "psp_id", pspID}
		if !found || psp.Archived || psp.Rail != string(models.RailStripe) {
			// Archived or no longer declared: its endpoint drains untouched.
			w.Log.With(fields...).InfoContext(ctx, "StripeWebhookReconcile: no active Stripe PSP; skipped")
			return nil
		}
		fields = append(fields, "stripe_account_id", psp.AccountID)
		pass.accountID = psp.AccountID
		publication := w.Merchants.StripeWebhookPublication(mid, pspID)
		verdict := gate.CheckMerchant(ctx, mid.UUID())
		res, err := catalog.ReconcileManagedStripeWebhook(ctx, w.Log, catalog.ManagedStripeWebhookParams{
			Publication:         publication,
			StripeClients:       w.StripeClients,
			Config:              w.Config,
			SecretStore:         w.Merchants.Secrets(),
			MerchantID:          mid,
			ProviderEnvironment: psp.Environment,
			PspID:               psp.AccountID,
			EnabledEvents:       webhooks.HandledStripeEventTypes,
			Posture:             controls.View{DB: w.DB}.Posture(ctx, mid.UUID()),
			Now:                 now,
			AllowRetire:         verdict.Allowed,
		})
		if err != nil {
			return err
		}
		// What the pass worked from: the document it loaded, or last wrote.
		if revision, loaded := publication.Revision(); loaded {
			pass.digest = StripeWebhookDigest(w.Config, psp.AccountID, psp.Environment, revision)
		}
		if res.Skipped {
			fields = append(fields, "reason", res.SkipReason)
			w.Log.With(fields...).DebugContext(ctx, "StripeWebhookReconcile: skipped")
			return nil
		}
		fields = append(fields, "action", res.Result.Action)
		fields = append(fields, "endpoint_id", res.Result.EndpointID)
		if len(res.Retired) > 0 {
			fields = append(fields, "retired", res.Retired)
		}
		if !verdict.Allowed && len(res.RetirePending) > 0 {
			fields = append(fields, "gated_reason", verdict.Reason)
		}
		w.Log.With(fields...).InfoContext(ctx, "StripeWebhookReconcile: reconciled")
		if res.OperatorAction != "" {
			w.Log.With(fields...).WarnContext(ctx, "StripeWebhookReconcile: "+res.OperatorAction)
		}
		w.recordEndpointFinding(ctx, mid, psp, res, verdict)
		pass.settled = res.OperatorAction == ""
		if verdict.Allowed {
			for _, pending := range res.RetirePending {
				if d := pending.RetireAfter.Sub(now); d > 0 && (pass.wait == 0 || d < pass.wait) {
					pass.wait = d
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("stripe webhook merchant %s PSP %s: %w", mid, pspID, err)
	}
	if err := w.settle(ctx, job, mid, pass); err != nil {
		return fmt.Errorf("stripe webhook merchant %s PSP %s: settle: %w", mid, pspID, err)
	}
	return nil
}

// stripeWebhookPass is what one PSP pass did.
type stripeWebhookPass struct {
	accountID string
	// digest is the configuration the pass worked from; empty when it read
	// none.
	digest string
	// settled: nothing waits on an operator.
	settled bool
	// wait is how long until a superseded endpoint may be retired.
	wait time.Duration
}

// settle ends the pass in the transaction that records its digest, holding
// the PSP's row lock QueueStripeWebhooks takes: the job completes with it, so a
// change queued after it starts a new pass, and one made while the pass ran
// is seen here. A pass whose configuration changed meanwhile queues the next
// at once; one waiting on a retirement queues it at the deadline.
func (w StripeWebhookReconcileWorker) settle(ctx context.Context, job *river.Job[StripeWebhookReconcileArgs], mid billing.MerchantID, pass stripeWebhookPass) error {
	return w.DB.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
		q := w.DB.NewWithPgxTx(tx).Gen(ctx)
		pspID := job.Args.PSPID
		key, err := q.LockStripePSPWebhook(ctx, gen.LockStripePSPWebhookParams{MerchantID: mid.UUID(), ID: pspID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		changed := false
		wait := time.Duration(0)
		if err == nil && pass.digest != "" {
			revision, environment, ok, err := w.Merchants.StripeWebhookDocumentVersion(ctx, mid, pspID, key)
			if err != nil {
				return fmt.Errorf("read the PSP's document: %w", err)
			}
			changed = ok && StripeWebhookDigest(w.Config, pass.accountID, environment, revision) != pass.digest
			if ok {
				wait = pass.wait
			}
			if ok && !changed && pass.settled {
				if err := q.SetPSPWebhookDigest(ctx, gen.SetPSPWebhookDigestParams{MerchantID: mid.UUID(), ID: pspID, Digest: pass.digest}); err != nil {
					return fmt.Errorf("record webhook digest: %w", err)
				}
			}
		}
		if _, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, db.RiverTx(tx), job); err != nil {
			return err
		}
		args := StripeWebhookReconcileArgs{MerchantID: mid.UUID(), PSPID: pspID, AccountID: pass.accountID}
		opts := args.InsertOpts()
		switch {
		case changed:
			return w.DB.QueueRiverJobNowTx(ctx, tx, args, &opts)
		case wait > 0:
			// River schedules on its own wall clock.
			opts.ScheduledAt = time.Now().Add(wait)
			_, err := w.DB.InsertRiverJobTx(ctx, tx, args, &opts)
			return err
		}
		return nil
	})
}

// recordEndpointFinding opens (or closes) the operator finding for one PSP's
// managed endpoint. Best-effort: the endpoint is already correct in Stripe, and
// failing to file the paperwork must never fail the pass.
func (w StripeWebhookReconcileWorker) recordEndpointFinding(
	ctx context.Context, mid billing.MerchantID, psp merchants.PSPScope,
	res catalog.ManagedStripeWebhookResult, verdict destructive.Verdict,
) {
	subject := "stripe:" + psp.ID.String()
	err := w.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(sctx context.Context) error {
		q := w.DB.Gen(sctx)
		if res.OperatorAction == "" {
			return resolveStripeWebhookFinding(sctx, w.DB, mid, subject)
		}
		evidence, _ := json.Marshal(map[string]any{
			"provider":       "stripe",
			"account_id":     psp.AccountID,
			"environment":    psp.Environment,
			"webhook_url":    res.WebhookURL,
			"action":         string(res.Result.Action),
			"endpoint_id":    res.Result.EndpointID,
			"superseded":     res.RetirePending,
			"retired":        res.Retired,
			"retire_allowed": verdict.Allowed,
			"gate_reason":    verdict.Reason,
		})
		action := res.OperatorAction
		_, uerr := q.UpsertReconciliationFinding(sctx, gen.UpsertReconciliationFindingParams{
			MerchantID:        mid.UUID(),
			PspID:             &psp.ID,
			FindingType:       FindingStripeWebhookEndpoint,
			SubjectKey:        subject,
			Severity:          "high",
			Status:            "requires_review",
			RecommendedAction: &action,
			Evidence:          evidence,
		})
		return uerr
	})
	if err != nil {
		w.Log.WarnContext(ctx, "StripeWebhookReconcile: could not persist the endpoint finding", logx.Err(err), "merchant_id", mid.String(), "psp_id", psp.ID)
	}
}

// resolveStripeWebhookFinding closes a standing finding once the rollover has
// fully drained.
func resolveStripeWebhookFinding(ctx context.Context, database *db.DB, mid billing.MerchantID, subject string) error {
	return database.Gen(ctx).AutoResolveFindingBySubject(ctx, gen.AutoResolveFindingBySubjectParams{
		MerchantID: mid.UUID(), FindingType: FindingStripeWebhookEndpoint, SubjectKey: subject,
	})
}
