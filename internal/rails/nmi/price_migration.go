package nmi

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	migrationBlockedRailUserAction     = "rail_requires_user_action"
	migrationBlockedNMIScheduleMissing = "nmi_schedule_missing"
	migrationBlockedNMINamedPlan       = "nmi_named_plan"
	migrationBlockedNMIPaymentsUnknown = "nmi_plan_payments_unknown"
)

var _ rails.PriceMigrationPusher = (*Rail)(nil)

// PushPriceMigration pushes a price migration move to a gateway-native NMI
// recurring schedule by updating plan_amount while preserving plan_payments
// and read-back verifying the flip took.
func (r *Rail) PushPriceMigration(ctx context.Context, _ rails.PSPTarget, req rails.PriceMigrationPushRequest) error {
	return pushNMIPlanAmount(ctx, r.armer(), req.Subscription, req.TargetCurrency, req.TargetAmountNative)
}

// NMIPlanPusher pushes a migration's move to an NMI gateway schedule.
type NMIPlanPusher struct {
	resolver NMIClientResolver
}

// NewNMIPlanPusher builds the pusher over the merchant's NMI client resolver.
func NewNMIPlanPusher(resolver NMIClientResolver) *NMIPlanPusher {
	return &NMIPlanPusher{resolver: resolver}
}

// PushPlanAmount sets the remote record's plan_amount to amountNative,
// preserving plan_payments and read-back verifying convergence.
func (p *NMIPlanPusher) PushPlanAmount(ctx context.Context, sub *models.Subscription, currency string, amountNative int64) error {
	return pushNMIPlanAmount(ctx, p.resolver, sub, currency, amountNative)
}

func pushNMIPlanAmount(ctx context.Context, resolver NMIClientResolver, sub *models.Subscription, currency string, amountNative int64) error {
	if sub == nil {
		return fmt.Errorf("nmi push: subscription is nil")
	}
	if resolver == nil {
		return fmt.Errorf("nmi push: nmi client resolver is not configured")
	}
	client, ok, err := resolver.ResolveNMIClient(ctx, sub.MerchantID, &sub.PspID)
	if err != nil {
		return fmt.Errorf("nmi push: resolve client: %w", err)
	}
	if !ok || client == nil {
		return &rails.PriceMigrationBlockedError{Reason: migrationBlockedRailUserAction, Detail: "the merchant declares no armable nmi account"}
	}
	accountMerchant, accountPSP := client.AccountIdentity()
	if accountMerchant != sub.MerchantID || accountPSP != sub.PspID {
		return &rails.PriceMigrationBlockedError{Reason: migrationBlockedRailUserAction, Detail: "the nmi reader is armed for another account"}
	}
	railID := strings.TrimSpace(sub.RailSubscriptionID)
	if railID == "" {
		return fmt.Errorf("nmi push: subscription missing nmi reference")
	}
	cents, err := moneyutil.NativeToRailMinorExact(currency, amountNative)
	if err != nil {
		return fmt.Errorf("nmi push: %w", err)
	}

	remote, found, err := client.GetSubscription(ctx, railID)
	if err != nil {
		return fmt.Errorf("nmi push: read %s: %w", railID, err)
	}
	if !found || remote.ID != railID {
		return &rails.PriceMigrationBlockedError{Reason: migrationBlockedNMIScheduleMissing, Detail: fmt.Sprintf("nmi has no schedule %s", railID)}
	}
	if remote.NamedPlan() {
		return &rails.PriceMigrationBlockedError{Reason: migrationBlockedNMINamedPlan, Detail: fmt.Sprintf("schedule %s is on plan %q", railID, remote.Plan.ID)}
	}
	planPayments := -1
	if remote.Plan != nil {
		if n, err := strconv.Atoi(strings.TrimSpace(remote.Plan.PlanPayments)); err == nil {
			planPayments = n
		}
	}
	if planPayments < 0 {
		return &rails.PriceMigrationBlockedError{Reason: migrationBlockedNMIPaymentsUnknown, Detail: fmt.Sprintf("schedule %s", railID)}
	}

	wireAmount, err := nmiint.WireAmount(cents, currency)
	if err != nil {
		return err
	}
	if _, err := client.UpdateRecurringSubscription(ctx, railID, wireAmount, planPayments); err != nil {
		return fmt.Errorf("nmi push: update %s: %w", railID, err)
	}

	after, found, err := client.GetSubscription(ctx, railID)
	if err != nil {
		return fmt.Errorf("nmi push: verify %s: %w", railID, err)
	}
	if !found || after.ID != railID {
		return fmt.Errorf("nmi push: exact subscription %s vanished during update", railID)
	}
	gotCents, err := nmiint.SubscriptionAmountMinor(after, currency)
	if err != nil {
		return fmt.Errorf("nmi push: verify %s: %w", railID, err)
	}
	if gotCents != cents {
		return fmt.Errorf("nmi push: update did not converge: remote amount %s, want %s", moneyutil.FormatRailMinor(gotCents, currency), moneyutil.FormatRailMinor(cents, currency))
	}
	return nil
}
