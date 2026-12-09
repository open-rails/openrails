//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	eventlog "github.com/open-rails/helpers/eventlog"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestCreditNotes(t *testing.T) {
	t.Run("OR-J08-S124/draft-merchant-invoice-crud-finalize-and-immutability", func(t *testing.T) {
		a, _ := newPaymentWorld(t)

		_, priceA := publicSale(t, a, "draft-inv-item-a", amount("25 USD"), nil)
		_, priceB := publicSale(t, a, "draft-inv-item-b", amount("40 USD"), nil)

		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		// Creating a draft with pay_url must be refused before finalization.
		_, err = a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID:   aliceID,
			Lines:        []billing.LineParams{{PriceID: priceA.ID}},
			AutoFinalize: ptr(false),
			PayURL:       &billing.InvoicePayURLParams{SuccessURL: "https://shop.example/done"},
		}, openrails.WithIdempotencyKey("draft-with-payurl"))
		require.Error(t, err)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeInvalidParam, code)

		// Create editable draft merchant invoice (auto_finalize=false).
		due1 := a.clock.Now().Add(7 * 24 * time.Hour).UTC().Truncate(time.Microsecond)
		draft1, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID:   aliceID,
			Lines:        []billing.LineParams{{PriceID: priceA.ID}},
			AutoFinalize: ptr(false),
			Memo:         ptr("Initial draft memo"),
			DueAt:        &due1,
			Metadata:     map[string]string{"po": "PO-100"},
		}, openrails.WithIdempotencyKey("draft-inv-1"))
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceDraft, draft1.Status)
		require.Equal(t, billing.InvoiceOriginMerchant, draft1.Origin)
		require.Nil(t, draft1.Number)
		require.Nil(t, draft1.FinalizedAt)
		require.Equal(t, decUSD(25_000_000), draft1.Subtotal)
		require.Equal(t, decUSD(25_000_000), draft1.Total)
		require.Equal(t, decUSD(25_000_000), draft1.AmountDue)
		require.NotNil(t, draft1.Memo)
		require.Equal(t, "Initial draft memo", *draft1.Memo)
		require.Equal(t, "PO-100", draft1.Metadata["po"])

		// B4: Customer cannot read or list private draft merchant invoices via /v1/me/invoices.
		stGetDraft, _ := a.request(t, http.MethodGet, "/v1/me/invoices/"+draft1.ID.String(), a.aliceToken, nil, nil)
		require.Equal(t, http.StatusNotFound, stGetDraft)
		stListDrafts, rawListDrafts := a.request(t, http.MethodGet, "/v1/me/invoices", a.aliceToken, nil, nil)
		require.Equal(t, http.StatusOK, stListDrafts, string(rawListDrafts))
		var myInvs struct {
			Data []billing.Invoice `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rawListDrafts, &myInvs))
		for _, item := range myInvs.Data {
			require.NotEqual(t, draft1.ID, item.ID, "customer list must not expose private merchant draft")
		}
		stListByID, rawListByID := a.request(t, http.MethodGet, "/v1/me/invoices?ids="+draft1.ID.String(), a.aliceToken, nil, nil)
		require.Equal(t, http.StatusOK, stListByID, string(rawListByID))
		var myInvsByID struct {
			Data []billing.Invoice `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rawListByID, &myInvsByID))
		require.Empty(t, myInvsByID.Data, "customer list by ids must not expose private merchant draft")

		// PAN guard refuses card numbers in draft update memo/metadata.
		_, err = a.alphaRemote.Invoices().Update(t.Context(), draft1.ID, billing.UpdateInvoiceParams{
			Memo: ptr("Card 4242 4242 4242 4242"),
		})
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeInvalidParam, code)

		// Patch draft lines, memo, due_at, metadata.
		due2 := a.clock.Now().Add(14 * 24 * time.Hour).UTC().Truncate(time.Microsecond)
		updated1, err := a.alphaRemote.Invoices().Update(t.Context(), draft1.ID, billing.UpdateInvoiceParams{
			Lines:    []billing.LineParams{{PriceID: priceB.ID}},
			Memo:     ptr("Revised draft memo"),
			DueAt:    &due2,
			Metadata: map[string]string{"po": "PO-200", "dept": "finance"},
		})
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceDraft, updated1.Status)
		require.Nil(t, updated1.Number)
		require.Nil(t, updated1.FinalizedAt)
		require.Equal(t, decUSD(40_000_000), updated1.Subtotal)
		require.Equal(t, decUSD(40_000_000), updated1.Total)
		require.NotNil(t, updated1.Memo)
		require.Equal(t, "Revised draft memo", *updated1.Memo)
		require.Equal(t, "PO-200", updated1.Metadata["po"])
		require.Equal(t, "finance", updated1.Metadata["dept"])

		// Delete draft1 cleanly and verify 404 on subsequent Get.
		delRes, err := a.alphaRemote.Invoices().Delete(t.Context(), draft1.ID)
		require.NoError(t, err)
		require.True(t, delRes.Deleted)
		require.Equal(t, draft1.ID.String(), delRes.ID)
		_, err = a.alphaRemote.Invoices().Get(t.Context(), draft1.ID)
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeResourceNotFound, code)

		// Create draft2, patch it, finalize it, verify sequential number + finalized_at + invoice.finalized event.
		draft2, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID:   aliceID,
			Lines:        []billing.LineParams{{PriceID: priceA.ID}},
			AutoFinalize: ptr(false),
		}, openrails.WithIdempotencyKey("draft-inv-2"))
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceDraft, draft2.Status)

		draft2, err = a.alphaRemote.Invoices().Update(t.Context(), draft2.ID, billing.UpdateInvoiceParams{
			Lines: []billing.LineParams{{PriceID: priceA.ID}, {PriceID: priceB.ID}},
			Memo:  ptr("Finalized order"),
		})
		require.NoError(t, err)
		require.Equal(t, decUSD(65_000_000), draft2.Total)

		finalized, err := a.alphaRemote.Invoices().Finalize(t.Context(), draft2.ID, billing.FinalizeInvoiceParams{})
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, finalized.Status)
		require.NotNil(t, finalized.Number)
		require.EqualValues(t, 1, *finalized.Number)
		require.NotNil(t, finalized.FinalizedAt)
		require.Equal(t, decUSD(65_000_000), finalized.Total)

		// Once finalized, customer CAN read the invoice via /v1/me/invoices/{id}.
		stGetOpen, rawGetOpen := a.request(t, http.MethodGet, "/v1/me/invoices/"+finalized.ID.String(), a.aliceToken, nil, nil)
		require.Equal(t, http.StatusOK, stGetOpen, string(rawGetOpen))

		// Idempotent finalize on already-open invoice without pay_url returns the same open invoice.
		reFinalized, err := a.alphaRemote.Invoices().Finalize(t.Context(), draft2.ID, billing.FinalizeInvoiceParams{})
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, reFinalized.Status)
		require.EqualValues(t, *finalized.Number, *reFinalized.Number)

		// Post-finalization: PATCH and DELETE return 409 invoice_action_not_allowed.
		_, err = a.alphaRemote.Invoices().Update(t.Context(), finalized.ID, billing.UpdateInvoiceParams{Memo: ptr("mutate")})
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeInvoiceActionNotAllowed, code)

		_, err = a.alphaRemote.Invoices().Delete(t.Context(), finalized.ID)
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeInvoiceActionNotAllowed, code)

		// DB trigger guard_finalized_invoice_facts refuses reverting to draft or mutating financial facts.
		invTable := pgx.Identifier{a.schema, "invoices"}.Sanitize()
		_, err = a.pool.Exec(t.Context(), "UPDATE "+invTable+" SET status = 'draft' WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), finalized.ID.UUID())
		require.Error(t, err, "finalized invoice must not revert to draft")
		_, err = a.pool.Exec(t.Context(), "UPDATE "+invTable+" SET total = 1000, subtotal = 1000 WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), finalized.ID.UUID())
		require.Error(t, err, "finalized invoice total/subtotal must be immutable")
		_, err = a.pool.Exec(t.Context(), "UPDATE "+invTable+" SET number = 999 WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), finalized.ID.UUID())
		require.Error(t, err, "finalized invoice number must be immutable")

		// Verify invoice.finalized host event was emitted for finalized.ID.
		events := hostEvents(t, a.alphaRemote, billing.HostEventInvoiceFinalized)
		foundFinalizedEvent := false
		for _, ev := range events {
			var data billing.InvoiceHostEvent
			if json.Unmarshal(ev.Data, &data) == nil && data.InvoiceID == finalized.ID {
				foundFinalizedEvent = true
				require.NotNil(t, data.Number)
				require.EqualValues(t, 1, *data.Number)
			}
		}
		require.True(t, foundFinalizedEvent, "expected invoice.finalized host event for finalized draft")
	})

	t.Run("OR-J08-S125/credit-note-gapless-numbering-concurrency-rollback-and-idempotency", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		_, price := publicSale(t, a, "cn-gapless-item", amount("50 USD"), nil)

		// Create and pay a $50 checkout invoice.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(50_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "cn-gapless-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.NotNil(t, sess.InvoiceID)
		invID := *sess.InvoiceID

		// Preview does NOT consume a sequence number.
		prev, err := a.alphaRemote.CreditNotes().Preview(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Description: "Preview adjustment", Amount: ptr(decUSD(10_000_000))}},
			OutOfBandAmount: ptr(decUSD(10_000_000)),
		})
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), prev.Total)
		require.Equal(t, decUSD(50_000_000), prev.RemainingCreditable)
		require.Equal(t, decUSD(50_000_000), prev.RefundableRemaining)

		// Issue two concurrent $10 credit notes -> must get gapless CN-000001 and CN-000002.
		var wg sync.WaitGroup
		results := make([]*billing.CreditNote, 2)
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				key := "cn-concurrent-1"
				if idx == 1 {
					key = "cn-concurrent-2"
				}
				results[idx], errs[idx] = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
					InvoiceID:       invID,
					Reason:          billing.CreditNoteReasonGoodwill,
					Memo:            ptr("Concurrent credit"),
					Lines:           []billing.CreditNoteLineParams{{Description: "Goodwill credit", Amount: ptr(decUSD(10_000_000))}},
					OutOfBandAmount: ptr(decUSD(10_000_000)),
				}, openrails.WithIdempotencyKey(key))
			}(i)
		}
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		nums := []string{results[0].Number, results[1].Number}
		require.ElementsMatch(t, []string{"CN-000001", "CN-000002"}, nums)

		// Attempt an invalid/over-ceiling credit note ($35 > $30 remaining) -> refused with 409 and leaves NO gap.
		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invID,
			Reason:          billing.CreditNoteReasonBillingError,
			Lines:           []billing.CreditNoteLineParams{{Description: "Too much", Amount: ptr(decUSD(35_000_000))}},
			OutOfBandAmount: ptr(decUSD(35_000_000)),
		}, openrails.WithIdempotencyKey("cn-over-ceiling"))
		require.Error(t, err)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeCreditNoteExceedsInvoice, code)

		// Next valid credit note MUST receive CN-000003 (zero gaps!).
		cn3, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invID,
			Reason:          billing.CreditNoteReasonBillingError,
			Memo:            ptr("Exact next sequence"),
			Lines:           []billing.CreditNoteLineParams{{Description: "Correction", Amount: ptr(decUSD(15_000_000))}},
			OutOfBandAmount: ptr(decUSD(15_000_000)),
		}, openrails.WithIdempotencyKey("cn-seq-3"))
		require.NoError(t, err)
		require.Equal(t, "CN-000003", cn3.Number)
		require.EqualValues(t, 3, cn3.SequenceNumber)

		// Idempotency replay with same key + same body returns 200 with Idempotent-Replayed: true and identical credit note.
		replayBody, err := json.Marshal(billing.CreateCreditNoteParams{
			InvoiceID:       invID,
			Reason:          billing.CreditNoteReasonBillingError,
			Memo:            ptr("Exact next sequence"),
			Lines:           []billing.CreditNoteLineParams{{Description: "Correction", Amount: ptr(decUSD(15_000_000))}},
			OutOfBandAmount: ptr(decUSD(15_000_000)),
		})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/v1/credit-notes", bytes.NewReader(replayBody))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+a.alphaKey.Secret)
		req.Header.Set("X-OpenRails-Merchant", a.alpha.MerchantID().String())
		req.Header.Set("Idempotency-Key", "cn-seq-3")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "true", resp.Header.Get("Idempotent-Replayed"))
		var cn3Replay billing.CreditNote
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&cn3Replay))
		require.Equal(t, cn3.ID, cn3Replay.ID)
		require.Equal(t, "CN-000003", cn3Replay.Number)

		// Idempotency conflict with same key + different body returns 422 idempotency_key_reused.
		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Description: "Different", Amount: ptr(decUSD(5_000_000))}},
			OutOfBandAmount: ptr(decUSD(5_000_000)),
		}, openrails.WithIdempotencyKey("cn-seq-3"))
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeIdempotencyKeyReused, code)

		// Get & List filterable by invoice_id and customer_id.
		got, err := a.alphaRemote.CreditNotes().Get(t.Context(), cn3.ID)
		require.NoError(t, err)
		require.Equal(t, cn3.ID, got.ID)
		require.Len(t, got.Lines, 1)

		var listed []billing.CreditNote
		for item, err := range a.alphaRemote.CreditNotes().List(t.Context(), billing.CreditNoteListParams{InvoiceID: invID, PageRequest: billing.PageRequest{Limit: 10}}) {
			require.NoError(t, err)
			listed = append(listed, item)
		}
		require.Len(t, listed, 3)

		// DB immutability triggers strictly forbid ALL UPDATE/DELETE on credit_notes (including refund_payment_id) and credit_note_lines.
		cnTable := pgx.Identifier{a.schema, "credit_notes"}.Sanitize()
		cnLinesTable := pgx.Identifier{a.schema, "credit_note_lines"}.Sanitize()
		_, err = a.pool.Exec(t.Context(), "UPDATE "+cnTable+" SET memo = 'tampered' WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), cn3.ID.UUID())
		require.Error(t, err, "credit_notes must be immutable")
		_, err = a.pool.Exec(t.Context(), "UPDATE "+cnTable+" SET refund_payment_id = NULL WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), cn3.ID.UUID())
		require.Error(t, err, "credit_notes refund_payment_id must be strictly immutable")
		_, err = a.pool.Exec(t.Context(), "DELETE FROM "+cnTable+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), cn3.ID.UUID())
		require.Error(t, err, "credit_notes must not be deletable")
		_, err = a.pool.Exec(t.Context(), "UPDATE "+cnLinesTable+" SET amount = 1 WHERE merchant_id = $1 AND credit_note_id = $2", a.alpha.MerchantID().UUID(), cn3.ID.UUID())
		require.Error(t, err, "credit_note_lines must be immutable")

		// Verify credit_note.created host event was emitted.
		cnEvents := hostEvents(t, a.alphaRemote, billing.HostEventCreditNoteCreated)
		foundEvent := false
		for _, ev := range cnEvents {
			var data billing.CreditNoteHostEvent
			if json.Unmarshal(ev.Data, &data) == nil && data.CreditNoteID == cn3.ID {
				foundEvent = true
				require.Equal(t, "CN-000003", data.Number)
				require.Equal(t, decUSD(15_000_000), data.Total)
			}
		}
		require.True(t, foundEvent, "expected credit_note.created host event")
	})

	t.Run("OR-J08-S126/credit-note-remaining-creditable-and-discounted-line-ceilings", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		_, price := publicSale(t, a, "cn-disc-item", amount("20 USD"), nil)

		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		// Draft and void invoices cannot receive credit notes (409 invoice_not_finalized).
		draftInv, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID:   aliceID,
			Lines:        []billing.LineParams{{PriceID: price.ID}},
			AutoFinalize: ptr(false),
		}, openrails.WithIdempotencyKey("cn-draft-refuse"))
		require.NoError(t, err)
		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       draftInv.ID,
			Reason:          billing.CreditNoteReasonOther,
			Lines:           []billing.CreditNoteLineParams{{Description: "Nope", Amount: ptr(decUSD(1_000_000))}},
			OutOfBandAmount: ptr(decUSD(1_000_000)),
		}, openrails.WithIdempotencyKey("cn-on-draft"))
		require.Error(t, err)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeInvoiceNotFinalized, code)

		openThenVoid, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: aliceID,
			Lines:      []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("cn-void-refuse"))
		require.NoError(t, err)
		_, err = a.alphaRemote.Invoices().Void(t.Context(), openThenVoid.ID)
		require.NoError(t, err)
		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       openThenVoid.ID,
			Reason:          billing.CreditNoteReasonOther,
			Lines:           []billing.CreditNoteLineParams{{Description: "Nope", Amount: ptr(decUSD(1_000_000))}},
			OutOfBandAmount: ptr(decUSD(1_000_000)),
		}, openrails.WithIdempotencyKey("cn-on-void"))
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeInvoiceNotFinalized, code)

		// Create $5 off fixed discount -> $20 line becomes $15 net.
		disc, err := a.alphaRemote.Discounts().Create(t.Context(), billing.CreateDiscountParams{
			Name:     "Five Off",
			Kind:     billing.DiscountKindFixed,
			Amount:   ptr(decUSD(5_000_000)),
			Currency: ptr(catalog.Currency("USD")),
			Duration: billing.DiscountDurationOnce,
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.Discounts().CreateCode(t.Context(), billing.CreateDiscountCodeParams{
			DiscountID: disc.ID,
			Code:       "FIVEOFF",
		})
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			DiscountCode:  "FIVEOFF",
			ExpectedTotal: ptr(decUSD(15_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "cn-discounted-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.NotNil(t, sess.InvoiceID)
		inv, err := a.alphaRemote.Invoices().Get(t.Context(), *sess.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, decUSD(15_000_000), inv.Total)
		require.Len(t, inv.Lines, 1)
		ilID := inv.Lines[0].ID

		// Line credit exceeding discounted net ($15.01 > $15.00) is refused with 409 credit_note_exceeds_invoice.
		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       inv.ID,
			Reason:          billing.CreditNoteReasonBillingError,
			Lines:           []billing.CreditNoteLineParams{{InvoiceLineID: &ilID, Amount: ptr(decUSD(15_010_000))}},
			OutOfBandAmount: ptr(decUSD(15_010_000)),
		}, openrails.WithIdempotencyKey("cn-line-exceeds-net"))
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeCreditNoteExceedsInvoice, code)

		// Standalone refund of $5.00 on the payment lowers remaining creditable to $10.00.
		require.NotNil(t, inv.Payment.PaymentID)
		_, err = a.alphaRemote.Payments().Refund(t.Context(), *inv.Payment.PaymentID, billing.RefundPaymentParams{
			Amount:       decUSD(5_000_000),
			RefundReason: billing.RefundRequestedByCustomer,
		}, openrails.WithIdempotencyKey("cn-standalone-refund-5"))
		require.NoError(t, err)

		// $10.01 now exceeds remaining creditable ($10.00).
		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       inv.ID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{InvoiceLineID: &ilID, Amount: ptr(decUSD(10_010_000))}},
			OutOfBandAmount: ptr(decUSD(10_010_000)),
		}, openrails.WithIdempotencyKey("cn-exceeds-after-standalone"))
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeCreditNoteExceedsInvoice, code)

		// Exact $10.00 succeeds via line item credit.
		cn, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       inv.ID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{InvoiceLineID: &ilID, Amount: ptr(decUSD(10_000_000))}},
			OutOfBandAmount: ptr(decUSD(10_000_000)),
		}, openrails.WithIdempotencyKey("cn-exact-remaining-10"))
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), cn.Total)
		require.Len(t, cn.Lines, 1)
		require.Equal(t, billing.CreditNoteLineInvoiceLineItem, cn.Lines[0].Type)
		require.NotNil(t, cn.Lines[0].InvoiceLineID)
		require.Equal(t, ilID, *cn.Lines[0].InvoiceLineID)
	})

	t.Run("OR-J08-S127/credit-note-allocations-refund-wallet-credit-open-invoice-and-mixed", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		_, price30 := publicSale(t, a, "cn-alloc-30", amount("30 USD"), nil)
		_, price40 := publicSale(t, a, "cn-alloc-40", amount("40 USD"), nil)

		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		// 1. Open merchant invoice ($30.00): partial applied_to_invoice_amount ($10.00) -> remains open with $20 due;
		//    second credit note applies remaining $20.00 -> transitions invoice to paid with 0 due!
		openInv, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: aliceID,
			Lines:      []billing.LineParams{{PriceID: price30.ID}},
		}, openrails.WithIdempotencyKey("cn-open-merchant-30"))
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, openInv.Status)
		require.Equal(t, decUSD(30_000_000), openInv.AmountDue)

		cnOpen1, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:              openInv.ID,
			Reason:                 billing.CreditNoteReasonOrderChange,
			Lines:                  []billing.CreditNoteLineParams{{Description: "Partial reduction", Amount: ptr(decUSD(10_000_000))}},
			AppliedToInvoiceAmount: ptr(decUSD(10_000_000)),
		}, openrails.WithIdempotencyKey("cn-open-apply-10"))
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), cnOpen1.AppliedToInvoiceAmount)

		after1, err := a.alphaRemote.Invoices().Get(t.Context(), openInv.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, after1.Status)
		require.Equal(t, decUSD(30_000_000), after1.Total)
		require.Equal(t, decUSD(10_000_000), after1.CreditedAmount)
		require.Equal(t, decUSD(20_000_000), after1.AmountDue)

		// H1: An open invoice that has issued credit notes cannot be voided (409 invoice_not_voidable).
		_, err = a.alphaRemote.Invoices().Void(t.Context(), openInv.ID)
		require.Error(t, err)
		voidCode, voidOK := billing.ErrorCodeFrom(err)
		require.True(t, voidOK)
		require.Equal(t, billing.CodeInvoiceNotVoidable, voidCode)

		cnOpen2, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:              openInv.ID,
			Reason:                 billing.CreditNoteReasonOrderChange,
			Lines:                  []billing.CreditNoteLineParams{{Description: "Remaining reduction", Amount: ptr(decUSD(20_000_000))}},
			AppliedToInvoiceAmount: ptr(decUSD(20_000_000)),
		}, openrails.WithIdempotencyKey("cn-open-apply-20"))
		require.NoError(t, err)
		require.Equal(t, decUSD(20_000_000), cnOpen2.AppliedToInvoiceAmount)

		after2, err := a.alphaRemote.Invoices().Get(t.Context(), openInv.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, after2.Status)
		require.Equal(t, decUSD(30_000_000), after2.Total)
		require.Equal(t, decUSD(30_000_000), after2.CreditedAmount)
		require.Equal(t, decUSD(0), after2.AmountDue)
		require.NotNil(t, after2.CompletedAt)

		// 2. Paid checkout invoice ($40.00): mixed split ($15 cash refund + $15 wallet credit + $10 out-of-band = $40).
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price40.ID}},
			ExpectedTotal: ptr(decUSD(40_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "cn-mixed-checkout-40"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.NotNil(t, sess.InvoiceID)
		paidInvID := *sess.InvoiceID

		cnMixed, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       paidInvID,
			Reason:          billing.CreditNoteReasonProductUnsatisfactory,
			Memo:            ptr("Mixed settlement"),
			Lines:           []billing.CreditNoteLineParams{{Description: "Full mixed credit", Amount: ptr(decUSD(40_000_000))}},
			RefundAmount:    ptr(decUSD(15_000_000)),
			CreditAmount:    ptr(decUSD(15_000_000)),
			OutOfBandAmount: ptr(decUSD(10_000_000)),
		}, openrails.WithIdempotencyKey("cn-mixed-split-40"))
		require.NoError(t, err)
		require.Equal(t, decUSD(40_000_000), cnMixed.Total)
		require.Equal(t, decUSD(15_000_000), cnMixed.RefundAmount)
		require.Equal(t, decUSD(15_000_000), cnMixed.CreditAmount)
		require.Equal(t, decUSD(10_000_000), cnMixed.OutOfBandAmount)
		require.NotNil(t, cnMixed.RefundPaymentID)
		require.NotNil(t, cnMixed.RefundActionID)
		require.NotNil(t, cnMixed.RefundStatus)
		require.Equal(t, billing.PaymentSucceeded, *cnMixed.RefundStatus)
		require.NotNil(t, cnMixed.CreditGrantID)

		// Verify the linked refund payment settled for -$15.00 (reversals carry negative amounts).
		refundPay, err := a.alphaRemote.Payments().Get(t.Context(), *cnMixed.RefundPaymentID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, refundPay.Status)
		require.Equal(t, decUSD(-15_000_000), refundPay.Amount)

		// Verify the minted wallet grant exists with source='credit_note' and $15.00 USD balance.
		grant, err := invoke[*billing.CreditGrant](t.Context(), a.alphaRemote, "GetCreditGrant", *cnMixed.CreditGrantID)
		require.NoError(t, err)
		require.Equal(t, catalog.Currency("USD"), grant.Currency)
		require.Equal(t, decUSD(15_000_000), grant.Amount)
		require.Equal(t, decUSD(15_000_000), grant.RemainingAmount)
		var grantSource, grantSourceID string
		err = a.pool.QueryRow(t.Context(),
			"SELECT source, source_id FROM "+pgx.Identifier{a.schema, "credit_grants"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), cnMixed.CreditGrantID.UUID()).Scan(&grantSource, &grantSourceID)
		require.NoError(t, err)
		require.Equal(t, "credit_note", grantSource)
		require.Equal(t, "cn:"+cnMixed.ID.UUID().String(), grantSourceID)

		// No more creditable balance remains on the $40 invoice (no double-counting of the CN's own refund).
		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       paidInvID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Description: "Extra cent", Amount: ptr(decUSD(10_000))}},
			OutOfBandAmount: ptr(decUSD(10_000)),
		}, openrails.WithIdempotencyKey("cn-mixed-extra-cent"))
		require.Error(t, err)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeCreditNoteExceedsInvoice, code)
	})

	t.Run("OR-J08-S128/billing-archive-roundtrips-credit-notes-and-document-sequences", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "cn-archive-item", amount("30 USD"), nil)

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(30_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "cn-archive-checkout"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		sess := readCheckout(t, raw)
		require.NotNil(t, sess.InvoiceID)
		invID := *sess.InvoiceID

		cn1, err := a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:    invID,
			Reason:       billing.CreditNoteReasonGoodwill,
			Memo:         ptr("Archive credit"),
			Lines:        []billing.CreditNoteLineParams{{Description: "Partial credit", Amount: ptr(decUSD(10_000_000))}},
			CreditAmount: ptr(decUSD(10_000_000)),
		}, openrails.WithIdempotencyKey("cn-archive-1"))
		require.NoError(t, err)
		require.Equal(t, "CN-000001", cn1.Number)

		// Export archive from source merchant and restore into an empty destination merchant with the same ID.
		archive := archiveBytes(t, a.alpha)
		target := newWorld(t, func(w *world) {
			if at := a.clock.Now(); at.After(w.clock.Now()) {
				w.clock.advanceTo(at)
			}
			w.posture = "full"
			w.deps.StripeTransport = a.deps.StripeTransport
		})
		mid := a.alpha.MerchantID()
		_, err = target.pool.Exec(t.Context(),
			"INSERT INTO "+pgx.Identifier{target.schema, "merchants"}.Sanitize()+" (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')",
			mid.UUID(), "restored-cn")
		require.NoError(t, err)
		restoredClient, err := target.engine.Merchant(mid)
		require.NoError(t, err)
		_, err = importArchive(t.Context(), restoredClient, bytes.NewReader(archive))
		require.NoError(t, err)

		// Restored destination preserves CN-000001 and continues gaplessly at CN-000002.
		got, err := restoredClient.CreditNotes().Get(t.Context(), cn1.ID)
		require.NoError(t, err)
		require.Equal(t, "CN-000001", got.Number)
		require.Equal(t, decUSD(10_000_000), got.CreditAmount)
		require.Len(t, got.Lines, 1)

		cn2, err := restoredClient.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:       invID,
			Reason:          billing.CreditNoteReasonGoodwill,
			Lines:           []billing.CreditNoteLineParams{{Description: "Post-restore credit", Amount: ptr(decUSD(5_000_000))}},
			OutOfBandAmount: ptr(decUSD(5_000_000)),
		}, openrails.WithIdempotencyKey("cn-archive-2"))
		require.NoError(t, err)
		require.Equal(t, "CN-000002", cn2.Number)
		require.EqualValues(t, 2, cn2.SequenceNumber)
	})

	t.Run("OR-J08-S129/partially-credited-invoice-checkout-standalone-refund-ceiling-and-recurring-guard", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		_, price50 := publicSale(t, a, "cn-partial-pay-50", amount("50 USD"), nil)
		_, price25 := publicSale(t, a, "cn-wallet-refund-25", amount("25 USD"), nil)
		recProd, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{
			Key: "cn-recurring-40", DisplayName: "Recurring 40", Ownership: catalog.OwnershipUnique, Entitlements: []string{"library:read"},
		})
		require.NoError(t, err)
		priceRec, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{
			ProductID: recProd.ID, Key: "cn-recurring-40", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(40_000_000), BillingIntervalHours: ptr(720)},
		})
		require.NoError(t, err)

		aliceID, err := billing.ParseCustomerID(a.alice.ID)
		require.NoError(t, err)

		// B1: Open $50 merchant invoice -> $20 applied_to_invoice_amount CN -> customer pays remaining $30 by card -> settles cleanly for $30.
		open50, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: aliceID,
			Lines:      []billing.LineParams{{PriceID: price50.ID}},
		}, openrails.WithIdempotencyKey("cn-b1-open-50"))
		require.NoError(t, err)
		require.Equal(t, decUSD(50_000_000), open50.AmountDue)

		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:              open50.ID,
			Reason:                 billing.CreditNoteReasonGoodwill,
			Lines:                  []billing.CreditNoteLineParams{{Description: "Partial credit", Amount: ptr(decUSD(20_000_000))}},
			AppliedToInvoiceAmount: ptr(decUSD(20_000_000)),
		}, openrails.WithIdempotencyKey("cn-b1-apply-20"))
		require.NoError(t, err)

		payStatus, payRaw := a.request(t, http.MethodPost, "/v1/me/invoices/"+open50.ID.String()+"/pay", a.aliceToken, billing.PayParams{
			ExpectedTotal: decUSD(30_000_000),
			Payment:       newCard(p),
		}, map[string]string{"Idempotency-Key": "cn-b1-pay-remaining-30"})
		require.Equal(t, http.StatusOK, payStatus, string(payRaw))
		var paid50 billing.Invoice
		require.NoError(t, json.Unmarshal(payRaw, &paid50))
		require.Equal(t, billing.InvoicePaid, paid50.Status)
		require.Equal(t, decUSD(50_000_000), paid50.Total)
		require.Equal(t, decUSD(20_000_000), paid50.CreditedAmount)
		require.Equal(t, decUSD(0), paid50.AmountDue)
		require.NotNil(t, paid50.Payment.PaymentID)

		settledPay, err := a.alphaRemote.Payments().Get(t.Context(), *paid50.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, decUSD(30_000_000), settledPay.Amount, "partially credited invoice must charge net amount due, not gross total")

		// B2: Full applied_to_invoice_amount on an open invoice with a recurring line returns 400 credit_note_invalid (not 500).
		openRec, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: aliceID,
			Lines:      []billing.LineParams{{PriceID: priceRec.ID}},
		}, openrails.WithIdempotencyKey("cn-b2-open-rec"))
		require.NoError(t, err)
		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:              openRec.ID,
			Reason:                 billing.CreditNoteReasonGoodwill,
			Lines:                  []billing.CreditNoteLineParams{{Description: "Full credit on recurring", Amount: ptr(decUSD(40_000_000))}},
			AppliedToInvoiceAmount: ptr(decUSD(40_000_000)),
		}, openrails.WithIdempotencyKey("cn-b2-full-rec"))
		require.Error(t, err)
		code, ok := billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodeCreditNoteInvalid, code)

		// B3: Standalone refund after a full wallet-credit CN is rejected (cannot double-credit past invoice.total).
		csStatus, csRaw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price25.ID}},
			ExpectedTotal: ptr(decUSD(25_000_000)),
			Payment:       ptr(newCard(p)),
		}, map[string]string{"Idempotency-Key": "cn-b3-checkout-25"})
		require.Equal(t, http.StatusCreated, csStatus, string(csRaw))
		sess := readCheckout(t, csRaw)
		require.NotNil(t, sess.InvoiceID)
		inv25, err := a.alphaRemote.Invoices().Get(t.Context(), *sess.InvoiceID)
		require.NoError(t, err)
		require.NotNil(t, inv25.Payment.PaymentID)

		_, err = a.alphaRemote.CreditNotes().Create(t.Context(), billing.CreateCreditNoteParams{
			InvoiceID:    inv25.ID,
			Reason:       billing.CreditNoteReasonGoodwill,
			Lines:        []billing.CreditNoteLineParams{{Description: "Full wallet credit", Amount: ptr(decUSD(25_000_000))}},
			CreditAmount: ptr(decUSD(25_000_000)),
		}, openrails.WithIdempotencyKey("cn-b3-full-wallet-25"))
		require.NoError(t, err)

		_, err = a.alphaRemote.Payments().Refund(t.Context(), *inv25.Payment.PaymentID, billing.RefundPaymentParams{
			Amount:       decUSD(5_000_000),
			RefundReason: billing.RefundRequestedByCustomer,
		}, openrails.WithIdempotencyKey("cn-b3-standalone-partial"))
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodePaymentNotRefundable, code)

		_, err = a.alphaRemote.Payments().Refund(t.Context(), *inv25.Payment.PaymentID, billing.RefundPaymentParams{
			Full:         true,
			RefundReason: billing.RefundRequestedByCustomer,
		}, openrails.WithIdempotencyKey("cn-b3-standalone-full"))
		require.Error(t, err)
		code, ok = billing.ErrorCodeFrom(err)
		require.True(t, ok)
		require.Equal(t, billing.CodePaymentNotRefundable, code)
	})
}

func hostEvents(t *testing.T, client *openrails.Client, eventType billing.HostEventType) []eventlog.Event {
	t.Helper()
	page, err := client.Events().ListEvents(t.Context(), eventlog.Query{Types: []string{string(eventType)}, Limit: 100})
	require.NoError(t, err)
	return page.Events
}
