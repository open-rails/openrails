package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	taxReadOnlyHold         = 30 * time.Second
	taxCommitWaitMaxAge     = 24 * time.Hour
	taxCommitWaitMaxSnoozes = 300
	taxExternalJobTimeout   = 15 * time.Second

	taxReversalAbandonedSubject = "tax_reversal_uncommitted"
)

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
// It honors the merchant's ReadOnly write posture by snoozing.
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

	var (
		inv      gen.BillingInvoice
		taxLines []gen.BillingInvoiceTaxLine
		readonly bool
		missing  bool
	)
	if err := w.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := w.DB.Gen(ctx)
		ro, err := readOnlyWrites(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		if ro {
			readonly = true
			return nil
		}
		row, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: job.Args.InvoiceID})
		if errors.Is(err, pgx.ErrNoRows) {
			missing = true
			return nil
		}
		if err != nil {
			return err
		}
		inv = row
		if inv.TaxProvider != string(billing.TaxProviderExternal) || inv.ExternalTaxTransactionID != nil || inv.Number == nil ||
			inv.Status == string(billing.InvoiceVoid) || inv.Status == string(billing.InvoiceDraft) {
			return nil
		}
		lines, err := q.ListInvoiceTaxLines(ctx, gen.ListInvoiceTaxLinesParams{MerchantID: mid.UUID(), InvoiceIds: []uuid.UUID{inv.ID}})
		if err != nil {
			return err
		}
		taxLines = lines
		return nil
	}); err != nil {
		return err
	}
	if readonly {
		return river.JobSnooze(taxReadOnlyHold)
	}
	if missing || inv.TaxProvider != string(billing.TaxProviderExternal) || inv.ExternalTaxTransactionID != nil || inv.Number == nil ||
		inv.Status == string(billing.InvoiceVoid) || inv.Status == string(billing.InvoiceDraft) {
		return nil
	}
	if w.Calculator == nil {
		// Durable tax commit obligation: do not permanently cancel if this pod
		// has no external TaxCalculator wired; return an error so a wired pod
		// or retry completes the commit.
		return errors.New("tax commit: external TaxCalculator is not wired")
	}

	money := moneyutil.Wire{}
	wireLines := tax.WireInvoiceTaxLines(&money, inv.Currency, taxLines)
	committedAt := now
	if inv.FinalizedAt != nil {
		committedAt = inv.FinalizedAt.UTC()
	}
	req := billing.TaxCommitRequest{
		MerchantID:         mid,
		InvoiceID:          billing.InvoiceID(inv.ID),
		InvoiceNumber:      *inv.Number,
		CustomerID:         billing.CustomerID(inv.CustomerID),
		Currency:           catalog.Currency(inv.Currency),
		Subtotal:           money.Amount(inv.Subtotal, inv.Currency),
		DiscountAmount:     money.Amount(inv.DiscountAmount, inv.Currency),
		TaxAmount:          money.Amount(inv.TaxAmount, inv.Currency),
		TaxInclusiveAmount: money.Amount(inv.TaxInclusiveAmount, inv.Currency),
		Total:              money.Amount(inv.Total, inv.Currency),
		Address:            tax.ParseStoredAddress(inv.TaxAddress),
		CustomerTaxID:      tax.ParseStoredTaxID(inv.CustomerTaxID),
		TaxExempt:          billing.TaxExempt(inv.TaxExempt),
		TaxLines:           wireLines,
		CommittedAt:        committedAt,
	}
	if inv.ShippingAmount > 0 {
		req.ShippingAmount = money.Amount(inv.ShippingAmount, inv.Currency)
	}
	if inv.TaxCalculationID != nil {
		req.CalculationID = *inv.TaxCalculationID
	}
	if money.Err != nil {
		return river.JobCancel(fmt.Errorf("tax commit: format money: %w", money.Err))
	}

	callCtx, cancel := context.WithTimeout(ctx, taxExternalJobTimeout)
	defer cancel()
	res, err := w.Calculator.Commit(callCtx, req)
	if err != nil {
		return fmt.Errorf("tax commit: external calculator: %w", err)
	}
	txnID := strings.TrimSpace(res.TransactionID)
	if txnID == "" {
		return errors.New("tax commit: external calculator returned empty transaction_id")
	}

	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		locked, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid.UUID(), ID: inv.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := q.SetInvoiceExternalTaxTransactionID(ctx, gen.SetInvoiceExternalTaxTransactionIDParams{
			MerchantID:               mid.UUID(),
			ID:                       inv.ID,
			ExternalTaxTransactionID: txnID,
			Now:                      now,
		}); err != nil {
			return err
		}
		// If the invoice was voided while TaxCalculator.Commit was in flight,
		// immediately enqueue a void reversal so the external tax ledger stays
		// balanced with zero race window.
		if locked.Status == string(billing.InvoiceVoid) && locked.ExternalTaxVoidReversalID == nil {
			return jobargs.QueueTaxReverse(ctx, q, jobargs.TaxReverseArgs{
				MerchantID:  mid.UUID(),
				InvoiceID:   inv.ID,
				InvoiceVoid: true,
			})
		}
		return nil
	})
}

// TaxReverseWorker reverses external tax transactions with
// Deps.TaxCalculator.Reverse for credit notes, settled standalone refunds, and
// voided open invoices. It honors ReadOnly write posture and snoozes until
// commit records external_tax_transaction_id.
type TaxReverseWorker struct {
	WorkerDefaults[jobargs.TaxReverseArgs]
	DB         *db.DB
	Clock      clockwork.Clock
	Calculator billing.TaxCalculator
	Log        *slog.Logger
}

type taxReverseLoadResult struct {
	inv        gen.BillingInvoice
	cn         *gen.BillingCreditNote
	pmt        *gen.BillingPayment
	voidInv    bool
	readonly   bool
	missing    bool
	waitCommit bool
	alreadySet bool
}

func (w *TaxReverseWorker) loadReverseTarget(ctx context.Context, mid billing.MerchantID, args jobargs.TaxReverseArgs) (taxReverseLoadResult, error) {
	var res taxReverseLoadResult
	err := w.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := w.DB.Gen(ctx)
		ro, err := readOnlyWrites(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		if ro {
			res.readonly = true
			return nil
		}
		row, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: args.InvoiceID})
		if errors.Is(err, pgx.ErrNoRows) {
			res.missing = true
			return nil
		}
		if err != nil {
			return err
		}
		res.inv = row
		if res.inv.TaxProvider != string(billing.TaxProviderExternal) {
			res.alreadySet = true
			return nil
		}
		if res.inv.ExternalTaxTransactionID == nil {
			if args.InvoiceVoid && res.inv.Status == string(billing.InvoiceVoid) {
				// Never committed to external engine; nothing to reverse.
				res.alreadySet = true
				return nil
			}
			res.waitCommit = true
			return nil
		}
		if args.InvoiceVoid {
			if res.inv.Status != string(billing.InvoiceVoid) || res.inv.ExternalTaxVoidReversalID != nil {
				res.alreadySet = true
				return nil
			}
			res.voidInv = true
			return nil
		}
		if args.CreditNoteID != nil {
			c, err := q.GetCreditNote(ctx, gen.GetCreditNoteParams{MerchantID: mid.UUID(), ID: *args.CreditNoteID})
			if errors.Is(err, pgx.ErrNoRows) {
				res.missing = true
				return nil
			}
			if err != nil {
				return err
			}
			if c.ExternalTaxReversalID != nil {
				res.alreadySet = true
				return nil
			}
			res.cn = &c
			return nil
		}
		p, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: *args.PaymentID})
		if errors.Is(err, pgx.ErrNoRows) {
			res.missing = true
			return nil
		}
		if err != nil {
			return err
		}
		if p.ExternalTaxReversalID != nil || p.Status == nil || *p.Status != string(billing.PaymentSucceeded) {
			res.alreadySet = true
			return nil
		}
		res.pmt = &p
		return nil
	})
	return res, err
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

	loaded, err := w.loadReverseTarget(ctx, mid, job.Args)
	if err != nil {
		return err
	}
	if loaded.readonly {
		return river.JobSnooze(taxReadOnlyHold)
	}
	if loaded.missing || loaded.alreadySet {
		return nil
	}
	if loaded.waitCommit {
		proceed, reloaded, nextState, commitChecked, commitOutstanding, waitErr := resolveTaxCommitWait(
			ctx, now, job,
			func(ctx context.Context) (bool, bool) {
				return taxCommitJobOutstanding(ctx, job.Args.MerchantID, job.Args.InvoiceID)
			},
			func(ctx context.Context) (taxReverseLoadResult, error) {
				return w.loadReverseTarget(ctx, mid, job.Args)
			},
		)
		if waitErr != nil {
			var cancel *rivertype.JobCancelError
			if errors.As(waitErr, &cancel) {
				if incErr := raiseTaxReversalAbandonedIncident(ctx, w.DB, mid, job.Args, nextState, commitChecked, commitOutstanding, waitErr); incErr != nil {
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
		// Durable tax reversal obligation: do not permanently cancel if this pod
		// has no external TaxCalculator wired; return an error so a wired pod
		// or retry completes the reversal.
		return errors.New("tax reverse: external TaxCalculator is not wired")
	}

	inv, cn, pmt, voidInv := loaded.inv, loaded.cn, loaded.pmt, loaded.voidInv

	money := moneyutil.Wire{}
	req := billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             billing.InvoiceID(inv.ID),
		ExternalTransactionID: *inv.ExternalTaxTransactionID,
		Currency:              catalog.Currency(inv.Currency),
		ReversedAt:            now,
	}
	if voidInv {
		if inv.Number != nil {
			req.Reference = fmt.Sprintf("void:%d", *inv.Number)
		} else {
			req.Reference = "void:" + inv.ID.String()
		}
		req.Reason = "invoice_void"
		req.Amount = money.Amount(inv.Total, inv.Currency)
		req.TaxAmount = money.Amount(inv.TaxAmount+inv.TaxInclusiveAmount, inv.Currency)
		if inv.VoidedAt != nil {
			req.ReversedAt = inv.VoidedAt.UTC()
		}
	} else if cn != nil {
		id := billing.CreditNoteID(cn.ID)
		req.CreditNoteID = &id
		req.Reference = cn.Number
		req.Reason = cn.Reason
		req.Amount = money.Amount(cn.Total, inv.Currency)
		req.TaxAmount = money.Amount(cn.TaxAmount+cn.TaxInclusiveAmount, inv.Currency)
		req.ReversedAt = cn.IssuedAt.UTC()
	} else if pmt != nil {
		id := billing.PaymentID(pmt.ID)
		req.PaymentID = &id
		req.Reference = id.String()
		if pmt.RefundReason != nil {
			req.Reason = *pmt.RefundReason
		}
		gross := -pmt.Amount
		if gross < 0 {
			gross = 0
		}
		var taxAmt int64
		if pmt.TaxReversedAmount != nil {
			taxAmt = *pmt.TaxReversedAmount
		}
		req.Amount = money.Amount(gross, inv.Currency)
		req.TaxAmount = money.Amount(taxAmt, inv.Currency)
		req.ReversedAt = pmt.OccurredAt.UTC()
	}
	if money.Err != nil {
		return river.JobCancel(fmt.Errorf("tax reverse: format money: %w", money.Err))
	}

	callCtx, cancel := context.WithTimeout(ctx, taxExternalJobTimeout)
	defer cancel()
	res, err := w.Calculator.Reverse(callCtx, req)
	if err != nil {
		return fmt.Errorf("tax reverse: external calculator: %w", err)
	}
	revID := strings.TrimSpace(res.ReversalID)
	if revID == "" {
		return errors.New("tax reverse: external calculator returned empty reversal_id")
	}

	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if voidInv {
			_, err := q.SetInvoiceExternalTaxVoidReversalID(ctx, gen.SetInvoiceExternalTaxVoidReversalIDParams{
				MerchantID:                mid.UUID(),
				ID:                        inv.ID,
				ExternalTaxVoidReversalID: revID,
				Now:                       now,
			})
			return err
		}
		if cn != nil {
			_, err := q.SetCreditNoteExternalTaxReversalID(ctx, gen.SetCreditNoteExternalTaxReversalIDParams{
				MerchantID:            mid.UUID(),
				ID:                    cn.ID,
				ExternalTaxReversalID: revID,
			})
			return err
		}
		_, err := q.SetPaymentExternalTaxReversalID(ctx, gen.SetPaymentExternalTaxReversalIDParams{
			MerchantID:            mid.UUID(),
			ID:                    pmt.ID,
			ExternalTaxReversalID: revID,
		})
		return err
	})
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
// metadata.output without consulting River's global snooze counter (which is
// shared with readonly posture holds).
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
	recheckTarget func(context.Context) (taxReverseLoadResult, error),
) (proceed bool, reloaded taxReverseLoadResult, nextState taxCommitWaitState, commitChecked bool, commitOutstanding bool, err error) {
	commitChecked, commitOutstanding = checkCommit(ctx)
	if commitChecked && !commitOutstanding && recheckTarget != nil {
		reloaded, err = recheckTarget(ctx)
		if err != nil {
			return false, reloaded, taxCommitWaitState{}, commitChecked, commitOutstanding, err
		}
		if reloaded.readonly {
			return false, reloaded, readTaxCommitWaitState(job), commitChecked, commitOutstanding, river.JobSnooze(taxReadOnlyHold)
		}
		if reloaded.missing || reloaded.alreadySet {
			return false, reloaded, taxCommitWaitState{}, commitChecked, commitOutstanding, nil
		}
		if !reloaded.waitCommit {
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

func raiseTaxReversalAbandonedIncident(
	ctx context.Context,
	database *db.DB,
	mid billing.MerchantID,
	args jobargs.TaxReverseArgs,
	state taxCommitWaitState,
	commitChecked, commitOutstanding bool,
	cause error,
) error {
	if database == nil {
		return nil
	}
	itemKey := "invoice:" + args.InvoiceID.String()
	targetKind := "invoice_void"
	if args.CreditNoteID != nil {
		itemKey = "credit_note:" + args.CreditNoteID.String()
		targetKind = "credit_note"
	} else if args.PaymentID != nil {
		itemKey = "payment:" + args.PaymentID.String()
		targetKind = "payment_refund"
	}
	evidence, err := json.Marshal(map[string]any{
		"invoice_id":         args.InvoiceID.String(),
		"target_kind":        targetKind,
		"credit_note_id":     args.CreditNoteID,
		"payment_id":         args.PaymentID,
		"invoice_void":       args.InvoiceVoid,
		"wait_snoozes":       state.WaitSnoozes,
		"wait_since":         state.WaitSince,
		"commit_checked":     commitChecked,
		"commit_outstanding": commitOutstanding,
		"reason":             cause.Error(),
	})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("External tax reversal for invoice %s (%s) could not run because the invoice's external tax commit never recorded an external_tax_transaction_id. Verify the invoice in the external tax engine and record or reverse manually.", args.InvoiceID, targetKind)
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		_, err := incidents.Raise(ctx, q, incidents.Incident{
			Merchant: mid.UUID(),
			Type:     incidents.OperationUnsettled,
			Subject:  taxReversalAbandonedSubject,
			Severity: incidents.High,
			Action:   action,
			Evidence: evidence,
		}, incidents.Item{Key: itemKey, Body: evidence})
		return err
	})
}
