package pspimport

import (
	"errors"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
)

// ErrCredentialsRejected is the provider refusing the PSP's credentials: an
// NMI v5 401/403 or Query API authentication error, a Stripe 401/403, a
// DataLink 401/403 or authentication failure.
var ErrCredentialsRejected = errors.New("the provider rejected the PSP's credentials")

// rejected reports whether err is a provider refusing the credentials on rail.
func (im *Importer) rejected(rail string, err error) bool {
	if errors.Is(err, ErrCredentialsRejected) {
		return true
	}
	if provider, ok := rails.As[rails.ImportSourceProvider](im.Rails, models.Rail(rail)); ok {
		return provider.IsCredentialsRejected(err)
	}
	return false
}
