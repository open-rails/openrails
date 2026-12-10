//go:build integration

package service

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
)

func TestArchivedPSPStatus(t *testing.T) {
	t.Run("pspStatus reports archived even when open_obligations > 0", func(t *testing.T) {
		svc := &Service{rt: &app.Runtime{}}
		status, reason := svc.pspStatus(billing.PSP{
			Archived:        true,
			OpenObligations: 7,
		})
		require.Equal(t, billing.PSPStatusArchived, status)
		require.Nil(t, reason)
	})
}
