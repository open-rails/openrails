package nmi

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/railresolve"
)

type panicTransport struct {
	calls atomic.Int32
}

func (p *panicTransport) RoundTrip(*http.Request) (*http.Response, error) {
	p.calls.Add(1)
	panic("unexpected outbound HTTP call for archived PSP")
}

type stubSecretReader struct{}

func (stubSecretReader) Get(context.Context, billing.MerchantID, string) (merchants.Secret, error) {
	return merchants.Secret{Value: "nmi_secret_key"}, nil
}

func TestNMIFactoryRefusesArchivedPSP(t *testing.T) {
	transport := &panicTransport{}
	factory := &NMIFactory{Transport: transport}
	mid := billing.MerchantID(uuid.New())
	scope := merchants.PSPScope{
		ID:          uuid.New(),
		Key:         "nmi-arch",
		Rail:        "nmi",
		Environment: "test",
		AccountID:   "gw_arch_1",
		Declared:    true,
		Archived:    true,
	}

	_, err := factory.Settings(t.Context(), stubSecretReader{}, mid, scope)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)

	_, err = factory.Client(t.Context(), stubSecretReader{}, mid, scope)
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)

	_, err = factory.ClientFor(t.Context(), mid, scope, &config.NMIProviderSettings{
		SecurityKey: "nmi_secret_key",
		Environment: "test",
	})
	require.ErrorIs(t, err, railresolve.ErrPSPArchived)
	require.ErrorIs(t, err, railresolve.ErrRailNotArmed)
	require.Zero(t, transport.calls.Load())
}
