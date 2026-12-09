package hyperswitch

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
)

func TestMethodDeleteAdapterReadsDynamicConfigFn(t *testing.T) {
	boot := billing.DefaultConfig()
	live := billing.DefaultConfig()
	live.HyperSwitch = billing.HyperSwitchConfig{
		APIBaseURL: "https://hs.example.com/",
		SDKURL:     "https://hs.example.com/sdk.js",
	}

	cur := &boot
	adapter := NewMethodDeleteAdapter(nil, &boot, nil)
	adapter.ConfigFn = func() *billing.Config { return cur }

	row := merchants.CustodianScope{
		Kind:        models.CustodianHyperSwitch,
		AccountID:   "merchant_1",
		Environment: "live",
		Settings:    map[string]any{"profile_id": "pro_1", "public_api_key": "pk_live_1"},
	}

	if _, err := deletionBinding(row, adapter.effectiveConfig()); err == nil {
		t.Fatal("expected deletionBinding error before HyperSwitch is configured")
	}

	cur = &live
	b, err := deletionBinding(row, adapter.effectiveConfig())
	if err != nil {
		t.Fatalf("deletionBinding after hot-reload failed: %v", err)
	}
	if b.APIBaseURL != "https://hs.example.com" || b.ProfileID != "pro_1" {
		t.Fatalf("unexpected binding: %+v", b)
	}

	// Clearing HyperSwitch live must take effect immediately instead of falling back to stale boot config.
	cleared := billing.DefaultConfig()
	cur = &cleared
	if _, err := deletionBinding(row, adapter.effectiveConfig()); err == nil {
		t.Fatal("expected deletionBinding error after HyperSwitch cleared live")
	}
}

func TestDecodeMethodDeleteAcceptsSystemRetentionOrigin(t *testing.T) {
	mid, cid, pmid, vaultID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	payload, err := json.Marshal(MethodDeletePayload{
		CustomerID:      cid,
		PaymentMethodID: pmid,
		Instrument: payments.FrozenInstrument{
			Custodian:       models.CustodianHyperSwitch,
			CustodianID:     vaultID,
			RailCustomerRef: "cus_hs_1",
			RailMethodRef:   "pm_hs_1",
		},
		Binding:       Binding{AccountID: "merchant_1", ProfileID: "pro_1", APIBaseURL: "https://hs.example.com"},
		Environment:   "test",
		ErasedBy:      string(payments.ErasureByRetention),
		ErasureReason: string(payments.ErasureReasonClosed),
	})
	if err != nil {
		t.Fatal(err)
	}
	action := gen.BillingAction{
		ID:             uuid.New(),
		MerchantID:     mid,
		IntentType:     intents.TypeMethodDelete,
		Rail:           models.CustodianHyperSwitch,
		CardVaultID:    &vaultID,
		Origin:         string(intents.OriginSystem),
		IdempotencyKey: intents.MethodDeleteKey(pmid),
		Payload:        payload,
	}
	decoded, err := DecodeMethodDelete(action)
	if err != nil {
		t.Fatalf("DecodeMethodDelete(system/retention) failed: %v", err)
	}
	if decoded.ErasedBy != string(payments.ErasureByRetention) || decoded.ErasureReason != string(payments.ErasureReasonClosed) {
		t.Fatalf("unexpected erasure metadata: %+v", decoded)
	}
}
