package paymentpage

import (
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/logx"
)

// PageMerchant resolves the merchant and framing mode for a pay page's headers.
// The resource ID grants no access to the payment API.
func (s *Store) PageMerchant(r *http.Request) (billing.MerchantID, bool) {
	raw, ok := strings.CutPrefix(r.URL.Path, PagePrefix)
	if !ok || r.Method != http.MethodGet {
		return billing.MerchantID{}, false
	}
	ctx := r.Context()
	if id, err := billing.ParseInvoiceID(raw); err == nil && !id.IsZero() {
		rows, err := s.db.GenDirectory().ResolveInvoicePayPage(ctx, id.UUID())
		if err != nil {
			s.Log.WarnContext(ctx, "payment page: cannot resolve the invoice's merchant", logx.Err(err))
		} else if len(rows) == 1 {
			return billing.MerchantID(rows[0].MerchantID), rows[0].Embedded != nil && *rows[0].Embedded
		}
	} else if id, err := billing.ParseCheckoutSessionID(raw); err == nil && !id.IsZero() {
		rows, err := s.db.GenDirectory().ResolveCheckoutPayPage(ctx, id.UUID())
		if err != nil {
			s.Log.WarnContext(ctx, "payment page: cannot resolve the checkout session's merchant", logx.Err(err))
		} else if len(rows) == 1 {
			return billing.MerchantID(rows[0].MerchantID), rows[0].Embedded != nil && *rows[0].Embedded
		}
	}
	return billing.MerchantID{}, false
}
