package payments_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

func strPtr(s string) *string { return &s }

func TestEvaluateMITFailover(t *testing.T) {
	nmiA := uuid.New()
	nmiB := uuid.New()
	stripeB := uuid.New()
	custodianID := uuid.New()
	sourceMandateID := uuid.New()

	enabledPolicy := &models.PaymentFailoverConfiguration{
		Enabled:  true,
		MaxHops:  1,
		AllowMIT: true,
	}

	neutralMethod := gen.BillingPaymentMethod{
		ID:          uuid.New(),
		MerchantID:  uuid.New(),
		CustomerID:  uuid.New(),
		Rail:        string(models.RailNMI),
		Custodian:   models.CustodianBasisTheory,
		CardVaultID: custodianID,
		Status:      payments.CardStatusActive,
		ChargeVia:   "pan_proxy",
	}

	activeNMIMandate := gen.BillingMandate{
		ID:                   sourceMandateID,
		PspID:                nmiA,
		Kind:                 string(charge.AgreementRecurring),
		Status:               payments.MandateStatusActive,
		InitialTransactionID: strPtr("nmi_init_1"),
		NetworkTransactionID: strPtr("ntid_visa_12345"),
		CreatedAt:            time.Unix(1700000000, 0).UTC(),
	}

	sourceMandateWithNTID := &charge.Mandate{
		ID:                   sourceMandateID,
		Kind:                 charge.AgreementRecurring,
		InitialTransactionID: "nmi_init_1",
		NetworkTransactionID: "ntid_visa_12345",
	}

	t.Run("NMI to Stripe with network_transaction_id is allowed", func(t *testing.T) {
		dec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        enabledPolicy,
			Method:        neutralMethod,
			SourceMandate: sourceMandateWithNTID,
			CardMandates:  []gen.BillingMandate{activeNMIMandate},
			Target:        payments.MITFailoverTarget{PSPID: stripeB, Key: "stripe-bt", Rail: string(models.RailStripe)},
			Agreement:     charge.AgreementRecurring,
		})
		require.True(t, dec.Eligible)
		require.Equal(t, payments.MITFailoverEligible, dec.Reason)
		require.Equal(t, "ntid_visa_12345", dec.NetworkTransactionID)
		require.NotNil(t, dec.Mandate)
		require.Equal(t, "ntid_visa_12345", dec.Mandate.NetworkTransactionID)
	})

	t.Run("NMI to Stripe using card-level network_transaction_id fallback is allowed", func(t *testing.T) {
		m := neutralMethod
		m.NetworkTransactionID = strPtr("ntid_card_999")
		src := &charge.Mandate{
			ID:                   sourceMandateID,
			Kind:                 charge.AgreementRecurring,
			InitialTransactionID: "nmi_init_1",
		}
		dec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        enabledPolicy,
			Method:        m,
			SourceMandate: src,
			CardMandates:  []gen.BillingMandate{activeNMIMandate},
			Target:        payments.MITFailoverTarget{PSPID: stripeB, Key: "stripe-bt", Rail: string(models.RailStripe)},
			Agreement:     charge.AgreementRecurring,
		})
		require.True(t, dec.Eligible)
		require.Equal(t, "ntid_card_999", dec.NetworkTransactionID)
		require.Equal(t, "ntid_card_999", dec.Mandate.NetworkTransactionID)
	})

	t.Run("NMI to Stripe without network_transaction_id and without Stripe mandate is blocked", func(t *testing.T) {
		srcNoNTID := &charge.Mandate{
			ID:                   sourceMandateID,
			Kind:                 charge.AgreementRecurring,
			InitialTransactionID: "nmi_init_1",
		}
		nmiNoNTID := activeNMIMandate
		nmiNoNTID.NetworkTransactionID = nil
		dec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        enabledPolicy,
			Method:        neutralMethod,
			SourceMandate: srcNoNTID,
			CardMandates:  []gen.BillingMandate{nmiNoNTID},
			Target:        payments.MITFailoverTarget{PSPID: stripeB, Key: "stripe-bt", Rail: string(models.RailStripe)},
			Agreement:     charge.AgreementRecurring,
		})
		require.False(t, dec.Eligible)
		require.Equal(t, payments.MITFailoverMandateIneligible, dec.Reason)
	})

	t.Run("NMI A to NMI B without NMI B mandate is blocked", func(t *testing.T) {
		dec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        enabledPolicy,
			Method:        neutralMethod,
			SourceMandate: sourceMandateWithNTID,
			CardMandates:  []gen.BillingMandate{activeNMIMandate},
			Target:        payments.MITFailoverTarget{PSPID: nmiB, Key: "nmi-backup", Rail: string(models.RailNMI)},
			Agreement:     charge.AgreementRecurring,
		})
		require.False(t, dec.Eligible)
		require.Equal(t, payments.MITFailoverMandateIneligible, dec.Reason)
	})

	t.Run("NMI A to NMI B with active NMI B mandate is allowed", func(t *testing.T) {
		nmiBMandate := gen.BillingMandate{
			ID:                   uuid.New(),
			PspID:                nmiB,
			Kind:                 string(charge.AgreementRecurring),
			Status:               payments.MandateStatusActive,
			InitialTransactionID: strPtr("nmi_b_init_1"),
			CreatedAt:            time.Unix(1700000100, 0).UTC(),
		}
		dec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        enabledPolicy,
			Method:        neutralMethod,
			SourceMandate: sourceMandateWithNTID,
			CardMandates:  []gen.BillingMandate{activeNMIMandate, nmiBMandate},
			Target:        payments.MITFailoverTarget{PSPID: nmiB, Key: "nmi-backup", Rail: string(models.RailNMI)},
			Agreement:     charge.AgreementRecurring,
		})
		require.True(t, dec.Eligible)
		require.Equal(t, payments.MITFailoverEligible, dec.Reason)
		require.NotNil(t, dec.Mandate)
		require.Equal(t, nmiBMandate.ID, dec.Mandate.ID)
		require.Equal(t, "nmi_b_init_1", dec.Mandate.InitialTransactionID)
	})

	t.Run("brand-changed requires_reconsent blocks both Stripe and NMI targets", func(t *testing.T) {
		reconsentMandate := activeNMIMandate
		reconsentMandate.Status = payments.MandateStatusRequiresReconsent

		stripeDec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        enabledPolicy,
			Method:        neutralMethod,
			SourceMandate: sourceMandateWithNTID,
			CardMandates:  []gen.BillingMandate{reconsentMandate},
			Target:        payments.MITFailoverTarget{PSPID: stripeB, Key: "stripe-bt", Rail: string(models.RailStripe)},
			Agreement:     charge.AgreementRecurring,
		})
		require.False(t, stripeDec.Eligible)
		require.Equal(t, payments.MITFailoverMandateIneligible, stripeDec.Reason)

		nmiBReconsent := gen.BillingMandate{
			ID:                   uuid.New(),
			PspID:                nmiB,
			Kind:                 string(charge.AgreementRecurring),
			Status:               payments.MandateStatusRequiresReconsent,
			InitialTransactionID: strPtr("nmi_b_init_1"),
			CreatedAt:            time.Unix(1700000100, 0).UTC(),
		}
		nmiDec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        enabledPolicy,
			Method:        neutralMethod,
			SourceMandate: sourceMandateWithNTID,
			CardMandates:  []gen.BillingMandate{activeNMIMandate, nmiBReconsent},
			Target:        payments.MITFailoverTarget{PSPID: nmiB, Key: "nmi-backup", Rail: string(models.RailNMI)},
			Agreement:     charge.AgreementRecurring,
		})
		require.False(t, nmiDec.Eligible)
		require.Equal(t, payments.MITFailoverMandateIneligible, nmiDec.Reason)
	})

	t.Run("native PSP-vault card is always blocked", func(t *testing.T) {
		nativeMethod := neutralMethod
		nativeMethod.PspID = &nmiA
		nativeMethod.Custodian = models.CustodianNMI
		dec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        enabledPolicy,
			Method:        nativeMethod,
			SourceMandate: sourceMandateWithNTID,
			CardMandates:  []gen.BillingMandate{activeNMIMandate},
			Target:        payments.MITFailoverTarget{PSPID: stripeB, Key: "stripe-bt", Rail: string(models.RailStripe)},
			Agreement:     charge.AgreementRecurring,
		})
		require.False(t, dec.Eligible)
		require.Equal(t, payments.MITFailoverNotNeutralVault, dec.Reason)
	})

	t.Run("disabled AllowMIT blocks failover", func(t *testing.T) {
		dec := payments.EvaluateMITFailover(payments.MITFailoverInput{
			Policy:        &models.PaymentFailoverConfiguration{Enabled: true, MaxHops: 1, AllowMIT: false},
			Method:        neutralMethod,
			SourceMandate: sourceMandateWithNTID,
			CardMandates:  []gen.BillingMandate{activeNMIMandate},
			Target:        payments.MITFailoverTarget{PSPID: stripeB, Key: "stripe-bt", Rail: string(models.RailStripe)},
			Agreement:     charge.AgreementRecurring,
		})
		require.False(t, dec.Eligible)
		require.Equal(t, payments.MITFailoverDisabled, dec.Reason)
	})
}
