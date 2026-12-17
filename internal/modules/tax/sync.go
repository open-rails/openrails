package tax

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/shared/exthttp"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	// ExternalJobTimeout caps asynchronous TaxCalculator.Commit and Reverse calls.
	ExternalJobTimeout = 30 * time.Second

	ReversalAbandonedSubject = "tax_reversal_uncommitted"
	CommitRefusedSubject     = "tax_commit_refused"
	ReversalRefusedSubject   = "tax_reversal_refused"
)

// ProductMeta holds product key and tax code metadata needed to build external
// tax commit and reversal lines.
type ProductMeta struct {
	Key     string
	TaxCode string
}

// MoneyFormatter converts native billing amounts into wire decimals for an
// external tax provider, applying stored non-fiat valuations when present.
type MoneyFormatter struct {
	sourceCurrency string
	reportCurrency string
	valuation      *billing.TaxValuation
	wire           moneyutil.Wire
	err            error
}

// NewMoneyFormatter constructs a MoneyFormatter for sourceCurrency with an
// optional non-fiat valuation.
func NewMoneyFormatter(sourceCurrency string, val *billing.TaxValuation) *MoneyFormatter {
	report := sourceCurrency
	if val != nil && strings.TrimSpace(string(val.TargetCurrency)) != "" {
		report = string(val.TargetCurrency)
	}
	return &MoneyFormatter{
		sourceCurrency: sourceCurrency,
		reportCurrency: report,
		valuation:      val,
	}
}

// ReportCurrency returns the currency reported to the external tax calculator.
func (f *MoneyFormatter) ReportCurrency() string { return f.reportCurrency }

// Err returns the first conversion or formatting error encountered.
func (f *MoneyFormatter) Err() error { return f.err }

// Native converts amt to the report currency's native units when a valuation is active.
func (f *MoneyFormatter) Native(amt int64) int64 {
	if f.err != nil {
		return 0
	}
	if f.valuation != nil {
		converted, err := ConvertNativeToUSD(amt, f.sourceCurrency, f.valuation)
		if err != nil {
			f.err = err
			return 0
		}
		return converted
	}
	return amt
}

// FormatNative formats an already-converted native amount into a wire decimal.
func (f *MoneyFormatter) FormatNative(amt int64) catalog.Decimal {
	if f.err != nil {
		return "0"
	}
	d := f.wire.Amount(amt, f.reportCurrency)
	if f.wire.Err != nil && f.err == nil {
		f.err = f.wire.Err
	}
	return d
}

// Amount converts and formats amt into a wire decimal.
func (f *MoneyFormatter) Amount(native int64) catalog.Decimal {
	return f.FormatNative(f.Native(native))
}

// InvoiceTaxBehavior resolves the effective tax behavior stored on an invoice.
func InvoiceTaxBehavior(inv gen.BillingInvoice) billing.TaxBehavior {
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

func readOnlyWrites(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (bool, error) {
	c, err := controls.Load(ctx, q, merchantID)
	return c.Posture().ReadOnly(), err
}

func loadProductMetaForLines(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, lines []gen.BillingInvoiceLine, dst map[uuid.UUID]ProductMeta) error {
	for _, il := range lines {
		if il.ProductID == nil {
			continue
		}
		if _, seen := dst[*il.ProductID]; seen {
			continue
		}
		prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: *il.ProductID})
		if err == nil {
			meta := ProductMeta{Key: prod.Key}
			if prod.TaxCode != nil {
				meta.TaxCode = *prod.TaxCode
			}
			dst[*il.ProductID] = meta
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	return nil
}

// CommitTarget holds the hydrated DB state needed to build a TaxCommitRequest.
type CommitTarget struct {
	Inv       gen.BillingInvoice
	InvLines  []gen.BillingInvoiceLine
	TaxLines  []gen.BillingInvoiceTaxLine
	ProdInfo  map[uuid.UUID]ProductMeta
	PriceRefs map[uuid.UUID]billing.PriceID
	CustName  string
	CustEmail string
	ReadOnly  bool
	Skip      bool
}

// LoadCommitTarget hydrates an externally-taxed invoice for Commit.
func LoadCommitTarget(ctx context.Context, d *db.DB, mid billing.MerchantID, invoiceID uuid.UUID) (CommitTarget, error) {
	res := CommitTarget{
		ProdInfo:  map[uuid.UUID]ProductMeta{},
		PriceRefs: map[uuid.UUID]billing.PriceID{},
	}
	err := d.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := d.Gen(ctx)
		ro, err := readOnlyWrites(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		if ro {
			res.ReadOnly = true
			return nil
		}
		row, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: invoiceID})
		if errors.Is(err, pgx.ErrNoRows) {
			res.Skip = true
			return nil
		}
		if err != nil {
			return err
		}
		res.Inv = row
		if res.Inv.TaxProvider != string(billing.TaxProviderExternal) || res.Inv.ExternalTaxTransactionID != nil || res.Inv.Number == nil ||
			res.Inv.Status == string(billing.InvoiceVoid) || res.Inv.Status == string(billing.InvoiceDraft) {
			res.Skip = true
			return nil
		}
		taxLines, err := q.ListInvoiceTaxLines(ctx, gen.ListInvoiceTaxLinesParams{MerchantID: mid.UUID(), InvoiceIds: []uuid.UUID{res.Inv.ID}})
		if err != nil {
			return err
		}
		res.TaxLines = taxLines
		invLines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: mid.UUID(), InvoiceIds: []uuid.UUID{res.Inv.ID}})
		if err != nil {
			return err
		}
		res.InvLines = invLines
		if err := loadProductMetaForLines(ctx, q, mid.UUID(), invLines, res.ProdInfo); err != nil {
			return err
		}
		var priceIDs []uuid.UUID
		for _, il := range invLines {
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
					res.PriceRefs[ref.ID] = pid
				}
			}
		}
		res.CustName, res.CustEmail = LoadCustomerContact(ctx, q, mid.UUID(), res.Inv.CustomerID)
		return nil
	})
	return res, err
}

// BuildCommitRequest builds the wire TaxCommitRequest from a hydrated CommitTarget.
func BuildCommitRequest(mid billing.MerchantID, t CommitTarget, shippingTaxCode string, now time.Time) (billing.TaxCommitRequest, error) {
	inv := t.Inv
	valuation := ParseStoredValuation(inv.TaxValuation)
	formatter := NewMoneyFormatter(inv.Currency, valuation)

	wireLines := make([]billing.TaxLine, 0, len(t.TaxLines))
	for _, r := range t.TaxLines {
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
			TaxableAmount:    formatter.Amount(r.TaxableAmount),
			TaxAmount:        formatter.Amount(r.TaxAmount),
			TaxabilityReason: billing.TaxabilityReason(r.TaxabilityReason),
			ProviderRef:      r.ProviderRef,
		})
	}
	commitLines := make([]billing.TaxCommitLine, 0, len(t.InvLines))
	for _, il := range t.InvLines {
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
			Subtotal:           formatter.Amount(il.Amount),
			DiscountAmount:     formatter.Amount(il.DiscountAmount),
			TaxableAmount:      formatter.Amount(taxable),
			TaxAmount:          formatter.Amount(il.TaxAmount),
			TaxInclusiveAmount: formatter.Amount(il.TaxInclusiveAmount),
		}
		if il.ProductID != nil {
			pid := billing.ProductID(*il.ProductID)
			cl.ProductID = &pid
			if meta, ok := t.ProdInfo[*il.ProductID]; ok {
				cl.ProductKey = meta.Key
				cl.TaxCode = meta.TaxCode
			}
		}
		if il.PriceID != nil {
			if ref, ok := t.PriceRefs[*il.PriceID]; ok {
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
	subAmt := formatter.Native(inv.Subtotal)
	discAmt := formatter.Native(inv.DiscountAmount)
	shipAmt := formatter.Native(inv.ShippingAmount)
	taxAmt := formatter.Native(inv.TaxAmount)
	inclAmt := formatter.Native(inv.TaxInclusiveAmount)
	totalAmt := formatter.Native(inv.Total)
	// When converting non-fiat settlement units (e.g. SOL) to USD, keep the
	// committed header total arithmetically consistent with its converted
	// components so independent half-even rounding never introduces $0.01 drift.
	if valuation != nil && formatter.Err() == nil {
		totalAmt = max(subAmt-discAmt+shipAmt+taxAmt, 0)
	}
	req := billing.TaxCommitRequest{
		MerchantID:         mid,
		InvoiceID:          billing.InvoiceID(inv.ID),
		InvoiceNumber:      *inv.Number,
		CustomerID:         billing.CustomerID(inv.CustomerID),
		CustomerName:       t.CustName,
		CustomerEmail:      t.CustEmail,
		Behavior:           InvoiceTaxBehavior(inv),
		Currency:           catalog.Currency(formatter.ReportCurrency()),
		SettlementCurrency: catalog.Currency(inv.Currency),
		Valuation:          valuation,
		Subtotal:           formatter.FormatNative(subAmt),
		DiscountAmount:     formatter.FormatNative(discAmt),
		TaxAmount:          formatter.FormatNative(taxAmt),
		TaxInclusiveAmount: formatter.FormatNative(inclAmt),
		Total:              formatter.FormatNative(totalAmt),
		Address:            ParseStoredAddress(inv.TaxAddress),
		CustomerTaxID:      ParseStoredTaxID(inv.CustomerTaxID),
		TaxExempt:          billing.TaxExempt(inv.TaxExempt),
		Lines:              commitLines,
		TaxLines:           wireLines,
		CommittedAt:        committedAt,
	}
	if inv.TaxProviderKey != nil {
		req.ProviderKey = *inv.TaxProviderKey
	}
	if inv.ShippingAmount > 0 {
		req.ShippingAmount = formatter.FormatNative(shipAmt)
		req.ShippingTaxCode = strings.TrimSpace(shippingTaxCode)
	}
	if inv.TaxCalculationID != nil {
		req.CalculationID = *inv.TaxCalculationID
	}
	if formatter.Err() != nil {
		return billing.TaxCommitRequest{}, formatter.Err()
	}
	return req, nil
}

// RecordCommitResult persists external_tax_transaction_id and enqueues a void
// reversal if the invoice was voided while TaxCalculator.Commit was in flight.
func RecordCommitResult(ctx context.Context, d *db.DB, mid billing.MerchantID, invoiceID uuid.UUID, txnID string, now time.Time) error {
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		locked, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid.UUID(), ID: invoiceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := q.SetInvoiceExternalTaxTransactionID(ctx, gen.SetInvoiceExternalTaxTransactionIDParams{
			MerchantID:               mid.UUID(),
			ID:                       invoiceID,
			ExternalTaxTransactionID: txnID,
			Now:                      now,
		}); err != nil {
			return err
		}
		if locked.Status == string(billing.InvoiceVoid) && locked.ExternalTaxVoidReversalID == nil {
			return jobargs.QueueTaxReverse(ctx, q, jobargs.TaxReverseArgs{
				MerchantID:  mid.UUID(),
				InvoiceID:   invoiceID,
				InvoiceVoid: true,
			})
		}
		return nil
	})
}

// ReverseLoadResult holds the hydrated DB state needed to execute an external
// tax reversal for a voided invoice, credit note, or settled refund payment.
type ReverseLoadResult struct {
	Inv        gen.BillingInvoice
	InvLines   []gen.BillingInvoiceLine
	CN         *gen.BillingCreditNote
	CNLines    []gen.BillingCreditNoteLine
	Pmt        *gen.BillingPayment
	ProdInfo   map[uuid.UUID]ProductMeta
	VoidInv    bool
	ReadOnly   bool
	Missing    bool
	WaitCommit bool
	AlreadySet bool
}

// LoadReverseTarget hydrates the invoice and reversal target for TaxReverse.
func LoadReverseTarget(ctx context.Context, d *db.DB, mid billing.MerchantID, args jobargs.TaxReverseArgs) (ReverseLoadResult, error) {
	res := ReverseLoadResult{ProdInfo: map[uuid.UUID]ProductMeta{}}
	err := d.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := d.Gen(ctx)
		ro, err := readOnlyWrites(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		if ro {
			res.ReadOnly = true
			return nil
		}
		row, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: args.InvoiceID})
		if errors.Is(err, pgx.ErrNoRows) {
			res.Missing = true
			return nil
		}
		if err != nil {
			return err
		}
		res.Inv = row
		if res.Inv.TaxProvider != string(billing.TaxProviderExternal) {
			res.AlreadySet = true
			return nil
		}
		if res.Inv.ExternalTaxTransactionID == nil {
			if args.InvoiceVoid && res.Inv.Status == string(billing.InvoiceVoid) {
				res.AlreadySet = true
				return nil
			}
			res.WaitCommit = true
			return nil
		}
		loadLines := func() error {
			ilines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: mid.UUID(), InvoiceIds: []uuid.UUID{res.Inv.ID}})
			if err != nil {
				return err
			}
			res.InvLines = ilines
			return loadProductMetaForLines(ctx, q, mid.UUID(), ilines, res.ProdInfo)
		}
		if args.InvoiceVoid {
			if res.Inv.Status != string(billing.InvoiceVoid) || res.Inv.ExternalTaxVoidReversalID != nil {
				res.AlreadySet = true
				return nil
			}
			res.VoidInv = true
			return loadLines()
		}
		if args.CreditNoteID != nil {
			c, err := q.GetCreditNote(ctx, gen.GetCreditNoteParams{MerchantID: mid.UUID(), ID: *args.CreditNoteID})
			if errors.Is(err, pgx.ErrNoRows) {
				res.Missing = true
				return nil
			}
			if err != nil {
				return err
			}
			if c.ExternalTaxReversalID != nil {
				res.AlreadySet = true
				return nil
			}
			res.CN = &c
			cnLines, err := q.ListCreditNoteLines(ctx, gen.ListCreditNoteLinesParams{MerchantID: mid.UUID(), CreditNoteIds: []uuid.UUID{c.ID}})
			if err != nil {
				return err
			}
			res.CNLines = cnLines
			return loadLines()
		}
		p, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: *args.PaymentID})
		if errors.Is(err, pgx.ErrNoRows) {
			res.Missing = true
			return nil
		}
		if err != nil {
			return err
		}
		if p.ExternalTaxReversalID != nil || p.Status == nil || *p.Status != string(billing.PaymentSucceeded) {
			res.AlreadySet = true
			return nil
		}
		res.Pmt = &p
		return loadLines()
	})
	return res, err
}

// BuildReverseRequest constructs the wire TaxReversalRequest from loaded state.
func BuildReverseRequest(mid billing.MerchantID, loaded ReverseLoadResult, now time.Time) (billing.TaxReversalRequest, error) {
	inv := loaded.Inv
	valuation := ParseStoredValuation(inv.TaxValuation)
	formatter := NewMoneyFormatter(inv.Currency, valuation)
	origDate := inv.CreatedAt.UTC()
	if inv.FinalizedAt != nil {
		origDate = inv.FinalizedAt.UTC()
	}
	req := billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             billing.InvoiceID(inv.ID),
		CustomerID:            billing.CustomerID(inv.CustomerID),
		Behavior:              InvoiceTaxBehavior(inv),
		ExternalTransactionID: *inv.ExternalTaxTransactionID,
		Currency:              catalog.Currency(formatter.ReportCurrency()),
		SettlementCurrency:    catalog.Currency(inv.Currency),
		Valuation:             valuation,
		OriginalInvoiceDate:   origDate,
		OriginalTotal:         formatter.Amount(inv.Total),
		OriginalTaxAmount:     formatter.Amount(inv.TaxAmount + inv.TaxInclusiveAmount),
		Address:               ParseStoredAddress(inv.TaxAddress),
		CustomerTaxID:         ParseStoredTaxID(inv.CustomerTaxID),
		TaxExempt:             billing.TaxExempt(inv.TaxExempt),
		ReversedAt:            now,
	}
	if inv.Number != nil {
		req.InvoiceNumber = *inv.Number
	}
	if inv.TaxProviderKey != nil {
		req.ProviderKey = *inv.TaxProviderKey
	}

	invLineByID := make(map[uuid.UUID]gen.BillingInvoiceLine, len(loaded.InvLines))
	for _, il := range loaded.InvLines {
		invLineByID[il.ID] = il
	}

	switch {
	case loaded.VoidInv:
		populateVoidReversal(&req, loaded, valuation, formatter)
	case loaded.CN != nil:
		populateCreditNoteReversal(&req, loaded, invLineByID, formatter)
	case loaded.Pmt != nil:
		populatePaymentRefundReversal(&req, loaded, formatter)
	}
	if formatter.Err() != nil {
		return billing.TaxReversalRequest{}, formatter.Err()
	}
	return req, nil
}

func populateVoidReversal(req *billing.TaxReversalRequest, loaded ReverseLoadResult, valuation *billing.TaxValuation, formatter *MoneyFormatter) {
	inv := loaded.Inv
	req.IsVoid = true
	req.IsFull = true
	if inv.Number != nil {
		req.Reference = fmt.Sprintf("void:%d", *inv.Number)
	} else {
		req.Reference = "void:" + inv.ID.String()
	}
	req.Reason = "invoice_void"
	voidSub := formatter.Native(max(inv.Subtotal-inv.DiscountAmount, 0)) + formatter.Native(inv.ShippingAmount)
	voidTax := formatter.Native(inv.TaxAmount)
	voidIncl := formatter.Native(inv.TaxInclusiveAmount)
	voidTotal := formatter.Native(inv.Total)
	if valuation != nil && formatter.Err() == nil {
		voidTotal = max(voidSub+voidTax, 0)
	}
	req.Subtotal = formatter.FormatNative(voidSub)
	req.Amount = formatter.FormatNative(voidTotal)
	req.TaxAmount = formatter.FormatNative(voidTax)
	req.TaxInclusiveAmount = formatter.FormatNative(voidIncl)
	if inv.VoidedAt != nil {
		req.ReversedAt = inv.VoidedAt.UTC()
	}
	req.Lines = make([]billing.TaxReversalLine, 0, len(loaded.InvLines)+1)
	for _, il := range loaded.InvLines {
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
			Subtotal:           formatter.Amount(max(il.Amount-il.DiscountAmount, 0)),
			TaxAmount:          formatter.Amount(il.TaxAmount),
			TaxInclusiveAmount: formatter.Amount(il.TaxInclusiveAmount),
		}
		if il.ProductID != nil {
			pid := billing.ProductID(*il.ProductID)
			rl.ProductID = &pid
			if meta, ok := loaded.ProdInfo[*il.ProductID]; ok {
				rl.ProductKey = meta.Key
				rl.TaxCode = meta.TaxCode
			}
		}
		req.Lines = append(req.Lines, rl)
	}
	if inv.ShippingAmount > 0 {
		req.Lines = append(req.Lines, billing.TaxReversalLine{
			Position:           len(req.Lines),
			Description:        "Shipping",
			Quantity:           1,
			Subtotal:           formatter.Amount(inv.ShippingAmount),
			TaxAmount:          "0",
			TaxInclusiveAmount: "0",
		})
	}
}

func populateCreditNoteReversal(
	req *billing.TaxReversalRequest,
	loaded ReverseLoadResult,
	invLineByID map[uuid.UUID]gen.BillingInvoiceLine,
	formatter *MoneyFormatter,
) {
	cn, inv := loaded.CN, loaded.Inv
	id := billing.CreditNoteID(cn.ID)
	req.CreditNoteID = &id
	req.Reference = cn.Number
	req.Reason = cn.Reason
	req.IsFull = cn.Total >= inv.Total && (cn.TaxAmount+cn.TaxInclusiveAmount) >= (inv.TaxAmount+inv.TaxInclusiveAmount)
	req.Subtotal = formatter.Amount(cn.Subtotal)
	req.Amount = formatter.Amount(cn.Total)
	req.TaxAmount = formatter.Amount(cn.TaxAmount)
	req.TaxInclusiveAmount = formatter.Amount(cn.TaxInclusiveAmount)
	req.ReversedAt = cn.IssuedAt.UTC()
	req.Lines = BuildCreditNoteReversalLines(loaded.CNLines, invLineByID, loaded.ProdInfo, formatter)
}

func populatePaymentRefundReversal(req *billing.TaxReversalRequest, loaded ReverseLoadResult, formatter *MoneyFormatter) {
	pmt, inv := loaded.Pmt, loaded.Inv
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
	req.Amount = formatter.Amount(gross)
	if inv.TaxInclusiveAmount > 0 && inv.TaxAmount == 0 {
		req.Subtotal = formatter.Amount(gross)
		req.TaxAmount = formatter.Amount(0)
		req.TaxInclusiveAmount = formatter.Amount(taxAmt)
	} else {
		req.Subtotal = formatter.Amount(max(gross-taxAmt, 0))
		req.TaxAmount = formatter.Amount(taxAmt)
		req.TaxInclusiveAmount = formatter.Amount(0)
	}
	req.ReversedAt = pmt.OccurredAt.UTC()
}

// BuildCreditNoteReversalLines translates credit-note lines into external tax
// reversal lines, preserving original invoice line positions and product codes.
func BuildCreditNoteReversalLines(
	cnLines []gen.BillingCreditNoteLine,
	invLineByID map[uuid.UUID]gen.BillingInvoiceLine,
	prodInfo map[uuid.UUID]ProductMeta,
	formatter *MoneyFormatter,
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
			Subtotal:           formatter.Amount(cl.Amount),
			TaxAmount:          formatter.Amount(cl.TaxAmount),
			TaxInclusiveAmount: formatter.Amount(cl.TaxInclusiveAmount),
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
						rl.ProductKey = meta.Key
						rl.TaxCode = meta.TaxCode
					}
				}
			}
		}
		out = append(out, rl)
	}
	return out
}

// RecordReverseResult persists the external tax reversal ID on the invoice,
// credit note, or payment row.
func RecordReverseResult(ctx context.Context, d *db.DB, mid billing.MerchantID, loaded ReverseLoadResult, revID string, now time.Time) error {
	return d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if loaded.VoidInv {
			_, err := q.SetInvoiceExternalTaxVoidReversalID(ctx, gen.SetInvoiceExternalTaxVoidReversalIDParams{
				MerchantID:                mid.UUID(),
				ID:                        loaded.Inv.ID,
				ExternalTaxVoidReversalID: revID,
				Now:                       now,
			})
			return err
		}
		if loaded.CN != nil {
			_, err := q.SetCreditNoteExternalTaxReversalID(ctx, gen.SetCreditNoteExternalTaxReversalIDParams{
				MerchantID:            mid.UUID(),
				ID:                    loaded.CN.ID,
				ExternalTaxReversalID: revID,
			})
			return err
		}
		_, err := q.SetPaymentExternalTaxReversalID(ctx, gen.SetPaymentExternalTaxReversalIDParams{
			MerchantID:            mid.UUID(),
			ID:                    loaded.Pmt.ID,
			ExternalTaxReversalID: revID,
		})
		return err
	})
}

func reverseIncidentTarget(args jobargs.TaxReverseArgs) (itemKey, targetKind string) {
	itemKey = "invoice:" + args.InvoiceID.String()
	targetKind = "invoice_void"
	if args.CreditNoteID != nil {
		return "credit_note:" + args.CreditNoteID.String(), "credit_note"
	}
	if args.PaymentID != nil {
		return "payment:" + args.PaymentID.String(), "payment_refund"
	}
	return itemKey, targetKind
}

func attachExtHTTPError(payload map[string]any, cause error) {
	var te *exthttp.Error
	if errors.As(cause, &te) {
		payload["provider"] = te.Provider
		payload["status_code"] = te.StatusCode
		payload["code"] = te.Code
	}
}

func raiseTaxIncident(ctx context.Context, database *db.DB, mid billing.MerchantID, subject, itemKey, action string, payload map[string]any) error {
	if database == nil {
		return nil
	}
	evidence, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		_, err := incidents.Raise(ctx, q, incidents.Incident{
			Merchant: mid.UUID(),
			Type:     incidents.OperationUnsettled,
			Subject:  subject,
			Severity: incidents.High,
			Action:   action,
			Evidence: evidence,
		}, incidents.Item{Key: itemKey, Body: evidence})
		return err
	})
}

// RaiseReversalAbandonedIncident records a High-severity incident when a tax
// reversal cannot run because the invoice's tax commit never recorded an ID.
func RaiseReversalAbandonedIncident(
	ctx context.Context,
	database *db.DB,
	mid billing.MerchantID,
	args jobargs.TaxReverseArgs,
	waitSnoozes int,
	waitSince time.Time,
	commitChecked, commitOutstanding bool,
	cause error,
) error {
	itemKey, targetKind := reverseIncidentTarget(args)
	action := fmt.Sprintf("External tax reversal for invoice %s (%s) could not run because the invoice's external tax commit never recorded an external_tax_transaction_id. Verify the invoice in the external tax engine and record or reverse manually.", args.InvoiceID, targetKind)
	return raiseTaxIncident(ctx, database, mid, ReversalAbandonedSubject, itemKey, action, map[string]any{
		"invoice_id":         args.InvoiceID.String(),
		"target_kind":        targetKind,
		"credit_note_id":     args.CreditNoteID,
		"payment_id":         args.PaymentID,
		"invoice_void":       args.InvoiceVoid,
		"wait_snoozes":       waitSnoozes,
		"wait_since":         waitSince,
		"commit_checked":     commitChecked,
		"commit_outstanding": commitOutstanding,
		"reason":             cause.Error(),
	})
}

// RaiseCommitRefusedIncident records a High-severity incident when an external
// tax calculator permanently refuses an invoice commit.
func RaiseCommitRefusedIncident(ctx context.Context, database *db.DB, mid billing.MerchantID, args jobargs.TaxCommitArgs, cause error) error {
	payload := map[string]any{
		"invoice_id": args.InvoiceID.String(),
		"reason":     cause.Error(),
	}
	attachExtHTTPError(payload, cause)
	action := fmt.Sprintf("External tax commit for invoice %s was permanently refused by the tax provider. Inspect the invoice and provider configuration, then record the transaction in the external tax engine manually if needed.", args.InvoiceID)
	return raiseTaxIncident(ctx, database, mid, CommitRefusedSubject, "invoice:"+args.InvoiceID.String(), action, payload)
}

// RaiseReversalRefusedIncident records a High-severity incident when an
// external tax calculator permanently refuses a reversal.
func RaiseReversalRefusedIncident(ctx context.Context, database *db.DB, mid billing.MerchantID, args jobargs.TaxReverseArgs, cause error) error {
	itemKey, targetKind := reverseIncidentTarget(args)
	payload := map[string]any{
		"invoice_id":     args.InvoiceID.String(),
		"target_kind":    targetKind,
		"credit_note_id": args.CreditNoteID,
		"payment_id":     args.PaymentID,
		"invoice_void":   args.InvoiceVoid,
		"reason":         cause.Error(),
	}
	attachExtHTTPError(payload, cause)
	action := fmt.Sprintf("External tax reversal for invoice %s (%s) was permanently refused by the tax provider. Inspect the transaction in the external tax engine and reverse manually if needed.", args.InvoiceID, targetKind)
	return raiseTaxIncident(ctx, database, mid, ReversalRefusedSubject, itemKey, action, payload)
}
