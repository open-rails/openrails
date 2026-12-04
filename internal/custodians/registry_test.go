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

	// Verify exact protocol, bound, reaches, delete operation, and update semantics.
	nmi, ok := Of(models.CustodianNMI)
	require.True(t, ok)
	require.True(t, nmi.Bound())
	require.True(t, nmi.Reaches(models.RailNMI))
	require.False(t, nmi.Reaches(models.RailStripe))
	require.Equal(t, ProtocolPSP, nmi.Protocol())
	require.Equal(t, DeleteNMIVault, nmi.DeleteOperation())
	require.False(t, nmi.AsksForUpdates())
	require.False(t, nmi.Descriptor().RequiresBinding)

	stripe, ok := Of(models.CustodianStripe)
	require.True(t, ok)
	require.True(t, stripe.Bound())
	require.True(t, stripe.Reaches(models.RailStripe))
	require.Equal(t, ProtocolPSP, stripe.Protocol())
	require.Equal(t, "", stripe.DeleteOperation())
	require.False(t, stripe.Descriptor().RequiresBinding)

	bt, ok := Of(models.CustodianBasisTheory)
	require.True(t, ok)
	require.False(t, bt.Bound())
	require.True(t, bt.Reaches(models.RailNMI))
	require.Equal(t, ProtocolBasisTheory, bt.Protocol())
	require.Equal(t, DeletePlatformMethod, bt.DeleteOperation())
	require.True(t, bt.AsksForUpdates())
	require.False(t, bt.Descriptor().RequiresBinding)

	platform, ok := Of(models.CustodianPlatform)
	require.True(t, ok)
	require.False(t, platform.Bound())
	require.True(t, platform.Reaches(models.RailNMI))
	require.Equal(t, ProtocolBasisTheory, platform.Protocol())
	require.Equal(t, DeletePlatformMethod, platform.DeleteOperation())
	require.True(t, platform.AsksForUpdates())
	require.False(t, platform.Descriptor().RequiresBinding)

	hs, ok := Of(models.CustodianHyperSwitch)
	require.True(t, ok)
	require.False(t, hs.Bound())
	require.True(t, hs.Reaches(models.RailNMI))
	require.Equal(t, ProtocolHyperSwitch, hs.Protocol())
	require.Equal(t, DeleteHyperSwitchMethod, hs.DeleteOperation())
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

	_, ok = reg.LookupByWebhookSource(models.RailStripe.EventSource())
	require.False(t, ok)

	capVal, ok := As[webhookCap](reg, " BASIS_THEORY ")
	require.True(t, ok)
	require.Equal(t, models.EventSourceBasisTheory, capVal.Source())

	_, ok = As[webhookCap](reg, models.CustodianPlatform)
	require.False(t, ok)
}
