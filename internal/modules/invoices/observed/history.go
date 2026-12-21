package observed

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// SourceHistory is the bill identity of a provider charge no accepted
// schedule cycle holds: one bill per provider transaction.
const SourceHistory = "provider_pre_schedule"

// SourceCustomerPayment identifies the purchase bill of a standalone receipt.
const SourceCustomerPayment = "import_payment"

// ReasonSchedulePaused is the unproven-schedule finding reason recorded when a
// provider holds a live subscription's schedule paused (no future cycle can be
// anchored while paused, while pre-pause receipts land as settled history).
const ReasonSchedulePaused = "the provider's schedule is paused"

// ReasonScheduleVersionUnproven is the error text recorded on a
// pull.bill.unresolved incident when no accepted schedule version matches the
// provider receipt.
const ReasonScheduleVersionUnproven = "provider receipt cannot prove exactly one accepted schedule version"

// History is where a provider receipt outside every accepted cycle belongs.
// A zero History leaves the receipt to ScheduleBill.
type History struct {
	// Bill is the settled bill of an approved charge, ready to record.
	Bill *Bill
	// Skip: a decline there moves no money, or the charge is already a
	// payment of another invoice.
	Skip bool
}

// HistoricalBill places an NMI or CCBill receipt made before the
// subscription's first accepted terms, on a terminal subscription that has
// none, or on an unaccepted subscription whose provider record is already
// confirmed ended (e.g. a cancel held under readonly posture) or paused. A
// recurring charge pays the cycle it starts, so the bill covers one accepted
// cadence from the charge (the price's, without a schedule) on the
// subscription's price, at the provider's amount. It binds no cycle, so it
// renews nothing, grants nothing and infers no schedule. A live unpaused
// subscription without an accepted schedule stays with ScheduleBill. Call it
// on a locked subscription in the caller's transaction.
func HistoricalBill(ctx context.Context, d *db.DB, sub *models.Subscription, receipt ScheduleReceipt) (History, error) {
	// Stripe's history is its finalized invoices; only schedule rails' charges
	// stand on their own.
	if sub == nil || receipt.TransactionID == "" || receipt.OccurredAt.IsZero() || sub.CollectionPolicy == models.CollectionPolicyEngine || sub.RailSubscriptionID == "" ||
		sub.Rail != models.RailNMI && sub.Rail != models.RailCCBill {
		return History{}, nil
	}
	q := d.Gen(ctx)
	// A recorded history bill replays as its invoice records it; a charge a
	// cycle's invoice holds is ScheduleBill's.
	if receipt.Approved {
		invoice, ok, err := receiptInvoice(ctx, q, sub, receipt.TransactionID)
		switch source := models.DerefStr(invoice.SourceKind); {
		case err != nil || ok && source == SourceCycle:
			return History{}, err
		case ok && source == SourceHistory:
			bill, err := recorded(ctx, q, invoice)
			return History{Bill: &bill}, err
		}
	} else if _, ok, err := declineInvoice(ctx, q, sub, receipt.TransactionID); err != nil || ok {
		return History{}, err
	}
	if sub.PriceID == uuid.Nil {
		if sub.Status.Live() {
			// A live one's renewal is the provider's to state (ScheduleBill).
			return History{}, nil
		}
		return History{}, ErrPriceUnknown
	}
	at := receipt.OccurredAt.UTC().Truncate(time.Microsecond)
	price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: sub.MerchantID, ID: sub.PriceID})
	if err != nil {
		return History{}, err
	}
	versions, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{MerchantID: sub.MerchantID, SubscriptionIds: []uuid.UUID{sub.ID}})
	if err != nil {
		return History{}, err
	}
	sortTermsVersions(versions)
	var hours, months int
	if len(versions) > 0 {
		first := versions[0]
		if !receipt.outsideCycle && !at.Truncate(24*time.Hour).Before(first.FromDueAt.UTC().Truncate(24*time.Hour)) {
			return History{}, nil
		}
		// Before treating a receipt earlier than first.FromDueAt as pre-schedule
		// history, check whether an open cycle invoice already holds its window
		// or whether it is a live lead-cycle renewal/decline (e.g. NMI's schedule
		// read advanced terms_due_at ahead of the current cycle's transaction pull).
		if !receipt.outsideCycle && sub.Status.Live() && !receipt.HistoryOnly {
			if ok, err := hasOpenCycleInvoiceInWindow(ctx, q, sub, receipt); err != nil {
				return History{}, err
			} else if ok {
				return History{}, nil
			}
			if _, ok, err := leadCycleForReceipt(ctx, q, sub, first, receipt); err != nil {
				return History{}, err
			} else if ok {
				return History{}, nil
			}
		}
		cadence := first
		if receipt.outsideCycle {
			for _, version := range versions[1:] {
				if version.FromDueAt.After(at) {
					break
				}
				cadence = version
			}
		}
		hours, months = int(cadence.CadenceHours), int(cadence.CadenceMonths)
	} else {
		noLiveSchedule := sub.Status == models.StatusEnded || receipt.HistoryOnly || receipt.outsideCycle
		if !noLiveSchedule {
			noLiveSchedule, err = q.HasNoLiveProviderSchedule(ctx, gen.HasNoLiveProviderScheduleParams{
				MerchantID: sub.MerchantID, SubscriptionID: sub.ID, PausedReason: ReasonSchedulePaused,
			})
			if err != nil {
				return History{}, err
			}
		}
		if !noLiveSchedule {
			return History{}, nil
		}
		accepted, err := models.PriceFromGen(price)
		if err != nil {
			return History{}, err
		}
		if h := accepted.ProviderBillingInterval(); h != nil {
			hours = *h
		}
		if m := accepted.ProviderBillingMonths(); m != nil {
			months = *m
		}
		if !validCadence(hours, months) {
			return History{}, nil
		}
	}
	if !receipt.Approved {
		return History{Skip: true}, nil
	}
	currency := moneyutil.NormalizeCurrency(receipt.Currency)
	if receipt.Amount <= 0 || price.Currency == nil || currency != *price.Currency {
		return History{}, nil
	}
	rail := string(sub.Rail)
	if existing, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: sub.MerchantID, PspID: &sub.PspID,
		Channel: string(models.ChannelRail), Rail: &rail, TransactionID: receipt.TransactionID}); err == nil {
		if existing.CustomerID != sub.CustomerID || existing.Amount != receipt.Amount || existing.Currency != currency || existing.SubscriptionID != nil && *existing.SubscriptionID != sub.ID {
			return History{}, ErrConflict
		}
		if existing.SubscriptionID != nil || !receipt.ScheduleProven {
			return History{Skip: true}, nil
		}
	} else if !db.IsNotFound(err) {
		return History{}, err
	}
	description := "Subscription"
	if product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: sub.MerchantID, ID: price.ProductID}); err == nil && strings.TrimSpace(product.DisplayName) != "" {
		description = product.DisplayName
	} else if err != nil && !db.IsNotFound(err) {
		return History{}, err
	}
	// A receipt is the initial bill only on its start's day. One of a
	// subscription no read has dated, or before its start, may be the
	// initial: its kind is unknown.
	kind, day := "renewal", at.Truncate(24*time.Hour)
	switch {
	case sub.StartedAt == nil || day.Before(sub.StartedAt.UTC().Truncate(24*time.Hour)):
		kind = KindUnknown
	case day.Equal(sub.StartedAt.UTC().Truncate(24 * time.Hour)):
		kind = "initial"
	}
	seats := int64(1)
	if sub.Quantity != nil && *sub.Quantity > 0 {
		seats = int64(*sub.Quantity)
	}
	var interval *int
	if hours > 0 {
		interval = &hours
	}
	bill := Bill{PSPID: sub.PspID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID, Owner: string(sub.CollectionPolicy), Kind: kind,
		SourceKind: SourceHistory, SourceKey: receipt.TransactionID, ProviderReference: sub.RailSubscriptionID, Currency: currency, Total: receipt.Amount,
		PeriodStart: at, PeriodEnd: scheduleBoundary(at, hours, months, 1), DueAt: at,
		Lines: []Line{{PriceID: &price.ID, ProductID: &price.ProductID, Description: description, Quantity: sub.Quantity, UnitAmount: receipt.Amount / seats,
			Amount: receipt.Amount, BillingIntervalHours: interval, AccessDurationHours: sub.AccessDurationHoursSnapshot, ProviderAccessDefault: sub.ProviderAccessDefaultSnapshot}}}
	return History{Bill: &bill}, nil
}
