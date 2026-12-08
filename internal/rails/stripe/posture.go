package stripe

import (
	"reflect"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/rails"
)

// SyncConfigPosture registers, when a merchant's configuration loads, the
// posture check of each active Stripe PSP document that changed: it replaces
// the declaration's earlier registration (a corrected account_id or a rotated
// key), and a document archived, gone or holding no key drops its own so an
// archived PSP makes zero outbound calls.
func (r *Rail) SyncConfigPosture(id billing.MerchantID, previous, current map[string]rails.PSPPostureConfig) {
	RegisterPosture(r.stripeClients(), id, previous, current)
}

// RegisterPosture updates f's Stripe posture registrations for id's changed
// PSP declarations.
func RegisterPosture(f *stripeapi.Factory, id billing.MerchantID, previous, current map[string]rails.PSPPostureConfig) {
	declaration := func(key string) string { return "stripe/" + id.String() + "/" + key }
	for key, p := range current {
		if before, ok := previous[key]; ok && reflect.DeepEqual(before, p) {
			continue
		}
		secret := strings.TrimSpace(p.Secrets["secret_key"])
		if p.Rail != models.RailStripe || secret == "" || p.Archived {
			f.DropPosture(declaration(key))
			continue
		}
		if strings.TrimSpace(p.CardVault) != "" {
			f.RegisterRawCardPosture(declaration(key), id.UUID(), p.ID, p.AccountID, secret)
		} else {
			f.RegisterPosture(declaration(key), id.UUID(), p.ID, p.AccountID, secret)
		}
	}
	for key := range previous {
		if _, ok := current[key]; !ok {
			f.DropPosture(declaration(key))
		}
	}
}

var _ rails.ConfigPostureRegistrar = (*Rail)(nil)
