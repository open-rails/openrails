package payments_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/custodians"
	hscust "github.com/open-rails/openrails/internal/custodians/hyperswitch"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
)

type mockSpreedlyCustodian struct {
	custodians.StaticAdapter
}

func (mockSpreedlyCustodian) FreezeBinding(creds custodians.Credentials) (custodians.FrozenBinding, error) {
	raw, err := json.Marshal(map[string]string{"account_id": creds.AccountID})
	return custodians.FrozenBinding(raw), err
}

func (mockSpreedlyCustodian) ValidateBinding(raw custodians.FrozenBinding) error {
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil || m["account_id"] == "" {
		return custodians.ErrInvalidBinding
	}
	return nil
}

func TestValidateEngineInstrumentRefusesUnqualifiedCustodian(t *testing.T) {
	spreedly := mockSpreedlyCustodian{
		StaticAdapter: custodians.NewStaticAdapter(custodians.Descriptor{
			Kind:                "spreedly",
			ProxyRails:          []models.Rail{models.RailNMI},
			CaptureMode:         custodians.CaptureNone,
			RequiresCustomerRef: true,
			RequiresBinding:     true,
		}),
	}
	reg := custodians.NewRegistry(spreedly)
	validBinding := custodians.FrozenBinding(`{"account_id":"env_1"}`)
	inst := payments.FrozenInstrument{
		PSPID:           uuid.New(),
		Custodian:       "spreedly",
		CustodianID:     uuid.New(),
		RailCustomerRef: "cust_spreedly_1",
		RailMethodRef:   "pm_spreedly_1",
	}

	require.True(t, payments.RequiresCustodianBinding(reg, "spreedly"))
	require.Error(t, payments.ValidateCustodianBinding(reg, "spreedly", nil))
	require.NoError(t, payments.ValidateCustodianBinding(reg, "spreedly", validBinding))

	// Admission must refuse an unbound custodian with no capture/transport mode
	// even when it carries a valid frozen binding.
	require.Error(t, payments.ValidateEngineInstrumentWith(reg, string(models.RailNMI), inst, nil))
	require.Error(t, payments.ValidateEngineInstrumentWith(reg, string(models.RailStripe), inst, validBinding))
	require.Error(t, payments.ValidateEngineInstrumentWith(reg, string(models.RailNMI), inst, validBinding))
}

func TestHyperSwitchBindingFailsClosedWithoutFreezer(t *testing.T) {
	staticReg := custodians.DefaultStatic()
	validBinding := custodians.FrozenBinding(`{"account_id":"acct_1","profile_id":"prof_1","api_base_url":"https://hs.example"}`)
	inst := payments.FrozenInstrument{
		PSPID:           uuid.New(),
		Custodian:       models.CustodianHyperSwitch,
		CustodianID:     uuid.New(),
		RailCustomerRef: "cust_hs_1",
		RailMethodRef:   "pm_hs_1",
	}
	scope := merchants.CustodianScope{
		Kind:      models.CustodianHyperSwitch,
		AccountID: "acct_1",
		Settings: map[string]any{
			custodians.SettingPublicAPIKey: "pk_1",
			custodians.SettingProfileID:    "prof_1",
		},
	}

	// Descriptor declares RequiresBinding even on the static registry.
	require.True(t, payments.RequiresCustodianBinding(staticReg, models.CustodianHyperSwitch))
	require.False(t, payments.RequiresCustodianBinding(staticReg, models.CustodianBasisTheory))

	// Static registry has no BindingFreezer registered: every binding path
	// must fail closed rather than silently passing.
	require.Error(t, payments.ValidateCustodianBinding(staticReg, models.CustodianHyperSwitch, nil))
	require.Error(t, payments.ValidateCustodianBinding(staticReg, models.CustodianHyperSwitch, validBinding))
	require.Error(t, payments.ValidateEngineInstrumentWith(staticReg, string(models.RailNMI), inst, nil))
	require.Error(t, payments.ValidateEngineInstrumentWith(staticReg, string(models.RailNMI), inst, validBinding))
	_, err := payments.FreezeCustodianBindingFromScope(staticReg, scope, "https://hs.example")
	require.Error(t, err)

	// Runtime registry with concrete HyperSwitch adapter validates the binding.
	runtimeReg := custodians.NewRegistry(
		custodians.StaticAdapterFor(models.CustodianNMI),
		custodians.StaticAdapterFor(models.CustodianStripe),
		custodians.StaticAdapterFor(models.CustodianBasisTheory),
		hscust.New(),
		custodians.StaticAdapterFor(models.CustodianPlatform),
	)
	custodians.SetDefault(runtimeReg)
	t.Cleanup(func() { custodians.SetDefault(nil) })

	require.Error(t, payments.ValidateEngineInstrument(string(models.RailNMI), inst, nil))
	require.NoError(t, payments.ValidateEngineInstrument(string(models.RailNMI), inst, validBinding))
}
