package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/exthttp"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	taxReadOnlyHold          = 30 * time.Second
	taxCommitWaitMaxAge      = 24 * time.Hour
	taxCommitWaitMaxSnoozes  = 300
	taxRateLimitSnoozeCap    = 10 * time.Minute
	taxRateLimitSnoozeMaxAge = time.Hour
)

// isTaxExternalPermanentRefusal reports whether err is a permanent external tax
// refusal safe to cancel immediately (400/404/422 payload/resource refusals,
// 3xx redirects, or non-HTTP config/SSRF/encoding errors). Auth failures
// (401/403, recoverable via Vault credential rotation) and 2xx invalid_response
// (transient proxy truncation/HTML error pages) remain retryable.
func isTaxExternalPermanentRefusal(err error) bool {
	var te *exthttp.Error
	if !errors.As(err, &te) || te.Retryable {
		return false
	}
	if te.StatusCode == http.StatusUnauthorized ||
		te.StatusCode == http.StatusForbidden ||
		te.StatusCode == http.StatusRequestTimeout ||
		te.StatusCode == http.StatusTooManyRequests ||
		(te.StatusCode >= 200 && te.StatusCode < 300) ||
		te.StatusCode >= 500 {
		return false
	}
	return true
}

// taxExternalJobErrorOutcome translates an external TaxCalculator error from
// TaxCommitWorker or TaxReverseWorker into a River job outcome.
func taxExternalJobErrorOutcome(op string, now, createdAt time.Time, err error) error {
	if isTaxExternalPermanentRefusal(err) {
		return river.JobCancel(fmt.Errorf("tax %s: external calculator: %w", op, err))
	}
	var te *exthttp.Error
	if errors.As(err, &te) && te.RetryAfter > 0 {
		if createdAt.IsZero() || now.Sub(createdAt) < taxRateLimitSnoozeMaxAge {
			return river.JobSnooze(min(te.RetryAfter, taxRateLimitSnoozeCap))
		}
	}
	return fmt.Errorf("tax %s: external calculator: %w", op, err)
}

// resolveTaxExternalJobError evaluates taxExternalJobErrorOutcome and ensures a
// High-severity incident is durably recorded before canceling a tax obligation.
func resolveTaxExternalJobError(
	ctx context.Context,
	op string,
	now, createdAt time.Time,
	err error,
	raiseIncident func(context.Context) error,
) error {
	outcome := taxExternalJobErrorOutcome(op, now, createdAt, err)
	var cancel *rivertype.JobCancelError
	if errors.As(outcome, &cancel) && raiseIncident != nil {
		if incErr := raiseIncident(ctx); incErr != nil {
			return fmt.Errorf("tax %s: record refused incident: %w", op, incErr)
		}
	}
	return outcome
}

// taxCommitWaitState tracks commit-wait progress independently of River's
// global snooze counter / CreatedAt so readonly holds never poison the commit
// wait budget. Persisted in River job metadata.output via river.RecordOutput.
type taxCommitWaitState struct {
	WaitSnoozes int       `json:"tax_commit_wait_snoozes,omitempty"`
	WaitSince   time.Time `json:"tax_commit_wait_since,omitempty"`
}

// taxCommitWaitBackoff schedules exponential snooze backoff while
// TaxReverseWorker waits for TaxCommitWorker to record
// external_tax_transaction_id: 5s -> 15s -> 1m -> 5m.
var taxCommitWaitBackoff = []time.Duration{
	5 * time.Second,
	15 * time.Second,
	time.Minute,
	5 * time.Minute,
}

// TaxCommitWorker commits finalized/settled externally-taxed invoices with
// Deps.TaxCalculator.Commit and records external_tax_transaction_id.
type TaxCommitWorker struct {
	WorkerDefaults[jobargs.TaxCommitArgs]
	DB         *db.DB
	Clock      clockwork.Clock
	Calculator billing.TaxCalculator
	Log        *slog.Logger
}

func (w *TaxCommitWorker) Work(ctx context.Context, job *river.Job[jobargs.TaxCommitArgs]) error {
	if w.DB == nil {
		return river.JobCancel(errors.New("tax commit worker is not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.InvoiceID == uuid.Nil {
		return river.JobCancel(errors.New("tax commit: merchant_id and invoice_id are required"))
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	now := timeutil.FirstClock(w.Clock).Now().UTC()

	target, err := tax.LoadCommitTarget(ctx, w.DB, mid, job.Args.InvoiceID)
	if err != nil {
		return err
	}
	if target.ReadOnly {
		return river.JobSnooze(taxReadOnlyHold)
	}
	if target.Skip {
		return nil
	}
	if w.Calculator == nil {
		return errors.New("tax commit: external TaxCalculator is not wired")
	}

	var shippingTaxCode string
	if target.Inv.ShippingAmount > 0 {
		if cfg, ok, err := merchantconfig.NewStore(w.DB).Get(ctx); err == nil && ok {
			shippingTaxCode = cfg.Shipping.TaxCode
		}
	}
	req, err := tax.BuildCommitRequest(mid, target, shippingTaxCode, now)
	if err != nil {
		return river.JobCancel(fmt.Errorf("tax commit: format money: %w", err))
	}

	callCtx, cancel := context.WithTimeout(ctx, tax.ExternalJobTimeout)
	defer cancel()
	res, err := w.Calculator.Commit(callCtx, req)
	if err != nil {
		var createdAt time.Time
		if job.JobRow != nil {
			createdAt = job.CreatedAt
		}
		return resolveTaxExternalJobError(ctx, "commit", now, createdAt, err, func(ctx context.Context) error {
			if incErr := tax.RaiseCommitRefusedIncident(ctx, w.DB, mid, job.Args, err); incErr != nil {
				return incErr
			}
			logx.Or(w.Log).WarnContext(ctx, "tax commit: external calculator permanently refused commit; raised incident and canceling job",
				"merchant_id", job.Args.MerchantID, "invoice_id", job.Args.InvoiceID, logx.Err(err))
			return nil
		})
	}
	txnID := strings.TrimSpace(res.TransactionID)
	if txnID == "" {
		return errors.New("tax commit: external calculator returned empty transaction_id")
	}
	return tax.RecordCommitResult(ctx, w.DB, mid, target.Inv.ID, txnID, now)
}

// TaxReverseWorker reverses external tax transactions with
// Deps.TaxCalculator.Reverse for credit notes, settled standalone refunds, and
// voided open invoices.
type TaxReverseWorker struct {
	WorkerDefaults[jobargs.TaxReverseArgs]
	DB         *db.DB
	Clock      clockwork.Clock
	Calculator billing.TaxCalculator
	Log        *slog.Logger
}

func (w *TaxReverseWorker) Work(ctx context.Context, job *river.Job[jobargs.TaxReverseArgs]) error {
	if w.DB == nil {
		return river.JobCancel(errors.New("tax reverse worker is not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.InvoiceID == uuid.Nil ||
		(job.Args.CreditNoteID == nil && job.Args.PaymentID == nil && !job.Args.InvoiceVoid) {
		return river.JobCancel(errors.New("tax reverse: merchant_id, invoice_id, and credit_note_id, payment_id, or invoice_void are required"))
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	now := timeutil.FirstClock(w.Clock).Now().UTC()

	loaded, err := tax.LoadReverseTarget(ctx, w.DB, mid, job.Args)
	if err != nil {
		return err
	}
	if loaded.ReadOnly {
		return river.JobSnooze(taxReadOnlyHold)
	}
	if loaded.Missing || loaded.AlreadySet {
		return nil
	}
	if loaded.WaitCommit {
		proceed, reloaded, nextState, commitChecked, commitOutstanding, waitErr := resolveTaxCommitWait(
			ctx, now, job,
			func(ctx context.Context) (bool, bool) {
				return taxCommitJobOutstanding(ctx, job.Args.MerchantID, job.Args.InvoiceID)
			},
			func(ctx context.Context) (tax.ReverseLoadResult, error) {
				return tax.LoadReverseTarget(ctx, w.DB, mid, job.Args)
			},
		)
		if waitErr != nil {
			var cancel *rivertype.JobCancelError
			if errors.As(waitErr, &cancel) {
				if incErr := tax.RaiseReversalAbandonedIncident(ctx, w.DB, mid, job.Args, nextState.WaitSnoozes, nextState.WaitSince, commitChecked, commitOutstanding, waitErr); incErr != nil {
					return fmt.Errorf("tax reverse: record abandoned reversal incident: %w", incErr)
				}
				logx.Or(w.Log).WarnContext(ctx, "tax reverse: external tax commit absent or wait window exceeded; raised incident and canceling reversal",
					"merchant_id", job.Args.MerchantID, "invoice_id", job.Args.InvoiceID,
					"commit_checked", commitChecked, "commit_outstanding", commitOutstanding,
					"wait_snoozes", nextState.WaitSnoozes, logx.Err(waitErr))
			} else {
				var snooze *rivertype.JobSnoozeError
				if errors.As(waitErr, &snooze) {
					_ = river.RecordOutput(ctx, nextState)
				}
			}
			return waitErr
		}
		if !proceed {
			return nil
		}
		loaded = reloaded
	}
	if w.Calculator == nil {
		return errors.New("tax reverse: external TaxCalculator is not wired")
	}

	req, err := tax.BuildReverseRequest(mid, loaded, now)
	if err != nil {
		return river.JobCancel(fmt.Errorf("tax reverse: format money: %w", err))
	}

	callCtx, cancel := context.WithTimeout(ctx, tax.ExternalJobTimeout)
	defer cancel()
	res, err := w.Calculator.Reverse(callCtx, req)
	if err != nil {
		var createdAt time.Time
		if job.JobRow != nil {
			createdAt = job.CreatedAt
		}
		return resolveTaxExternalJobError(ctx, "reverse", now, createdAt, err, func(ctx context.Context) error {
			if incErr := tax.RaiseReversalRefusedIncident(ctx, w.DB, mid, job.Args, err); incErr != nil {
				return incErr
			}
			logx.Or(w.Log).WarnContext(ctx, "tax reverse: external calculator permanently refused reversal; raised incident and canceling job",
				"merchant_id", job.Args.MerchantID, "invoice_id", job.Args.InvoiceID, logx.Err(err))
			return nil
		})
	}
	revID := strings.TrimSpace(res.ReversalID)
	if revID == "" {
		return errors.New("tax reverse: external calculator returned empty reversal_id")
	}
	return tax.RecordReverseResult(ctx, w.DB, mid, loaded, revID, now)
}

// taxCommitJobOutstanding checks whether a TaxCommitWorker job for
// (merchantID, invoiceID) is still outstanding in River.
func taxCommitJobOutstanding(ctx context.Context, merchantID, invoiceID uuid.UUID) (checked bool, outstanding bool) {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return false, false
	}
	named := river.NamedArgs{
		"merchant_id": merchantID.String(),
		"invoice_id":  invoiceID.String(),
	}
	found, err := client.JobList(ctx, river.NewJobListParams().
		Kinds(jobargs.KindTaxCommit).
		States(
			rivertype.JobStateAvailable,
			rivertype.JobStatePending,
			rivertype.JobStateRunning,
			rivertype.JobStateRetryable,
			rivertype.JobStateScheduled,
		).
		Where("args->>'merchant_id' = @merchant_id AND args->>'invoice_id' = @invoice_id", named).
		First(1))
	if err != nil {
		return false, false
	}
	return true, len(found.Jobs) > 0
}

// readTaxCommitWaitState reads dedicated commit-wait state from River's
// metadata.output without consulting River's global snooze counter.
func readTaxCommitWaitState(job *river.Job[jobargs.TaxReverseArgs]) taxCommitWaitState {
	if job == nil || job.JobRow == nil || len(job.Metadata) == 0 {
		return taxCommitWaitState{}
	}
	var meta struct {
		Output taxCommitWaitState `json:"output"`
	}
	_ = json.Unmarshal(job.Metadata, &meta)
	return meta.Output
}

// resolveTaxCommitWait checks whether a TaxCommit job is still outstanding,
// re-reads the invoice once when no commit job is outstanding to close the
// TOCTOU race (TaxCommit finishing between GetInvoice and JobList), and
// returns either (proceed=true, reloaded) or a backoff snooze / cancel error.
func resolveTaxCommitWait(
	ctx context.Context,
	now time.Time,
	job *river.Job[jobargs.TaxReverseArgs],
	checkCommit func(context.Context) (checked bool, outstanding bool),
	recheckTarget func(context.Context) (tax.ReverseLoadResult, error),
) (proceed bool, reloaded tax.ReverseLoadResult, nextState taxCommitWaitState, commitChecked bool, commitOutstanding bool, err error) {
	commitChecked, commitOutstanding = checkCommit(ctx)
	if commitChecked && !commitOutstanding && recheckTarget != nil {
		reloaded, err = recheckTarget(ctx)
		if err != nil {
			return false, reloaded, taxCommitWaitState{}, commitChecked, commitOutstanding, err
		}
		if reloaded.ReadOnly {
			return false, reloaded, readTaxCommitWaitState(job), commitChecked, commitOutstanding, river.JobSnooze(taxReadOnlyHold)
		}
		if reloaded.Missing || reloaded.AlreadySet {
			return false, reloaded, taxCommitWaitState{}, commitChecked, commitOutstanding, nil
		}
		if !reloaded.WaitCommit {
			// TaxCommit landed between the first GetInvoice and JobList.
			return true, reloaded, taxCommitWaitState{}, commitChecked, commitOutstanding, nil
		}
	}
	nextState, err = taxCommitWaitOutcome(now, job, commitChecked, commitOutstanding)
	return false, reloaded, nextState, commitChecked, commitOutstanding, err
}

// taxCommitWaitOutcome decides whether TaxReverseWorker should snooze with
// exponential backoff (5s -> 15s -> 1m -> 5m) or cancel via river.JobCancel
// because the TaxCommit job is permanently absent or the dedicated commit-wait
// window has elapsed. Readonly snoozes never advance this state.
func taxCommitWaitOutcome(now time.Time, job *river.Job[jobargs.TaxReverseArgs], commitChecked, commitOutstanding bool) (taxCommitWaitState, error) {
	state := readTaxCommitWaitState(job)
	if state.WaitSince.IsZero() {
		state.WaitSince = now.UTC()
	}
	if commitChecked && !commitOutstanding && state.WaitSnoozes >= 1 {
		return state, river.JobCancel(errors.New("tax reverse: external tax commit is permanently absent (no pending tax_commit job)"))
	}
	if now.Sub(state.WaitSince) >= taxCommitWaitMaxAge {
		return state, river.JobCancel(fmt.Errorf("tax reverse: timed out waiting %s for external tax commit", taxCommitWaitMaxAge))
	}
	if !commitOutstanding && state.WaitSnoozes >= taxCommitWaitMaxSnoozes {
		return state, river.JobCancel(fmt.Errorf("tax reverse: exceeded %d commit-wait snoozes waiting for external tax commit", taxCommitWaitMaxSnoozes))
	}
	idx := state.WaitSnoozes
	if idx < 0 {
		idx = 0
	}
	if idx >= len(taxCommitWaitBackoff) {
		idx = len(taxCommitWaitBackoff) - 1
	}
	state.WaitSnoozes++
	return state, river.JobSnooze(taxCommitWaitBackoff[idx])
}
