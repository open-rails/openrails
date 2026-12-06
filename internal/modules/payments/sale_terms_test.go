package payments

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestValidateDirectCardSalePayload(t *testing.T) {
	merchantID := uuid.New()
	customerID := uuid.New()
	pspID := uuid.New()
	checkoutID := uuid.New()
	amount := int64(10_000_000)
	currency := "USD"
	fpSum := sha256.Sum256([]byte("direct-card-test"))
	fp := hex.EncodeToString(fpSum[:])
	now := time.Now().UTC().Truncate(time.Microsecond)

	makeAction := func(rail string, p NMISalePayload) gen.BillingAction {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return gen.BillingAction{
			ID:         uuid.New(),
			MerchantID: merchantID,
			IntentType: TypeCardSale,
			Rail:       rail,
			PspID:      &pspID,
			CustomerID: &customerID,
			Amount:     &amount,
			Currency:   &currency,
			Payload:    raw,
		}
	}

	basePayload := func() NMISalePayload {
		return NMISalePayload{
			RequestFingerprint: fp,
			Provider:           string(models.RailNMI),
			PSP:                "nmi-main",
			Amount:             amount,
			Currency:           currency,
			Description:        "Checkout test",
			UserID:             customerID.String(),
			PaymentMethodID:    uuid.New(),
			Instrument:         FrozenInstrument{PSPID: pspID, Custodian: string(models.RailNMI), CustodianID: uuid.New()},
			PaymentID:          uuid.New(),
			AcceptedAt:         now,
			CheckoutSessionID:  checkoutID,
			NewCard:            true,
			DirectCard:         true,
			Reuse:              true,
		}
	}

	t.Run("valid direct card NMI sale", func(t *testing.T) {
		p := basePayload()
		if _, err := DecodeNMISalePayload(makeAction(string(models.RailNMI), p)); err != nil {
			t.Fatalf("expected valid direct card payload, got %v", err)
		}
	})

	t.Run("rejects DirectCard with Token", func(t *testing.T) {
		p := basePayload()
		p.Token = "collect_tok_123"
		if _, err := DecodeNMISalePayload(makeAction(string(models.RailNMI), p)); err == nil {
			t.Fatal("expected DirectCard + Token to be rejected")
		}
	})

	t.Run("rejects DirectCard on Stripe", func(t *testing.T) {
		p := basePayload()
		p.Provider = string(models.RailStripe)
		p.Instrument.Custodian = string(models.RailStripe)
		p.Instrument.RailMethodRef = "pm_123"
		if _, err := DecodeNMISalePayload(makeAction(string(models.RailStripe), p)); err == nil {
			t.Fatal("expected DirectCard on Stripe to be rejected")
		}
	})

	t.Run("rejects DirectCard when NewCard is false", func(t *testing.T) {
		p := basePayload()
		p.NewCard = false
		p.Reuse = false
		p.Instrument.RailCustomerRef = "vault_1"
		if _, err := DecodeNMISalePayload(makeAction(string(models.RailNMI), p)); err == nil {
			t.Fatal("expected DirectCard with NewCard=false to be rejected")
		}
	})

	t.Run("rejects DirectCard with custodian token vault", func(t *testing.T) {
		p := basePayload()
		p.Instrument.Custodian = models.CustodianBasisTheory
		p.Instrument.CustodianID = uuid.New()
		act := makeAction(string(models.RailNMI), p)
		act.CustodianID = &p.Instrument.CustodianID
		if _, err := DecodeNMISalePayload(act); err == nil {
			t.Fatal("expected DirectCard with token vault custodian to be rejected")
		}
	})
}
