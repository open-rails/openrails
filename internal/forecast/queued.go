package forecast

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// chargeTypes are the rail-independent operations that take a customer's money.
var chargeTypes = append([]string{payments.TypeCardSale, subscriptions.TypeInitialMembership}, intents.RebillTypes()...)

func isChargeIntent(in gen.BillingProviderIntent) bool {
	return slices.Contains(chargeTypes, in.IntentType) ||
		(in.IntentType == intents.TypeTierChange && in.Rail == string(models.RailNMI))
}

// Blockers are the merchant's controls c that hold in (intents.MerchantHolds),
// each its blocker; disagreeing replicas hold it as readonly writes do.
func Blockers(ctx context.Context, in gen.BillingProviderIntent, c controls.Controls) []billing.PendingActionBlocker {
	var held []string
	for _, h := range intents.MerchantHolds(ctx, in, c) {
		if h.Type == incidents.ReplicasDisagree {
			held = append(held, incidents.ControlReadonly)
			continue
		}
		held = append(held, h.Subject)
	}
	return blockersOf(held)
}

// blockersOf are the merchant's held controls (incidents.Control*) on the
// wire.
func blockersOf(held []string) []billing.PendingActionBlocker {
	out := []billing.PendingActionBlocker{}
	for _, control := range held {
		switch control {
		case incidents.ControlReadonly:
			out = append(out, billing.BlockerReadonly)
		case incidents.ControlLimited:
			out = append(out, billing.BlockerLimited)
		case incidents.ControlRebills:
			out = append(out, billing.BlockerRebillsHeld)
		case incidents.ControlDisarmed:
			out = append(out, billing.BlockerDestructiveDisarmed)
		}
	}
	return out
}

// queuedItem is the forecast item of the queued operation in under the
// merchant's controls c, read through d: what it moves, whose, and the
// controls that hold it.
func queuedItem(ctx context.Context, d *db.DB, in gen.BillingProviderIntent, c controls.Controls) (billing.ForecastItem, error) {
	view := intents.View(in)
	item := billing.ForecastItem{Category: billing.ForecastProviderWrite, SubscriptionID: view.SubscriptionID, PSPID: view.PSPID, Intent: &view.ID,
		Blockers: Blockers(ctx, in, c)}
	if isChargeIntent(in) {
		item.Category = billing.ForecastCharge
	}
	if in.SubscriptionID != nil {
		row, err := d.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: in.MerchantID, ID: *in.SubscriptionID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return item, err
		}
		if err == nil {
			customer := billing.CustomerID(row.CustomerID)
			item.CustomerID = &customer
		}
	}
	t, err := termsOf(ctx, d, in)
	if err != nil {
		return item, err
	}
	if t.currency != "" {
		c := catalog.Currency(t.currency)
		amt, err := moneyutil.FormatMoney(t.amount, t.currency)
		if err != nil {
			return item, err
		}
		item.Amount, item.Currency = &amt, &c
	}
	if item.CustomerID == nil && t.customer != uuid.Nil {
		id := billing.CustomerID(t.customer)
		item.CustomerID = &id
	}
	return item, nil
}

// frozenTerms are the money an operation moves, the card it charges and the
// customer it names, as its frozen payload says.
type frozenTerms struct {
	amount   int64
	currency string
	customer uuid.UUID
	method   uuid.UUID
	// wallet is the Solana wallet a pull draws on.
	wallet string
}

// termsOf is what in's frozen payload says it moves; nothing for an
// operation that moves no money.
func termsOf(ctx context.Context, d *db.DB, in gen.BillingProviderIntent) (frozenTerms, error) {
	switch in.IntentType {
	case subscriptions.TypeManualRebill:
		p, err := subscriptions.DecodeManualRebillPayload(in)
		return frozenTerms{amount: p.Renewal.Amount, currency: p.Renewal.Currency, customer: p.Renewal.CustomerID, method: p.PaymentMethodID}, err
	case subscriptions.TypeSubscriptionCollection:
		p, err := subscriptions.DecodeSubscriptionCollectionPayload(in)
		return frozenTerms{amount: p.Renewal.Amount, currency: p.Renewal.Currency, customer: p.Renewal.CustomerID, method: p.PaymentMethodID}, err
	case intents.TypeInvoiceCollection:
		p, err := intents.DecodeInvoiceCollectionPayload(in)
		return frozenTerms{amount: p.Amount, currency: p.Currency, customer: p.CustomerID, method: p.PaymentMethodID}, err
	case intents.TypeRefund:
		p, err := intents.DecodeRefundPayload(in)
		if err != nil {
			return frozenTerms{}, err
		}
		native, err := moneyutil.RailMinorToNative(p.Currency, p.AmountCents)
		return frozenTerms{amount: native, currency: p.Currency}, err
	case solanasubs.PullType:
		// The pull charges the subscription's renewal terms as they stand.
		if in.SubscriptionID == nil || d.Pool() != nil {
			return frozenTerms{}, nil
		}
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByID(ctx, *in.SubscriptionID)
		if err != nil || sub.CurrentPeriodEndsAt == nil {
			return frozenTerms{}, nil
		}
		terms, err := subscriptions.PrepareRenewalTerms(ctx, d, sub, in.NextAttemptAt)
		if err != nil {
			return frozenTerms{}, nil
		}
		out := frozenTerms{amount: terms.Amount, currency: terms.Currency, customer: terms.CustomerID}
		if row, err := solanasubs.NewSolanaSubscriptionRepo(d).GetBySubscriptionID(ctx, sub.ID); err == nil {
			out.wallet = row.SubscriberWallet
		}
		return out, nil
	}
	return frozenTerms{}, nil
}
