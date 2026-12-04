package custodians

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
)

type webhookCap interface {
	Source() models.EventSource
}

type fakeBT struct {
	StaticAdapter
}

func (f fakeBT) Source() models.EventSource { return f.Descriptor().WebhookSource }

func TestUnifiedCustodianDescriptorsAndSemantics(t *testing.T) {
	// Merchant-declarable kinds remain exactly basis_theory and hyperswitch.
	require.Equal(t, []string{models.CustodianBasisTheory, models.CustodianHyperSwitch}, Kinds())
	require.Equal(t, []string{models.CustodianBasisTheory, models.CustodianPlatform}, KindsAskingForUpdates())
	require.Equal(t, []string{models.CustodianBasisTheory, models.CustodianPlatform}, KindsByCaptureMode(CaptureTokenIntent))
	require.Equal(t, []string{models.CustodianHyperSwitch}, KindsByCaptureMode(CaptureSession))
	require.Equal(t, []string{models.CustodianPlatform}, HostedKinds())

	for _, kind := range []string{models.CustodianBasisTheory, models.CustodianHyperSwitch} {
		d, ok := Get(kind)
		require.True(t, ok, kind)
		require.True(t, d.MerchantDeclarable)
		req, err := Require(kind)
		require.NoError(t, err)
		require.Equal(t, d.Kind, req.Kind)
	}
	for _, kind := range []string{models.CustodianNMI, models.CustodianStripe, models.CustodianPlatform} {
		_, ok := Get(kind)
		require.False(t, ok, "%s is not merchant-declarable", kind)
		_, err := Require(kind)
		require.Error(t, err)
		c, ok := Of(kind)
		require.True(t, ok, "Of(%s) must still resolve", kind)
		require.Equal(t, kind, c.Kind())
	}

	// Verify orthogonal vault traits across all built-in custodians.
	nmi, ok := Of(models.CustodianNMI)
	require.True(t, ok)
	require.True(t, nmi.Bound())
	require.True(t, nmi.Reaches(models.RailNMI))
	require.False(t, nmi.Reaches(models.RailStripe))
	require.Equal(t, CaptureNone, nmi.Descriptor().CaptureMode)
	require.True(t, nmi.Descriptor().RequiresCustomerRef)
	require.True(t, nmi.Descriptor().SupportsCustomerInitiatedCollection)
	require.True(t, nmi.Descriptor().SupportsRecurringVerification)
	require.False(t, nmi.Descriptor().Hosted)
	require.False(t, nmi.Descriptor().PortableAcrossPSPs)
	require.Equal(t, DeleteMethod, nmi.DeleteOperation())
	require.False(t, nmi.AsksForUpdates())
	require.False(t, nmi.Descriptor().RequiresBinding)

	stripe, ok := Of(models.CustodianStripe)
	require.True(t, ok)
	require.True(t, stripe.Bound())
	require.True(t, stripe.Reaches(models.RailStripe))
	require.Equal(t, CaptureNone, stripe.Descriptor().CaptureMode)
	require.True(t, stripe.Descriptor().RequiresCustomerRef)
	require.False(t, stripe.Descriptor().SupportsCustomerInitiatedCollection)
	require.False(t, stripe.Descriptor().SupportsRecurringVerification)
	require.Equal(t, "", stripe.DeleteOperation())
	require.False(t, stripe.Descriptor().RequiresBinding)

	bt, ok := Of(models.CustodianBasisTheory)
	require.True(t, ok)
	require.False(t, bt.Bound())
	require.True(t, bt.Reaches(models.RailNMI))
	require.Equal(t, CaptureTokenIntent, bt.Descriptor().CaptureMode)
	require.False(t, bt.Descriptor().RequiresCustomerRef)
	require.False(t, bt.Descriptor().SupportsCustomerInitiatedCollection)
	require.True(t, bt.Descriptor().SupportsRecurringVerification)
	require.False(t, bt.Descriptor().Hosted)
	require.False(t, bt.Descriptor().PortableAcrossPSPs)
	require.Equal(t, "https://api.basistheory.com", bt.Descriptor().DefaultEndpoint("live"))
	require.Equal(t, "https://api.test.basistheory.com", bt.Descriptor().DefaultEndpoint("test"))
	require.Equal(t, DeleteMethod, bt.DeleteOperation())
	require.True(t, bt.AsksForUpdates())
	require.False(t, bt.Descriptor().RequiresBinding)

	platform, ok := Of(models.CustodianPlatform)
	require.True(t, ok)
	require.False(t, platform.Bound())
	require.True(t, platform.Reaches(models.RailNMI))
	require.Equal(t, CaptureTokenIntent, platform.Descriptor().CaptureMode)
	require.False(t, platform.Descriptor().RequiresCustomerRef)
	require.False(t, platform.Descriptor().SupportsCustomerInitiatedCollection)
	require.True(t, platform.Descriptor().SupportsRecurringVerification)
	require.True(t, platform.Descriptor().Hosted)
	require.True(t, platform.Descriptor().PortableAcrossPSPs)
	require.Equal(t, "https://api.basistheory.com", platform.Descriptor().DefaultEndpoint("live"))
	require.Equal(t, "https://api.test.basistheory.com", platform.Descriptor().DefaultEndpoint("test"))
	require.Equal(t, DeleteMethod, platform.DeleteOperation())
	require.True(t, platform.AsksForUpdates())
	require.False(t, platform.Descriptor().RequiresBinding)

	hs, ok := Of(models.CustodianHyperSwitch)
	require.True(t, ok)
	require.False(t, hs.Bound())
	require.True(t, hs.Reaches(models.RailNMI))
	require.Equal(t, CaptureSession, hs.Descriptor().CaptureMode)
	require.True(t, hs.Descriptor().RequiresCustomerRef)
	require.True(t, hs.Descriptor().SupportsCustomerInitiatedCollection)
	require.False(t, hs.Descriptor().SupportsRecurringVerification)
	require.False(t, hs.Descriptor().Hosted)
	require.False(t, hs.Descriptor().PortableAcrossPSPs)
	require.Equal(t, DeleteMethod, hs.DeleteOperation())
	require.False(t, hs.AsksForUpdates())
	require.True(t, hs.Descriptor().RequiresBinding)
}

func TestCustodianRegistryLookupsAndAs(t *testing.T) {
	bt := fakeBT{StaticAdapter: StaticAdapterFor(models.CustodianBasisTheory)}
	reg := NewRegistry(
		StaticAdapterFor(models.CustodianNMI),
		StaticAdapterFor(models.CustodianStripe),
		bt,
		StaticAdapterFor(models.CustodianHyperSwitch),
		StaticAdapterFor(models.CustodianPlatform),
	)
	require.Len(t, reg.All(), 5)

	found, ok := reg.LookupByWebhookSource(models.EventSourceBasisTheory)
	require.True(t, ok)
	require.Equal(t, models.CustodianBasisTheory, found.Kind())
	require.Equal(t, string(models.EventSourceBasisTheory), reg.CanonicalWebhookSource("basistheory"))
	require.Equal(t, string(models.EventSourceBasisTheory), reg.CanonicalWebhookSource("basis_theory"))
	require.Equal(t, "stripe", reg.CanonicalWebhookSource("stripe"))

	_, ok = reg.LookupByWebhookSource(models.RailStripe.EventSource())
	require.False(t, ok)

	capVal, ok := As[webhookCap](reg, " BASIS_THEORY ")
	require.True(t, ok)
	require.Equal(t, models.EventSourceBasisTheory, capVal.Source())

	_, ok = As[webhookCap](reg, models.CustodianPlatform)
	require.False(t, ok)
}
