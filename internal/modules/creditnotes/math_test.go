package creditnotes

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func decPtr(s string) *catalog.Decimal {
	d := catalog.Decimal(s)
	return &d
}

func intPtr(v int) *int { return &v }

func TestFormatNumber(t *testing.T) {
	require.Equal(t, "CN-000001", FormatNumber(1))
	require.Equal(t, "CN-000042", FormatNumber(42))
	require.Equal(t, "CN-999999", FormatNumber(999999))
	require.Equal(t, "CN-1000000", FormatNumber(1000000))
}

func TestCompute_DiscountsAndLineCeilings(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	invID := uuid.New()
	custID := uuid.New()
	lineID := uuid.New()
	payID := uuid.New()
	num := int64(7)
	qty := int32(2)

	baseState := InvoiceState{
		Invoice: gen.BillingInvoice{
			ID:             invID,
			CustomerID:     custID,
			Origin:         string(billing.InvoiceOriginMerchant),
			Status:         string(billing.InvoicePaid),
			PaymentStatus:  string(billing.PaymentIntentSucceeded),
			Currency:       "USD",
			Subtotal:       10_000_000, // $10.00
			DiscountAmount: 2_000_000,  // $2.00 discount
			Total:          8_000_000,  // $8.00 net
			Number:         &num,
			FinalizedAt:    &now,
		},
		Lines: []gen.BillingInvoiceLine{
			{
				ID:             lineID,
				InvoiceID:      invID,
				Description:    "Pro Plan",
				Quantity:       &qty,
				UnitAmount:     5_000_000,
				Amount:         10_000_000,
				DiscountAmount: 2_000_000, // net $8.00
			},
		},
		RefundablePayments: []gen.ListInvoiceRefundablePaymentsRow{
			{ID: payID, Amount: 8_000_000, Currency: "USD", RefundedAmount: 0},
		},
		PriorLineCredited: map[uuid.UUID]int64{},
		Now:               now,
	}

	ilID := billing.InvoiceLineID(lineID)

	// Exceeding discounted line net ($8.01 > $8.00) must fail with 409 credit_note_exceeds_invoice.
	_, err := Compute(billing.CreateCreditNoteParams{
		InvoiceID:    billing.InvoiceID(invID),
		Reason:       billing.CreditNoteReasonBillingError,
		Lines:        []billing.CreditNoteLineParams{{InvoiceLineID: &ilID, Amount: decPtr("8.01")}},
		RefundAmount: decPtr("8.01"),
	}, baseState)
	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeCreditNoteExceedsInvoice, ae.Code)

	// Exact discounted net ($8.00) split across refund ($5.00) + credit ($3.00) succeeds.
	got, err := Compute(billing.CreateCreditNoteParams{
		InvoiceID:    billing.InvoiceID(invID),
		Reason:       billing.CreditNoteReasonGoodwill,
		Lines:        []billing.CreditNoteLineParams{{InvoiceLineID: &ilID, Amount: decPtr("8.00")}},
		RefundAmount: decPtr("5.00"),
		CreditAmount: decPtr("3.00"),
	}, baseState)
	require.NoError(t, err)
	require.Equal(t, int64(8_000_000), got.Total)
	require.Equal(t, int64(5_000_000), got.RefundAmount)
	require.Equal(t, int64(3_000_000), got.CreditAmount)
	require.NotNil(t, got.TargetRefundPaymentID)
	require.Equal(t, payID, *got.TargetRefundPaymentID)

	// Draft or void invoices must fail with 409 invoice_not_finalized.
	draftState := baseState
	draftState.Invoice.Status = string(billing.InvoiceDraft)
	draftState.Invoice.Number = nil
	draftState.Invoice.FinalizedAt = nil
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:       billing.InvoiceID(invID),
		Reason:          billing.CreditNoteReasonOther,
		Lines:           []billing.CreditNoteLineParams{{Description: "Adj", Amount: decPtr("1.00")}},
		OutOfBandAmount: decPtr("1.00"),
	}, draftState)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeInvoiceNotFinalized, ae.Code)

	// NUL byte in memo rejected.
	badMemo := "bad\x00memo"
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:       billing.InvoiceID(invID),
		Reason:          billing.CreditNoteReasonOther,
		Memo:            &badMemo,
		Lines:           []billing.CreditNoteLineParams{{Description: "Adj", Amount: decPtr("1.00")}},
		OutOfBandAmount: decPtr("1.00"),
	}, baseState)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeCreditNoteInvalid, ae.Code)

	// Standalone refunds reduce remaining creditable ceiling.
	standaloneState := baseState
	standaloneState.StandaloneRefunded = 6_000_000
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:       billing.InvoiceID(invID),
		Reason:          billing.CreditNoteReasonGoodwill,
		Lines:           []billing.CreditNoteLineParams{{Description: "Adj", Amount: decPtr("2.01")}},
		OutOfBandAmount: decPtr("2.01"),
	}, standaloneState)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeCreditNoteExceedsInvoice, ae.Code)

	// Open invoice applied_to_invoice_amount invariants (B1, B2).
	openState := baseState
	openState.Invoice.Status = string(billing.InvoiceOpen)
	openState.Invoice.PaymentStatus = string(billing.PaymentIntentRequiresPaymentMethod)
	openState.Invoice.CollectionOwner = string(billing.InvoiceCollectionEngine)
	openState.InvoiceAmountDue = 8_000_000

	// Subscription invoices disallow applied_to_invoice_amount.
	subOpen := openState
	subOpen.Invoice.Origin = string(billing.InvoiceOriginSubscription)
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:              billing.InvoiceID(invID),
		Reason:                 billing.CreditNoteReasonBillingError,
		Lines:                  []billing.CreditNoteLineParams{{Description: "Adj", Amount: decPtr("1.00")}},
		AppliedToInvoiceAmount: decPtr("1.00"),
	}, subOpen)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeCreditNoteInvalid, ae.Code)

	// Non-engine collection owner disallows applied_to_invoice_amount.
	providerOpen := openState
	providerOpen.Invoice.CollectionOwner = "provider_scheduled"
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:              billing.InvoiceID(invID),
		Reason:                 billing.CreditNoteReasonBillingError,
		Lines:                  []billing.CreditNoteLineParams{{Description: "Adj", Amount: decPtr("1.00")}},
		AppliedToInvoiceAmount: decPtr("1.00"),
	}, providerOpen)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeCreditNoteInvalid, ae.Code)

	// requires_action blocks applied_to_invoice_amount with payment_in_progress.
	actionOpen := openState
	actionOpen.Invoice.PaymentStatus = string(billing.PaymentIntentRequiresAction)
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:              billing.InvoiceID(invID),
		Reason:                 billing.CreditNoteReasonBillingError,
		Lines:                  []billing.CreditNoteLineParams{{Description: "Adj", Amount: decPtr("1.00")}},
		AppliedToInvoiceAmount: decPtr("1.00"),
	}, actionOpen)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodePaymentInProgress, ae.Code)

	// Full applied_to_invoice_amount on recurring or credit_grant lines is rejected with 400 credit_note_invalid.
	hrs := int32(720)
	recurringOpen := openState
	recurringOpen.Lines = []gen.BillingInvoiceLine{{
		ID: lineID, InvoiceID: invID, Description: "Sub", UnitAmount: 8_000_000, Amount: 8_000_000, BillingIntervalHours: &hrs,
	}}
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:              billing.InvoiceID(invID),
		Reason:                 billing.CreditNoteReasonGoodwill,
		Lines:                  []billing.CreditNoteLineParams{{Description: "Full", Amount: decPtr("8.00")}},
		AppliedToInvoiceAmount: decPtr("8.00"),
	}, recurringOpen)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeCreditNoteInvalid, ae.Code)

	creditGrantOpen := openState
	creditGrantOpen.Lines = []gen.BillingInvoiceLine{{
		ID: lineID, InvoiceID: invID, Description: "Pack", UnitAmount: 8_000_000, Amount: 8_000_000, CreditGrant: []byte(`{"amount":1000,"currency":"TOK"}`),
	}}
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:              billing.InvoiceID(invID),
		Reason:                 billing.CreditNoteReasonGoodwill,
		Lines:                  []billing.CreditNoteLineParams{{Description: "Full", Amount: decPtr("8.00")}},
		AppliedToInvoiceAmount: decPtr("8.00"),
	}, creditGrantOpen)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeCreditNoteInvalid, ae.Code)

	// RefundableRemaining reflects max single-payment refundable capped by remainingCreditable (L2).
	multiPay := baseState
	multiPay.RefundablePayments = []gen.ListInvoiceRefundablePaymentsRow{
		{ID: payID, Amount: 3_000_000, Currency: "USD", RefundedAmount: 0},
		{ID: uuid.New(), Amount: 5_000_000, Currency: "USD", RefundedAmount: 1_000_000},
	}
	gotMulti, err := Compute(billing.CreateCreditNoteParams{
		InvoiceID:    billing.InvoiceID(invID),
		Reason:       billing.CreditNoteReasonGoodwill,
		Lines:        []billing.CreditNoteLineParams{{Description: "Partial", Amount: decPtr("4.00")}},
		RefundAmount: decPtr("4.00"),
	}, multiPay)
	require.NoError(t, err)
	require.Equal(t, int64(4_000_000), gotMulti.RefundableRemaining)
}

func TestRequestDigest_Deterministic(t *testing.T) {
	inv := billing.InvoiceID(uuid.New())
	memo1 := "  hello  "
	memo2 := "hello"
	a := RequestDigest(billing.CreateCreditNoteParams{
		InvoiceID:       inv,
		Reason:          billing.CreditNoteReasonBillingError,
		Memo:            &memo1,
		Lines:           []billing.CreditNoteLineParams{{Description: " Item ", Quantity: intPtr(1), UnitAmount: decPtr("5.00")}},
		OutOfBandAmount: decPtr("5.00"),
	})
	b := RequestDigest(billing.CreateCreditNoteParams{
		InvoiceID:       inv,
		Reason:          billing.CreditNoteReasonBillingError,
		Memo:            &memo2,
		Lines:           []billing.CreditNoteLineParams{{Description: "Item", Quantity: intPtr(1), UnitAmount: decPtr("5.00")}},
		OutOfBandAmount: decPtr("5.00"),
	})
	require.Len(t, a, 32)
	require.Equal(t, a, b)
}

func TestCompute_TaxReversalInvariants(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	invID := uuid.New()
	custID := uuid.New()
	lineID := uuid.New()
	payID := uuid.New()
	num := int64(42)
	ilRef := billing.InvoiceLineID(lineID)

	// B2: 3 partial inclusive CNs ($33.33 / $33.33 / $33.34 on $100 with $16.67 20% VAT)
	// sum to EXACTLY $16.67 with TaxAmount=0 and Total=$100.00.
	inclInv := gen.BillingInvoice{
		ID:                 invID,
		CustomerID:         custID,
		Number:             &num,
		Status:             string(billing.InvoicePaid),
		Origin:             string(billing.InvoiceOriginCheckout),
		CollectionOwner:    string(billing.InvoiceCollectionEngine),
		PaymentStatus:      string(billing.PaymentIntentSucceeded),
		Currency:           "USD",
		Subtotal:           100_000_000,
		TaxAmount:          0,
		TaxInclusiveAmount: 16_670_000,
		Total:              100_000_000,
		FinalizedAt:        &now,
	}
	inclLine := gen.BillingInvoiceLine{
		ID:                 lineID,
		InvoiceID:          invID,
		Description:        "EU Pro Plan",
		UnitAmount:         100_000_000,
		Amount:             100_000_000,
		TaxAmount:          0,
		TaxInclusiveAmount: 16_670_000,
	}
	parts := []string{"33.33", "33.33", "33.34"}
	var priorTotal, priorLineCred, priorInclTax int64
	for _, amtStr := range parts {
		got, err := Compute(billing.CreateCreditNoteParams{
			InvoiceID: billing.InvoiceID(invID),
			Reason:    billing.CreditNoteReasonGoodwill,
			Lines: []billing.CreditNoteLineParams{{
				Type:          billing.CreditNoteLineInvoiceLineItem,
				InvoiceLineID: &ilRef,
				Amount:        decPtr(amtStr),
			}},
			OutOfBandAmount: decPtr(amtStr),
		}, InvoiceState{
			Invoice:                          inclInv,
			Lines:                            []gen.BillingInvoiceLine{inclLine},
			PriorCNTotal:                     priorTotal,
			PriorNetCredited:                 priorTotal,
			PriorInvoiceTaxInclusiveReversed: priorInclTax,
			PriorLineCredited:                map[uuid.UUID]int64{lineID: priorLineCred},
			PriorLineTaxInclusiveCredited:    map[uuid.UUID]int64{lineID: priorInclTax},
			Now:                              now,
		})
		require.NoError(t, err)
		require.Equal(t, int64(0), got.TaxAmount)
		priorTotal += got.Total
		priorLineCred += got.Subtotal
		priorInclTax += got.TaxInclusiveAmount
	}
	require.Equal(t, int64(100_000_000), priorTotal)
	require.Equal(t, int64(16_670_000), priorInclTax, "3 partial inclusive CNs must sum to exact $16.67")

	// B2 mixed: standalone refund ($33.33, $5.56 tax) + 2 inclusive CNs ($33.33, $33.34) -> exact $16.67.
	stMixed := InvoiceState{
		Invoice:                          inclInv,
		Lines:                            []gen.BillingInvoiceLine{inclLine},
		StandaloneRefunded:               33_330_000,
		PriorNetCredited:                 33_330_000,
		PriorInvoiceTaxInclusiveReversed: 5_560_000,
		PriorLineCredited:                map[uuid.UUID]int64{},
		PriorLineTaxInclusiveCredited:    map[uuid.UUID]int64{},
		Now:                              now,
	}
	cnM1, err := Compute(billing.CreateCreditNoteParams{
		InvoiceID:       billing.InvoiceID(invID),
		Reason:          billing.CreditNoteReasonGoodwill,
		Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &ilRef, Amount: decPtr("33.33")}},
		OutOfBandAmount: decPtr("33.33"),
	}, stMixed)
	require.NoError(t, err)
	stMixed.PriorCNTotal += cnM1.Total
	stMixed.PriorNetCredited += cnM1.Subtotal
	stMixed.PriorInvoiceTaxInclusiveReversed += cnM1.TaxInclusiveAmount
	stMixed.PriorLineCredited[lineID] += cnM1.Subtotal
	stMixed.PriorLineTaxInclusiveCredited[lineID] += cnM1.TaxInclusiveAmount

	cnM2, err := Compute(billing.CreateCreditNoteParams{
		InvoiceID:       billing.InvoiceID(invID),
		Reason:          billing.CreditNoteReasonGoodwill,
		Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &ilRef, Amount: decPtr("33.34")}},
		OutOfBandAmount: decPtr("33.34"),
	}, stMixed)
	require.NoError(t, err)
	require.Equal(t, int64(16_670_000), 5_560_000+cnM1.TaxInclusiveAmount+cnM2.TaxInclusiveAmount, "mixed standalone refund + inclusive CNs must sum to exact $16.67")

	// H4.1: Positive explicit lp.TaxAmount on an inclusive-only (0 exclusive tax) invoice is rejected with 400.
	var ae *apperr.Error
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:       billing.InvoiceID(invID),
		Reason:          billing.CreditNoteReasonGoodwill,
		Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &ilRef, Amount: decPtr("10.00"), TaxAmount: decPtr("1.00")}},
		OutOfBandAmount: decPtr("11.00"),
	}, InvoiceState{
		Invoice: inclInv, Lines: []gen.BillingInvoiceLine{inclLine}, Now: now,
	})
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeCreditNoteInvalid, ae.Code)

	// H4.1: Explicit lp.TaxAmount exceeding remaining line/invoice tax is rejected with 409.
	exclInv := inclInv
	exclInv.TaxAmount = 10_000_000
	exclInv.TaxInclusiveAmount = 0
	exclInv.Total = 110_000_000
	exclLine := inclLine
	exclLine.TaxAmount = 10_000_000
	exclLine.TaxInclusiveAmount = 0
	_, err = Compute(billing.CreateCreditNoteParams{
		InvoiceID:       billing.InvoiceID(invID),
		Reason:          billing.CreditNoteReasonGoodwill,
		Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &ilRef, Amount: decPtr("50.00"), TaxAmount: decPtr("11.00")}},
		OutOfBandAmount: decPtr("61.00"),
	}, InvoiceState{
		Invoice: exclInv, Lines: []gen.BillingInvoiceLine{exclLine}, Now: now,
	})
	require.ErrorAs(t, err, &ae)
	require.Equal(t, billing.CodeCreditNoteExceedsInvoice, ae.Code)

	// H4.3: Mixed standalone refund ($55 w/ $5 excl tax -> $50 net) + custom-line CN ($50) -> exact $5.00 tax (no penny drift).
	gotCustom, err := Compute(billing.CreateCreditNoteParams{
		InvoiceID:       billing.InvoiceID(invID),
		Reason:          billing.CreditNoteReasonGoodwill,
		Lines:           []billing.CreditNoteLineParams{{Description: "Remainder", Amount: decPtr("50.00")}},
		OutOfBandAmount: decPtr("55.00"),
	}, InvoiceState{
		Invoice:                          exclInv,
		Lines:                            []gen.BillingInvoiceLine{exclLine},
		StandaloneRefunded:               55_000_000,
		PriorNetCredited:                 50_000_000,
		PriorInvoiceTaxExclusiveReversed: 5_000_000,
		RefundablePayments:               []gen.ListInvoiceRefundablePaymentsRow{{ID: payID, Amount: 110_000_000, Currency: "USD", RefundedAmount: 55_000_000}},
		Now:                              now,
	})
	require.NoError(t, err)
	require.Equal(t, int64(5_000_000), gotCustom.TaxAmount)
	require.Equal(t, int64(55_000_000), gotCustom.Total)

	// H4.4: Invoice-level external tax (inv.TaxAmount = $10, line.TaxAmount = 0) auto-prorates on invoice_line_item.
	invLevelLine := exclLine
	invLevelLine.TaxAmount = 0
	gotInvLevel, err := Compute(billing.CreateCreditNoteParams{
		InvoiceID:       billing.InvoiceID(invID),
		Reason:          billing.CreditNoteReasonGoodwill,
		Lines:           []billing.CreditNoteLineParams{{Type: billing.CreditNoteLineInvoiceLineItem, InvoiceLineID: &ilRef, Amount: decPtr("50.00")}},
		OutOfBandAmount: decPtr("55.00"),
	}, InvoiceState{
		Invoice: exclInv,
		Lines:   []gen.BillingInvoiceLine{invLevelLine},
		Now:     now,
	})
	require.NoError(t, err)
	require.Equal(t, int64(5_000_000), gotInvLevel.TaxAmount)
	require.Equal(t, int64(55_000_000), gotInvLevel.Total)
}
