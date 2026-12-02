package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/solana/pull"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// pullBook is what one renewing Solana pull leaves: its operation, the
// attempt its execution recorded and the bill it settled.
type pullBook struct {
	pull, attempt, bill                map[string]string
	payload, evidence, state, snapshot map[string]any
}

func solanaKey(n byte) string {
	return solanago.PublicKeyFromBytes(bytes.Repeat([]byte{n}, 32)).String()
}

func jsonMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func newPullBook(t *testing.T) *pullBook {
	t.Helper()
	ids := make([]uuid.UUID, 11)
	for i := range ids {
		ids[i] = uuid.MustParse(fmt.Sprintf("01a211d7-a76c-7291-9740-%012x", 0xdfd33f683500+i))
	}
	merchant, customer, sub, psp, row, price, product, operation, attempt, invoice, payment := ids[0], ids[1], ids[2], ids[3], ids[4], ids[5], ids[6], ids[7], ids[8], ids[9], ids[10]
	usd, _ := moneyutil.LookupCurrency("USD")
	episode := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)
	landed := episode.Add(time.Minute)
	hours, signature := 168, solanago.SignatureFromBytes(bytes.Repeat([]byte{9}, 64)).String()
	agreement := pull.Agreement{Fingerprint: 1730000000, Row: models.SolanaSubscription{ID: row, MerchantID: merchant, SubscriptionID: sub, PspID: psp,
		SubscriberWallet: solanaKey(1), AuthorityPDA: solanaKey(2), SubscriptionPDA: solanaKey(3), PlanPDA: solanaKey(4), MerchantAddress: solanaKey(5), Treasury: solanaKey(6), Mint: solanaKey(7),
		PlanCreatedAtFingerprint: 1730000000, NextPullAt: episode, Status: models.SolanaSubscriptionActive, CreatedAt: episode.Add(-168 * time.Hour), UpdatedAt: episode.Add(-168 * time.Hour)},
		PriceID: price, ProductID: product, CustomerID: customer, Description: "Chain purchase", Amount: 10_000_000, Currency: usd.Code, NativeDecimals: usd.Decimals,
		TokenAmount: 10_000_000, TokenDecimals: 6, PeriodHours: 168, AccessDurationHours: &hours, EpisodeAt: episode, PreviousPeriodEnd: &episode}
	execution := observed.Execution{IntentID: operation, AttemptID: attempt, ClaimAttempt: 1, Signature: signature, SubmittedAt: landed, LastValidBlockHeight: 250}
	bill := observed.Bill{Execution: &execution, PSPID: psp, CustomerID: customer, SubscriptionID: &sub, Owner: observed.OwnerEngine, Kind: "renewal",
		SourceKind: solanasubs.PullType, SourceKey: operation.String(), ProviderReference: solanaKey(3), Currency: "USD", Total: 10_000_000,
		PeriodStart: landed, PeriodEnd: landed.Add(168 * time.Hour), DueAt: episode,
		Lines: []observed.Line{{PriceID: &price, ProductID: &product, Description: "Chain purchase", UnitAmount: 10_000_000, Amount: 10_000_000, BillingIntervalHours: &hours, AccessDurationHours: &hours}}}
	return &pullBook{
		pull: map[string]string{"merchant_id": merchant.String(), "id": operation.String(), "rail": "solana", "intent_type": solanasubs.PullType, "subscription_id": sub.String(), "psp_id": psp.String(),
			"idempotency_key": solanasubs.PullKey(row, episode), "status": "succeeded", "attempts": "1", "origin": "system"},
		attempt: map[string]string{"merchant_id": merchant.String(), "id": attempt.String(), "rail": "solana", "status": "succeeded", "amount": "10000000", "currency": "USD",
			"customer_id": customer.String(), "psp_id": psp.String(), "invoice_id": invoice.String(), "payment_id": payment.String(), "transaction_id": signature},
		bill: map[string]string{"merchant_id": merchant.String(), "psp_id": psp.String(), "source_kind": solanasubs.PullType, "source_key": operation.String(), "invoice_id": invoice.String(),
			"customer_id": customer.String(), "provider_reference": solanaKey(3), "settlement_source": "cash"},
		payload: jsonMap(t, pull.Payload{Agreement: &agreement, PullEpisode: solanasubs.PullEpisode{SubscriptionPDA: solanaKey(3), RowID: row, NextPullAt: episode}}),
		evidence: jsonMap(t, map[string]any{"transaction_id": signature, "verified_existing": true, "execution": execution,
			"solana_receipt": map[string]any{"signature": signature, "period_start": landed, "period_end": landed.Add(168 * time.Hour), "mint": solanaKey(7), "treasury": solanaKey(6)}}),
		state:    jsonMap(t, map[string]any{"operation_id": operation.String(), "solana_execution": execution}),
		snapshot: jsonMap(t, bill),
	}
}

// check validates the book's three rows, naming the first refused.
func (b *pullBook) check(t *testing.T) error {
	t.Helper()
	encode := func(m map[string]any) string {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	tables := []struct {
		name string
		cols map[string]string
	}{
		{"provider_intents", maps.Clone(b.pull)}, {"collection_attempts", maps.Clone(b.attempt)}, {"provider_bills", maps.Clone(b.bill)},
	}
	tables[0].cols["payload"], tables[0].cols["result_evidence"] = encode(b.payload), encode(b.evidence)
	tables[1].cols["rail_state"] = encode(b.state)
	tables[2].cols["snapshot"] = encode(b.snapshot)
	for _, table := range tables {
		if err := ValidateValues(profile(t, table.name), row(t, table.name, table.cols)); err != nil {
			return fmt.Errorf("%s: %w", table.name, err)
		}
	}
	return nil
}

func nested(m map[string]any, path ...string) map[string]any {
	for _, k := range path {
		m = m[k].(map[string]any)
	}
	return m
}

// A Solana pull that renewed a subscription moves with the book: the
// agreement it froze, the execution its fence recorded and the receipt it
// settled, on its operation, its attempt and its bill. Their addresses,
// signatures and amounts keep their formats, the agreement its known fields,
// and every record names the same signed transaction.
func TestSolanaPullRenewal(t *testing.T) {
	if err := newPullBook(t).check(t); err != nil {
		t.Fatalf("a renewing pull's records: %v", err)
	}
	other, address := uuid.MustParse("01a211d7-a76c-7291-9740-dfd33f6835ff").String(), solanaKey(8)
	for name, change := range map[string]func(*pullBook){
		"an unknown agreement field":          func(b *pullBook) { nested(b.payload, "agreement")["secret"] = "x" },
		"an unknown frozen row field":         func(b *pullBook) { nested(b.payload, "agreement", "row")["private_key"] = "x" },
		"a treasury that is no address":       func(b *pullBook) { nested(b.payload, "agreement", "row")["treasury"] = "treasury" },
		"a mint in another encoding":          func(b *pullBook) { nested(b.payload, "agreement", "row")["mint"] = "0x" + address },
		"a token amount as a number":          func(b *pullBook) { nested(b.payload, "agreement")["token_amount"] = json.Number("10000000") },
		"a padded token amount":               func(b *pullBook) { nested(b.payload, "agreement")["token_amount"] = "010000000" },
		"a fractional amount":                 func(b *pullBook) { nested(b.payload, "agreement")["amount"] = "10000000.5" },
		"an unknown row status":               func(b *pullBook) { nested(b.payload, "agreement", "row")["status"] = "paused" },
		"an agreement for another episode":    func(b *pullBook) { nested(b.payload, "agreement")["episode_at"] = "2026-11-16T10:00:00Z" },
		"an agreement for another row":        func(b *pullBook) { nested(b.payload, "agreement", "row")["id"] = other },
		"an episode in another instant style": func(b *pullBook) { b.payload["next_pull_at"] = "2026-11-09 10:00:00+00" },
		"a key for another episode": func(b *pullBook) {
			b.pull["idempotency_key"] = solanasubs.PullKey(uuid.MustParse(other), time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC))
		},
		"an unknown evidence field":          func(b *pullBook) { b.evidence["note"] = "x" },
		"a transaction that is no signature": func(b *pullBook) { b.evidence["transaction_id"] = address },
		"an execution of another operation":  func(b *pullBook) { nested(b.evidence, "execution")["intent_id"] = other },
		"an execution of another signature": func(b *pullBook) {
			b.evidence["transaction_id"] = solanago.SignatureFromBytes(bytes.Repeat([]byte{8}, 64)).String()
		},
		"a reverted transaction that is no signature": func(b *pullBook) { b.evidence["reverted_transaction_id"] = address },
		"a receipt period that is no instant":         func(b *pullBook) { nested(b.evidence, "solana_receipt")["period_start"] = "yesterday" },
		"a token precision past a u8":                 func(b *pullBook) { nested(b.payload, "agreement")["token_decimals"] = json.Number("256") },
		"an execution without its claim":              func(b *pullBook) { delete(nested(b.evidence, "execution"), "claim_attempt") },
		"a settled pull without its receipt":          func(b *pullBook) { delete(b.evidence, "solana_receipt") },
		"a receipt into another treasury":             func(b *pullBook) { nested(b.evidence, "solana_receipt")["treasury"] = address },
		"a settled pull without an agreement":         func(b *pullBook) { delete(b.payload, "agreement") },
		"an attempt of another execution":             func(b *pullBook) { b.attempt["id"] = other },
		"an attempt of another operation":             func(b *pullBook) { b.state["operation_id"] = other },
		"an attempt of an unclaimed execution": func(b *pullBook) {
			nested(b.state, "solana_execution")["claim_attempt"] = json.Number("0")
		},
		"an attempt that settled another transaction": func(b *pullBook) { b.attempt["transaction_id"] = "elsewhere" },
		"a bill of another operation":                 func(b *pullBook) { b.bill["source_key"], b.snapshot["SourceKey"] = other, other },
		"a provider's bill with an execution":         func(b *pullBook) { b.snapshot["Owner"] = observed.OwnerProvider },
		"a bill execution with an unknown field":      func(b *pullBook) { nested(b.snapshot, "execution")["note"] = "x" },
	} {
		b := newPullBook(t)
		change(b)
		if b.check(t) == nil {
			t.Errorf("accepted %s", name)
		}
	}
}
