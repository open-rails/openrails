package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

// An incident action re-reads at the PSP what it acts on before it sends
// anything: the charge it refunds, the schedule it stops.

// ErrUnreadable is a PSP whose rail OpenRails cannot re-read the record on.
var ErrUnreadable = errors.New("this PSP's records cannot be read back one at a time")

// ChargeStanding is what a PSP says now of one of its charges.
type ChargeStanding struct {
	// Settled: it holds the charge, approved.
	Settled bool
	// Reversed: refunded, voided or charged back there, wholly or in part.
	Reversed bool
}

// ReadCharge reads charge transactionID, made at paidAt, at psp now.
func (b MerchantFetcherBuilder) ReadCharge(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, transactionID string, paidAt time.Time) (ChargeStanding, error) {
	armed, provider, arming := b.ArmPSP(ctx, mid, psp)
	if arming != PSPArmed {
		return ChargeStanding{}, fmt.Errorf("read charge %s: its PSP is not armed", transactionID)
	}
	switch provider {
	case ProviderNMI:
		client, _ := NMIReader(armed)
		if client == nil {
			return ChargeStanding{}, ErrUnreadable
		}
		txns, err := client.TransactionsByID(ctx, []string{transactionID})
		if err != nil {
			return ChargeStanding{}, err
		}
		t, ok := txns[transactionID]
		if !ok {
			return ChargeStanding{}, nil
		}
		sale, approved := t.Authorization()
		out := ChargeStanding{Settled: approved && sale.Succeeded(), Reversed: t.Reversed()}
		if out.Settled && !out.Reversed {
			// A refund is a transaction of its own, naming the sale.
			refunds, err := client.ReadRefundTransactions(ctx, transactionID, paidAt)
			if err != nil {
				return ChargeStanding{}, err
			}
			out.Reversed = len(refunds) > 0
		}
		return out, nil
	case ProviderStripe:
		f, ok := unkeyed(armed.Fetchers[ProviderStripe]).(*StripeFetcher)
		if !ok {
			return ChargeStanding{}, ErrUnreadable
		}
		return f.readCharge(ctx, transactionID)
	}
	return ChargeStanding{}, ErrUnreadable
}

// ScheduleLive reports whether sub's provider still bills its schedule.
func (b MerchantFetcherBuilder) ScheduleLive(ctx context.Context, mid billing.MerchantID, sub *models.Subscription) (bool, error) {
	armed, provider, arming := b.ArmPSP(ctx, mid, sub.PspID)
	if arming != PSPArmed {
		return false, fmt.Errorf("read schedule %s: its PSP is not armed", sub.RailSubscriptionID)
	}
	prober := armed.Probers[provider]
	if prober == nil {
		return false, ErrUnreadable
	}
	snap, err := prober.ProbeSubscription(ctx, ProbeSubject{LocalID: sub.ID, RailSubscriptionID: sub.RailSubscriptionID})
	if err != nil {
		return false, err
	}
	for _, r := range snap.Subscriptions {
		if r.RailSubscriptionID == sub.RailSubscriptionID {
			return true, nil
		}
	}
	return false, nil
}

func unkeyed(f RailFetcher) RailFetcher {
	if k, ok := f.(keyedFetcher); ok {
		return k.RailFetcher
	}
	return f
}

// readCharge reads a charge (ch_), or a payment intent's latest one (pi_).
func (f *StripeFetcher) readCharge(ctx context.Context, id string) (ChargeStanding, error) {
	if strings.HasPrefix(id, "pi_") {
		body, found, err := f.StripeGet(ctx, "/v1/payment_intents/"+url.PathEscape(id))
		if err != nil || !found {
			return ChargeStanding{}, err
		}
		var pi struct {
			LatestCharge json.RawMessage `json:"latest_charge"`
		}
		if err := json.Unmarshal(body, &pi); err != nil {
			return ChargeStanding{}, fmt.Errorf("stripe payment intent %s: %w", id, err)
		}
		if id = rawStripeID(pi.LatestCharge); id == "" {
			return ChargeStanding{}, nil
		}
	}
	body, found, err := f.StripeGet(ctx, "/v1/charges/"+url.PathEscape(id))
	if err != nil || !found {
		return ChargeStanding{}, err
	}
	var ch struct {
		Status         string `json:"status"`
		Paid           bool   `json:"paid"`
		Refunded       bool   `json:"refunded"`
		AmountRefunded int64  `json:"amount_refunded"`
		Disputed       bool   `json:"disputed"`
	}
	if err := json.Unmarshal(body, &ch); err != nil {
		return ChargeStanding{}, fmt.Errorf("stripe charge %s: %w", id, err)
	}
	return ChargeStanding{Settled: ch.Status == "succeeded" && ch.Paid, Reversed: ch.Refunded || ch.AmountRefunded > 0 || ch.Disputed}, nil
}

// rawStripeID is an expandable field's id: a string, or an object's id.
func rawStripeID(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.ID
}
