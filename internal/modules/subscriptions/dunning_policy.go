package subscriptions

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// DunningPolicy is the merchant's current dunning schedule, read on the
// caller's merchant-scoped handle. No case keeps a policy of its own: an open
// case follows a policy edit from its next scheduled step.
func DunningPolicy(ctx context.Context, d *db.DB) (collection.Policy, error) {
	policy, _, err := DunningPolicyAndTimezone(ctx, d)
	return policy, err
}

// DunningPolicyAndTimezone returns the merchant's current dunning policy and
// configured accounting timezone in one config read.
func DunningPolicyAndTimezone(ctx context.Context, d *db.DB) (collection.Policy, string, error) {
	cfg, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return collection.Policy{}, "", fmt.Errorf("load dunning policy: %w", err)
	}
	policy, err := collection.PolicyOf(cfg.DunningPolicy)
	if err != nil {
		return collection.Policy{}, "", err
	}
	return policy, cfg.AccountingTimezone, nil
}

// ResolveCustomerTimezone determines the customer's local banking timezone
// from payment method billing details, customer tax address, and saved default
// address, falling back to merchantTimezone and UTC.
func ResolveCustomerTimezone(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, paymentMethodID *uuid.UUID, merchantTimezone string) (string, error) {
	if q == nil || merchantID == uuid.Nil || customerID == uuid.Nil {
		_, zone := collection.ResolveLocation(nil, merchantTimezone)
		return zone, nil
	}
	var inputs []collection.LocationInput
	hints, err := q.ListCustomerLocationHints(ctx, gen.ListCustomerLocationHintsParams{
		MerchantID:  merchantID,
		CustomerIds: []uuid.UUID{customerID},
	})
	if err != nil {
		return "", fmt.Errorf("load customer location hints for %s: %w", customerID, err)
	}
	var hint *gen.ListCustomerLocationHintsRow
	if len(hints) > 0 {
		hint = &hints[0]
	}
	if paymentMethodID != nil && *paymentMethodID != uuid.Nil {
		if hint != nil && hint.DefaultPaymentMethodID != nil && *hint.DefaultPaymentMethodID == *paymentMethodID {
			if loc, ok := collection.LocationInputFromBillingDetails(hint.DefaultPmBillingDetails); ok {
				inputs = append(inputs, loc)
			}
		} else {
			pms, perr := q.ListPaymentMethodBillingDetailsByIDs(ctx, gen.ListPaymentMethodBillingDetailsByIDsParams{
				MerchantID: merchantID,
				Ids:        []uuid.UUID{*paymentMethodID},
			})
			if perr != nil {
				return "", fmt.Errorf("load payment method billing details for %s: %w", *paymentMethodID, perr)
			}
			if len(pms) > 0 {
				if loc, ok := collection.LocationInputFromBillingDetails(pms[0].BillingDetails); ok {
					inputs = append(inputs, loc)
				}
			}
		}
	}
	if hint != nil {
		if paymentMethodID == nil || hint.DefaultPaymentMethodID == nil || *hint.DefaultPaymentMethodID != *paymentMethodID {
			if loc, ok := collection.LocationInputFromBillingDetails(hint.DefaultPmBillingDetails); ok {
				inputs = append(inputs, loc)
			}
		}
		if loc, ok := collection.LocationInputFromAddressJSON(hint.CustomerTaxAddress); ok {
			inputs = append(inputs, loc)
		}
		if loc, ok := collection.LocationInputFromAddressJSON(hint.CustomerDefaultAddress); ok {
			inputs = append(inputs, loc)
		}
	}
	_, zone := collection.ResolveLocation(inputs, merchantTimezone)
	return zone, nil
}

// ResumedAttemptsPerDay is the merchant's daily budget of resumed dunning
// attempts, read on the caller's merchant-scoped handle.
func ResumedAttemptsPerDay(ctx context.Context, d *db.DB) (int, error) {
	cfg, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		return 0, fmt.Errorf("load resumed attempts budget: %w", err)
	}
	if cfg.ResumedAttemptsPerDay == nil {
		return collection.DefaultResumedAttemptsPerDay, nil
	}
	return *cfg.ResumedAttemptsPerDay, nil
}
