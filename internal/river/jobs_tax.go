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
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	taxReadOnlyHold          = 30 * time.Second
	taxCommitWaitMaxAge      = 24 * time.Hour
	taxCommitWaitMaxSnoozes  = 300
	taxExternalJobTimeout    = 30 * time.Second
	taxRateLimitSnoozeCap    = 10 * time.Minute
	taxRateLimitSnoozeMaxAge = time.Hour

	taxReversalAbandonedSubject = "tax_reversal_uncommitted"
	taxCommitRefusedSubject     = "tax_commit_refused"
	taxReversalRefusedSubject   = "tax_reversal_refused"
)

// isTaxExternalPermanentRefusal reports whether err is a permanent external tax
// refusal safe to cancel immediately (400/404/422 payload/resource refusals,
// 3xx redirects, or non-HTTP config/SSRF/encoding errors). Auth failures
// (401/403, recoverable via Vault credential rotation) and 2xx invalid_response
// (transient proxy truncation/HTML error pages) remain retryable.
func isTaxExternalPermanentRefusal(err error) bool {
	var te *taxhttp.Error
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
// TaxCommitWorker or TaxReverseWorker into a River job outcome:
//   - Permanent client-payload/config refusals cancel immediately.
//   - Rate-limited responses carrying Retry-After snooze (capped at
//     taxRateLimitSnoozeCap) while within taxRateLimitSnoozeMaxAge of job
//     creation, then fall back to normal River retries so jobs cannot loop
//     indefinitely.
//   - Auth failures (401/403), 2xx decode failures, 5xx, timeout, and
//     unclassified errors return for River retry.
func taxExternalJobErrorOutcome(op string, now, createdAt time.Time, err error) error {
	if isTaxExternalPermanentRefusal(err) {
		return river.JobCancel(fmt.Errorf("tax %s: external calculator: %w", op, err))
	}
	var te *taxhttp.Error
	if errors.As(err, &te) && te.RetryAfter > 0 {
		if createdAt.IsZero() || now.Sub(createdAt) < taxRateLimitSnoozeMaxAge {
			return river.JobSnooze(min(te.RetryAfter, taxRateLimitSnoozeCap))
		}
	}
	return fmt.Errorf("tax %s: external calculator: %w", op, err)
}

// resolveTaxExternalJobError evaluates taxExternalJobErrorOutcome and ensures a
// High-severity incident is durably recorded before canceling a tax obligation.
// If incident persistence fails, the error is returned retryable so the
// obligation is never silently dropped.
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
		inv       gen.BillingInvoice
		invLines  []gen.BillingInvoiceLine
		taxLines  []gen.BillingInvoiceTaxLine
		prodInfo  = map[uuid.UUID]taxProductMeta{}
		priceRefs = map[uuid.UUID]billing.PriceID{}
		custName  string
		custEmail string
		readonly  bool
		missing   bool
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
		ilines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: mid.UUID(), InvoiceIds: []uuid.UUID{inv.ID}})
		if err != nil {
			return err
		}
		invLines = ilines
		var priceIDs []uuid.UUID
		for _, il := range invLines {
			if il.ProductID != nil {
				if _, seen := prodInfo[*il.ProductID]; !seen {
					if prod, perr := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: mid.UUID(), ID: *il.ProductID}); perr == nil {
						meta := taxProductMeta{key: prod.Key}
						if prod.TaxCode != nil {
							meta.taxCode = *prod.TaxCode
						}
						prodInfo[*il.ProductID] = meta
					} else if !errors.Is(perr, pgx.ErrNoRows) {
						return perr
					}
				}
			}
			if il.PriceID != nil {
				priceIDs = append(priceIDs, *il.PriceID)
			}
		}
		if len(priceIDs) > 0 {
			refs, rerr := q.ListPriceReferences(ctx, gen.ListPriceReferencesParams{MerchantID: mid.UUID(), Ids: priceIDs})
			if rerr != nil {
				return rerr
			}
			for _, ref := range refs {
				if pid, perr := billing.ParsePriceID(ref.PublicID); perr == nil {
					priceRefs[ref.ID] = pid
				}
			}
		}
		custName, custEmail = tax.LoadCustomerContact(ctx, q, mid.UUID(), inv.CustomerID)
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

	valuation := tax.ParseStoredValuation(inv.TaxValuation)
	formatter := newTaxMoneyFormatter(inv.Currency, valuation)
	wireLines := make([]billing.TaxLine, 0, len(taxLines))
	for _, r := range taxLines {
		id := billing.InvoiceTaxLineID(r.ID)
		var ilID *billing.InvoiceLineID
		if r.InvoiceLineID != nil {
			v := billing.InvoiceLineID(*r.InvoiceLineID)
			ilID = &v
		}
		wireLines = append(wireLines, billing.TaxLine{
			ID:               &id,
			Position:         int(r.Position),
			InvoiceLineID:    ilID,
			DisplayName:      r.DisplayName,
			Jurisdiction:     r.Jurisdiction,
			TaxType:          billing.TaxType(r.TaxType),
			RatePPM:          int(r.RatePpm),
			Inclusive:        r.Inclusive,
			TaxableAmount:    formatter.amount(r.TaxableAmount),
			TaxAmount:        formatter.amount(r.TaxAmount),
			TaxabilityReason: billing.TaxabilityReason(r.TaxabilityReason),
			ProviderRef:      r.ProviderRef,
		})
	}
	commitLines := make([]billing.TaxCommitLine, 0, len(invLines))
	for _, il := range invLines {
		qty := 1
		if il.Quantity != nil && *il.Quantity > 0 {
			qty = int(*il.Quantity)
		}
		taxable := max(il.Amount-il.DiscountAmount, 0)
		cl := billing.TaxCommitLine{
			Position:           int(il.Position),
			InvoiceLineID:      billing.InvoiceLineID(il.ID),
			Description:        il.Description,
			Quantity:           qty,
			Subtotal:           formatter.amount(il.Amount),
			DiscountAmount:     formatter.amount(il.DiscountAmount),
			TaxableAmount:      formatter.amount(taxable),
			TaxAmount:          formatter.amount(il.TaxAmount),
			TaxInclusiveAmount: formatter.amount(il.TaxInclusiveAmount),
		}
		if il.ProductID != nil {
			pid := billing.ProductID(*il.ProductID)
			cl.ProductID = &pid
			if meta, ok := prodInfo[*il.ProductID]; ok {
				cl.ProductKey = meta.key
				cl.TaxCode = meta.taxCode
			}
		}
		if il.PriceID != nil {
			if ref, ok := priceRefs[*il.PriceID]; ok {
				refCopy := ref
				cl.PriceID = &refCopy
			}
		}
		commitLines = append(commitLines, cl)
	}
	committedAt := now
	if inv.FinalizedAt != nil {
		committedAt = inv.FinalizedAt.UTC()
	}
	subAmt := formatter.native(inv.Subtotal)
	discAmt := formatter.native(inv.DiscountAmount)
	shipAmt := formatter.native(inv.ShippingAmount)
	taxAmt := formatter.native(inv.TaxAmount)
	inclAmt := formatter.native(inv.TaxInclusiveAmount)
	totalAmt := formatter.native(inv.Total)
	// When converting non-fiat settlement units (e.g. SOL) to USD, keep the
	// committed header total arithmetically consistent with its converted
	// components so independent half-even rounding never introduces $0.01 drift.
	if valuation != nil && formatter.err == nil {
		totalAmt = max(subAmt-discAmt+shipAmt+taxAmt, 0)
	}
	req := billing.TaxCommitRequest{
		MerchantID:         mid,
		InvoiceID:          billing.InvoiceID(inv.ID),
		InvoiceNumber:      *inv.Number,
		CustomerID:         billing.CustomerID(inv.CustomerID),
		CustomerName:       custName,
		CustomerEmail:      custEmail,
		Behavior:           invoiceTaxBehavior(inv),
		Currency:           catalog.Currency(formatter.reportCurrency),
		SettlementCurrency: catalog.Currency(inv.Currency),
		Valuation:          valuation,
		Subtotal:           formatter.formatNative(subAmt),
		DiscountAmount:     formatter.formatNative(discAmt),
		TaxAmount:          formatter.formatNative(taxAmt),
		TaxInclusiveAmount: formatter.formatNative(inclAmt),
		Total:              formatter.formatNative(totalAmt),
		Address:            tax.ParseStoredAddress(inv.TaxAddress),
		CustomerTaxID:      tax.ParseStoredTaxID(inv.CustomerTaxID),
		TaxExempt:          billing.TaxExempt(inv.TaxExempt),
		Lines:              commitLines,
		TaxLines:           wireLines,
		CommittedAt:        committedAt,
	}
	if inv.TaxProviderKey != nil {
		req.ProviderKey = *inv.TaxProviderKey
	}
	if inv.ShippingAmount > 0 {
		req.ShippingAmount = formatter.formatNative(shipAmt)
		if cfg, ok, err := merchantconfig.NewStore(w.DB).Get(ctx); err == nil && ok {
			req.ShippingTaxCode = strings.TrimSpace(cfg.Shipping.TaxCode)
		}
	}
	if inv.TaxCalculationID != nil {
		req.CalculationID = *inv.TaxCalculationID
	}
	if formatter.err != nil {
		return river.JobCancel(fmt.Errorf("tax commit: format money: %w", formatter.err))
	}

	callCtx, cancel := context.WithTimeout(ctx, taxExternalJobTimeout)
	defer cancel()
	res, err := w.Calculator.Commit(callCtx, req)
	if err != nil {
		var createdAt time.Time
		if job.JobRow != nil {
			createdAt = job.CreatedAt
		}
		return resolveTaxExternalJobError(ctx, "commit", now, createdAt, err, func(ctx context.Context) error {
			if incErr := raiseTaxCommitRefusedIncident(ctx, w.DB, mid, job.Args, err); incErr != nil {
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

type taxProductMeta struct {
	key     string
	taxCode string
}

type taxMoneyFormatter struct {
	sourceCurrency string
	reportCurrency string
	valuation      *billing.TaxValuation
	wire           moneyutil.Wire
	err            error
}

func newTaxMoneyFormatter(sourceCurrency string, val *billing.TaxValuation) *taxMoneyFormatter {
	report := sourceCurrency
	if val != nil && strings.TrimSpace(string(val.TargetCurrency)) != "" {
		report = string(val.TargetCurrency)
	}
	return &taxMoneyFormatter{
		sourceCurrency: sourceCurrency,
		reportCurrency: report,
		valuation:      val,
	}
}

func (f *taxMoneyFormatter) native(amt int64) int64 {
	if f.err != nil {
		return 0
	}
	if f.valuation != nil {
		converted, err := tax.ConvertNativeToUSD(amt, f.sourceCurrency, f.valuation)
		if err != nil {
			f.err = err
			return 0
		}
		return converted
	}
	return amt
}

func (f *taxMoneyFormatter) formatNative(amt int64) catalog.Decimal {
	if f.err != nil {
		return "0"
	}
	d := f.wire.Amount(amt, f.reportCurrency)
	if f.wire.Err != nil && f.err == nil {
		f.err = f.wire.Err
	}
	return d
}

func (f *taxMoneyFormatter) amount(native int64) catalog.Decimal {
	return f.formatNative(f.native(native))
}

func invoiceTaxBehavior(inv gen.BillingInvoice) billing.TaxBehavior {
	if inv.TaxBehavior != nil {
		if b := billing.TaxBehavior(*inv.TaxBehavior); b.Valid() {
			return b
		}
	}
	if inv.TaxInclusiveAmount > 0 && inv.TaxAmount == 0 {
		return billing.TaxBehaviorInclusive
	}
	return billing.TaxBehaviorExclusive
}

type taxReverseLoadResult struct {
	inv        gen.BillingInvoice
	invLines   []gen.BillingInvoiceLine
	cn         *gen.BillingCreditNote
	cnLines    []gen.BillingCreditNoteLine
	pmt        *gen.BillingPayment
	prodInfo   map[uuid.UUID]taxProductMeta
	voidInv    bool
	readonly   bool
	missing    bool
	waitCommit bool
	alreadySet bool
}

func (w *TaxReverseWorker) loadReverseTarget(ctx context.Context, mid billing.MerchantID, args jobargs.TaxReverseArgs) (taxReverseLoadResult, error) {
	res := taxReverseLoadResult{prodInfo: map[uuid.UUID]taxProductMeta{}}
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
		loadInvoiceLinesAndProducts := func() error {
			ilines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: mid.UUID(), InvoiceIds: []uuid.UUID{res.inv.ID}})
			if err != nil {
				return err
			}
			res.invLines = ilines
			for _, il := range ilines {
				if il.ProductID == nil {
					continue
				}
				if _, seen := res.prodInfo[*il.ProductID]; seen {
					continue
				}
				if prod, perr := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: mid.UUID(), ID: *il.ProductID}); perr == nil {
					meta := taxProductMeta{key: prod.Key}
					if prod.TaxCode != nil {
						meta.taxCode = *prod.TaxCode
					}
					res.prodInfo[*il.ProductID] = meta
				} else if !errors.Is(perr, pgx.ErrNoRows) {
					return perr
				}
			}
			return nil
		}
		if args.InvoiceVoid {
			if res.inv.Status != string(billing.InvoiceVoid) || res.inv.ExternalTaxVoidReversalID != nil {
				res.alreadySet = true
				return nil
			}
			res.voidInv = true
			return loadInvoiceLinesAndProducts()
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
			cnLines, err := q.ListCreditNoteLines(ctx, gen.ListCreditNoteLinesParams{MerchantID: mid.UUID(), CreditNoteIds: []uuid.UUID{c.ID}})
			if err != nil {
				return err
			}
			res.cnLines = cnLines
			return loadInvoiceLinesAndProducts()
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
		return loadInvoiceLinesAndProducts()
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

	valuation := tax.ParseStoredValuation(inv.TaxValuation)
	formatter := newTaxMoneyFormatter(inv.Currency, valuation)
	origDate := inv.CreatedAt.UTC()
	if inv.FinalizedAt != nil {
		origDate = inv.FinalizedAt.UTC()
	}
	req := billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             billing.InvoiceID(inv.ID),
		CustomerID:            billing.CustomerID(inv.CustomerID),
		Behavior:              invoiceTaxBehavior(inv),
		ExternalTransactionID: *inv.ExternalTaxTransactionID,
		Currency:              catalog.Currency(formatter.reportCurrency),
		SettlementCurrency:    catalog.Currency(inv.Currency),
		Valuation:             valuation,
		OriginalInvoiceDate:   origDate,
		OriginalTotal:         formatter.amount(inv.Total),
		OriginalTaxAmount:     formatter.amount(inv.TaxAmount + inv.TaxInclusiveAmount),
		Address:               tax.ParseStoredAddress(inv.TaxAddress),
		CustomerTaxID:         tax.ParseStoredTaxID(inv.CustomerTaxID),
		TaxExempt:             billing.TaxExempt(inv.TaxExempt),
		ReversedAt:            now,
	}
	if inv.Number != nil {
		req.InvoiceNumber = *inv.Number
	}
	if inv.TaxProviderKey != nil {
		req.ProviderKey = *inv.TaxProviderKey
	}

	invLineByID := make(map[uuid.UUID]gen.BillingInvoiceLine, len(loaded.invLines))
	for _, il := range loaded.invLines {
		invLineByID[il.ID] = il
	}

	if voidInv {
		req.IsVoid = true
		req.IsFull = true
		if inv.Number != nil {
			req.Reference = fmt.Sprintf("void:%d", *inv.Number)
		} else {
			req.Reference = "void:" + inv.ID.String()
		}
		req.Reason = "invoice_void"
		// Include shipping on void reversals so Subtotal + TaxAmount == Amount
		// holds when the voided invoice carried a shipping charge.
		voidSub := formatter.native(max(inv.Subtotal-inv.DiscountAmount, 0)) + formatter.native(inv.ShippingAmount)
		voidTax := formatter.native(inv.TaxAmount)
		voidIncl := formatter.native(inv.TaxInclusiveAmount)
		voidTotal := formatter.native(inv.Total)
		if valuation != nil && formatter.err == nil {
			voidTotal = max(voidSub+voidTax, 0)
		}
		req.Subtotal = formatter.formatNative(voidSub)
		req.Amount = formatter.formatNative(voidTotal)
		req.TaxAmount = formatter.formatNative(voidTax)
		req.TaxInclusiveAmount = formatter.formatNative(voidIncl)
		if inv.VoidedAt != nil {
			req.ReversedAt = inv.VoidedAt.UTC()
		}
		req.Lines = make([]billing.TaxReversalLine, 0, len(loaded.invLines)+1)
		for _, il := range loaded.invLines {
			qty := 1
			if il.Quantity != nil && *il.Quantity > 0 {
				qty = int(*il.Quantity)
			}
			ilID := billing.InvoiceLineID(il.ID)
			rl := billing.TaxReversalLine{
				Position:           int(il.Position),
				InvoiceLineID:      &ilID,
				Description:        il.Description,
				Quantity:           qty,
				Subtotal:           formatter.amount(max(il.Amount-il.DiscountAmount, 0)),
				TaxAmount:          formatter.amount(il.TaxAmount),
				TaxInclusiveAmount: formatter.amount(il.TaxInclusiveAmount),
			}
			if il.ProductID != nil {
				pid := billing.ProductID(*il.ProductID)
				rl.ProductID = &pid
				if meta, ok := loaded.prodInfo[*il.ProductID]; ok {
					rl.ProductKey = meta.key
					rl.TaxCode = meta.taxCode
				}
			}
			req.Lines = append(req.Lines, rl)
		}
		if inv.ShippingAmount > 0 {
			req.Lines = append(req.Lines, billing.TaxReversalLine{
				Position:           len(req.Lines),
				Description:        "Shipping",
				Quantity:           1,
				Subtotal:           formatter.amount(inv.ShippingAmount),
				TaxAmount:          "0",
				TaxInclusiveAmount: "0",
			})
		}
	} else if cn != nil {
		id := billing.CreditNoteID(cn.ID)
		req.CreditNoteID = &id
		req.Reference = cn.Number
		req.Reason = cn.Reason
		req.IsFull = cn.Total >= inv.Total && (cn.TaxAmount+cn.TaxInclusiveAmount) >= (inv.TaxAmount+inv.TaxInclusiveAmount)
		req.Subtotal = formatter.amount(cn.Subtotal)
		req.Amount = formatter.amount(cn.Total)
		req.TaxAmount = formatter.amount(cn.TaxAmount)
		req.TaxInclusiveAmount = formatter.amount(cn.TaxInclusiveAmount)
		req.ReversedAt = cn.IssuedAt.UTC()
		req.Lines = buildCreditNoteReversalLines(loaded.cnLines, invLineByID, loaded.prodInfo, formatter)
	} else if pmt != nil {
		id := billing.PaymentID(pmt.ID)
		req.PaymentID = &id
		req.Reference = id.String()
		if pmt.RefundReason != nil {
			req.Reason = *pmt.RefundReason
		}
		gross := max(-pmt.Amount, 0)
		var taxAmt int64
		if pmt.TaxReversedAmount != nil {
			taxAmt = *pmt.TaxReversedAmount
		}
		req.IsFull = gross >= inv.Total
		req.Amount = formatter.amount(gross)
		if inv.TaxInclusiveAmount > 0 && inv.TaxAmount == 0 {
			req.Subtotal = formatter.amount(gross)
			req.TaxAmount = formatter.amount(0)
			req.TaxInclusiveAmount = formatter.amount(taxAmt)
		} else {
			req.Subtotal = formatter.amount(max(gross-taxAmt, 0))
			req.TaxAmount = formatter.amount(taxAmt)
			req.TaxInclusiveAmount = formatter.amount(0)
		}
		req.ReversedAt = pmt.OccurredAt.UTC()
	}
	if formatter.err != nil {
		return river.JobCancel(fmt.Errorf("tax reverse: format money: %w", formatter.err))
	}

	callCtx, cancel := context.WithTimeout(ctx, taxExternalJobTimeout)
	defer cancel()
	res, err := w.Calculator.Reverse(callCtx, req)
	if err != nil {
		var createdAt time.Time
		if job.JobRow != nil {
			createdAt = job.CreatedAt
		}
		return resolveTaxExternalJobError(ctx, "reverse", now, createdAt, err, func(ctx context.Context) error {
			if incErr := raiseTaxReversalRefusedIncident(ctx, w.DB, mid, job.Args, err); incErr != nil {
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

func raiseTaxCommitRefusedIncident(
	ctx context.Context,
	database *db.DB,
	mid billing.MerchantID,
	args jobargs.TaxCommitArgs,
	cause error,
) error {
	if database == nil {
		return nil
	}
	payload := map[string]any{
		"invoice_id": args.InvoiceID.String(),
		"reason":     cause.Error(),
	}
	var te *taxhttp.Error
	if errors.As(cause, &te) {
		payload["provider"] = te.Provider
		payload["status_code"] = te.StatusCode
		payload["code"] = te.Code
	}
	evidence, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	action := fmt.Sprintf("External tax commit for invoice %s was permanently refused by the tax provider. Inspect the invoice and provider configuration, then record the transaction in the external tax engine manually if needed.", args.InvoiceID)
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		_, err := incidents.Raise(ctx, q, incidents.Incident{
			Merchant: mid.UUID(),
			Type:     incidents.OperationUnsettled,
			Subject:  taxCommitRefusedSubject,
			Severity: incidents.High,
			Action:   action,
			Evidence: evidence,
		}, incidents.Item{Key: "invoice:" + args.InvoiceID.String(), Body: evidence})
		return err
	})
}

func raiseTaxReversalRefusedIncident(
	ctx context.Context,
	database *db.DB,
	mid billing.MerchantID,
	args jobargs.TaxReverseArgs,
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
	payload := map[string]any{
		"invoice_id":     args.InvoiceID.String(),
		"target_kind":    targetKind,
		"credit_note_id": args.CreditNoteID,
		"payment_id":     args.PaymentID,
		"invoice_void":   args.InvoiceVoid,
		"reason":         cause.Error(),
	}
	var te *taxhttp.Error
	if errors.As(cause, &te) {
		payload["provider"] = te.Provider
		payload["status_code"] = te.StatusCode
		payload["code"] = te.Code
	}
	evidence, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	action := fmt.Sprintf("External tax reversal for invoice %s (%s) was permanently refused by the tax provider. Inspect the transaction in the external tax engine and reverse manually if needed.", args.InvoiceID, targetKind)
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		_, err := incidents.Raise(ctx, q, incidents.Incident{
			Merchant: mid.UUID(),
			Type:     incidents.OperationUnsettled,
			Subject:  taxReversalRefusedSubject,
			Severity: incidents.High,
			Action:   action,
			Evidence: evidence,
		}, incidents.Item{Key: itemKey, Body: evidence})
		return err
	})
}

func buildCreditNoteReversalLines(
	cnLines []gen.BillingCreditNoteLine,
	invLineByID map[uuid.UUID]gen.BillingInvoiceLine,
	prodInfo map[uuid.UUID]taxProductMeta,
	formatter *taxMoneyFormatter,
) []billing.TaxReversalLine {
	out := make([]billing.TaxReversalLine, 0, len(cnLines))
	for _, cl := range cnLines {
		qty := 1
		if cl.Quantity != nil && *cl.Quantity > 0 {
			qty = int(*cl.Quantity)
		}
		rl := billing.TaxReversalLine{
			Position:           int(cl.Position),
			Description:        cl.Description,
			Quantity:           qty,
			Subtotal:           formatter.amount(cl.Amount),
			TaxAmount:          formatter.amount(cl.TaxAmount),
			TaxInclusiveAmount: formatter.amount(cl.TaxInclusiveAmount),
		}
		if cl.InvoiceLineID != nil {
			ilID := billing.InvoiceLineID(*cl.InvoiceLineID)
			rl.InvoiceLineID = &ilID
			if il, ok := invLineByID[*cl.InvoiceLineID]; ok {
				rl.Position = int(il.Position)
				if il.ProductID != nil {
					pid := billing.ProductID(*il.ProductID)
					rl.ProductID = &pid
					if meta, ok := prodInfo[*il.ProductID]; ok {
						rl.ProductKey = meta.key
						rl.TaxCode = meta.taxCode
					}
				}
			}
		}
		out = append(out, rl)
	}
	return out
}
