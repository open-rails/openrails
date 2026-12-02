package paymentpage

import (
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// Framing scopes the embedded payment page to the origins
// its merchant registered. The resource ID only picks
// which registered origins may frame the page. A lookup that fails frames
// nothing.
func (s *Store) Framing(settings db.MerchantConfig) Framing {
	return func(r *http.Request) []string {
		if r.Method != http.MethodGet || s == nil || s.db == nil || settings == nil {
			return nil
		}
		raw, ok := strings.CutPrefix(r.URL.Path, PagePrefix)
		if !ok {
			return nil
		}
		ctx := r.Context()
		var mids []uuid.UUID
		var err error
		if id, parseErr := billing.ParseInvoiceID(raw); parseErr == nil && !id.IsZero() {
			mids, err = s.db.GenDirectory().ResolveEmbeddedPayURLMerchant(ctx, id.UUID())
		} else if id, parseErr := billing.ParseCheckoutSessionID(raw); parseErr == nil && !id.IsZero() {
			mids, err = s.db.GenDirectory().ResolveEmbeddedCheckoutPayURLMerchant(ctx, id.UUID())
		}
		if err != nil {
			s.Log.WarnContext(ctx, "payment page: cannot resolve an embedded page's merchant", logx.Err(err))
			return nil
		}
		if len(mids) != 1 {
			return nil
		}
		mid := billing.MerchantID(mids[0])
		_, doc, err := settings.MerchantSettings(merchant.WithID(ctx, mid), mid)
		if err != nil {
			s.Log.WarnContext(ctx, "payment page: cannot read the merchant's embed origins", logx.Err(err), "merchant_id", mid.String())
			return nil
		}
		return merchantconfig.EmbedOrigins(doc)
	}
}
