package billingimport

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// bookNames is what a book's subscriptions name, read for all of them at
// once before any lands.
type bookNames struct {
	// prices are the storage ids of the prices named, by public id.
	prices map[string]uuid.UUID
	// methods are the stored instruments the book names but does not
	// declare, by paymentMethodKey.
	methods map[string]gen.ListPaymentMethodsByPSPRailRefsRow
	// subscriptions are the rows the book's provider ids already name.
	subscriptions map[subKey]gen.BillingSubscription
}

func paymentMethodKey(psp uuid.UUID, rail, custRef, methodRef string) string {
	return psp.String() + "\x1f" + rail + "\x1f" + custRef + "\x1f" + methodRef
}

// readSubscriptionNames reads what subs name. A row whose PSP does not
// resolve is left to the import, which refuses it in its turn; declared
// reports an instrument the book itself declares.
func readSubscriptionNames(ctx context.Context, q *gen.Queries, merchant uuid.UUID, psps *pspResolver, subs []DeclaredSubscription, declared func(uuid.UUID, *PaymentMethodRef) bool) (bookNames, error) {
	names := bookNames{prices: map[string]uuid.UUID{}, methods: map[string]gen.ListPaymentMethodsByPSPRailRefsRow{}}
	var prices []string
	var keys []subKey
	methods := map[uuid.UUID]*gen.ListPaymentMethodsByPSPRailRefsParams{}
	asked := map[string]bool{}
	for _, s := range subs {
		if !s.Price.IsZero() && !asked[s.Price.String()] {
			asked[s.Price.String()] = true
			prices = append(prices, s.Price.String())
		}
		psp, err := psps.resolve(s.PSP, string(s.Rail), "")
		if err != nil {
			continue
		}
		keys = append(keys, subKey{psp, string(s.Rail), s.RailSubscriptionID})
		m := s.PaymentMethod
		if m == nil || declared(psp, m) {
			continue
		}
		key := paymentMethodKey(psp, string(m.Rail), m.RailCustomerRef, m.RailMethodRef)
		if asked[key] {
			continue
		}
		asked[key] = true
		arg := methods[psp]
		if arg == nil {
			arg = &gen.ListPaymentMethodsByPSPRailRefsParams{MerchantID: merchant, PspID: psp}
			methods[psp] = arg
		}
		arg.Rails, arg.CustomerRefs, arg.MethodRefs = append(arg.Rails, string(m.Rail)), append(arg.CustomerRefs, m.RailCustomerRef), append(arg.MethodRefs, m.RailMethodRef)
	}
	if len(prices) > 0 {
		rows, err := q.ListPriceStorageIDs(ctx, gen.ListPriceStorageIDsParams{MerchantID: merchant, Ids: prices})
		if err != nil {
			return names, fmt.Errorf("resolve the book's prices: %w", err)
		}
		for _, r := range rows {
			names.prices[r.PublicID] = r.ID
		}
	}
	for _, psp := range slices.SortedFunc(maps.Keys(methods), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) }) {
		rows, err := q.ListPaymentMethodsByPSPRailRefs(ctx, *methods[psp])
		if err != nil {
			return names, fmt.Errorf("resolve the book's payment method refs: %w", err)
		}
		for _, r := range rows {
			names.methods[paymentMethodKey(psp, r.AskedRail, r.AskedCustomerRef, r.AskedMethodRef)] = r
		}
	}
	var err error
	if names.subscriptions, err = subscriptionsByRef(ctx, q, merchant, keys); err != nil {
		return names, fmt.Errorf("read the book's subscriptions: %w", err)
	}
	return names, nil
}
