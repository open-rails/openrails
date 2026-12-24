package ccbill

import (
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
)

func TestCCBillOperationID(t *testing.T) {
	id := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b")
	for _, raw := range []string{"pin_" + id.String(), " pin_" + id.String() + " "} {
		if got, ok := ccbillReservation(raw); !ok || got != id {
			t.Errorf("ccbillReservation(%q) = %v, %v; want %v", raw, got, ok, id)
		}
	}
	for _, raw := range []string{"", id.String(), "in_" + id.String(), "cat_" + id.String(), "iat_" + id.String(), "oat_" + id.String(), "pin_" + uuid.Nil.String(), "pin_not-a-uuid"} {
		if got, ok := ccbillReservation(raw); ok {
			t.Errorf("ccbillReservation(%q) = %v; want refused", raw, got)
		}
	}
}

func TestParseCCBillUpgradeSuccess(t *testing.T) {
	valid := func() CCBillUpgradeSuccessEvent {
		return CCBillUpgradeSuccessEvent{
			SubscriptionID:         "0667788990011223344",
			OriginalSubscriptionID: "0223344556677889900",
			TransactionID:          "0812233445566778810",
			FlexID:                 "critical-plus-flex",
			BilledInitialPrice:     "20.00",
			BilledRecurringPrice:   "20.00",
			BilledCurrencyCode:     rails.Stringish("840"),
			RecurringPeriod:        rails.Stringish("30"),
			Timestamp:              "2026-12-24 12:00:00",
			NextRenewalDate:        "2027-01-23",
		}
	}

	u, err := parseCCBillUpgradeSuccess(new(valid()))
	if err != nil {
		t.Fatalf("valid upgrade failed: %v", err)
	}
	if u.transactionID != "812233445566778810" || u.currency != "USD" || u.recurringDays != 30 {
		t.Fatalf("unexpected parsed upgrade: %+v", u)
	}

	// JPY with decimals must pass parsing so currency mismatch stays a retryable booking blocker.
	yen := valid()
	yen.BilledCurrencyCode = rails.Stringish("392")
	yen.BilledInitialPrice = "20.50"
	yen.BilledRecurringPrice = "20.50"
	if got, err := parseCCBillUpgradeSuccess(&yen); err != nil || got.currency != "JPY" {
		t.Fatalf("yen currency-mismatch shape failed parsing: %+v, %v", got, err)
	}

	cases := map[string]func(*CCBillUpgradeSuccessEvent){
		"missing billedInitialPrice":     func(e *CCBillUpgradeSuccessEvent) { e.BilledInitialPrice = "" },
		"invalid billedInitialPrice":     func(e *CCBillUpgradeSuccessEvent) { e.BilledInitialPrice = "abc" },
		"negative billedInitialPrice":    func(e *CCBillUpgradeSuccessEvent) { e.BilledInitialPrice = "-5.00" },
		"missing subscriptionId":         func(e *CCBillUpgradeSuccessEvent) { e.SubscriptionID = " " },
		"missing originalSubscriptionId": func(e *CCBillUpgradeSuccessEvent) { e.OriginalSubscriptionID = "" },
		"missing transactionId":          func(e *CCBillUpgradeSuccessEvent) { e.TransactionID = "" },
		"missing billedCurrencyCode":     func(e *CCBillUpgradeSuccessEvent) { e.BilledCurrencyCode = "" },
		"invalid billedCurrencyCode":     func(e *CCBillUpgradeSuccessEvent) { e.BilledCurrencyCode = "999" },
		"missing nextRenewalDate":        func(e *CCBillUpgradeSuccessEvent) { e.NextRenewalDate = "" },
		"invalid nextRenewalDate":        func(e *CCBillUpgradeSuccessEvent) { e.NextRenewalDate = "not-a-date" },
		"missing recurringPeriod":        func(e *CCBillUpgradeSuccessEvent) { e.RecurringPeriod = "" },
		"invalid recurringPeriod":        func(e *CCBillUpgradeSuccessEvent) { e.RecurringPeriod = "0" },
		"missing billedRecurringPrice":   func(e *CCBillUpgradeSuccessEvent) { e.BilledRecurringPrice = "" },
		"invalid billedRecurringPrice":   func(e *CCBillUpgradeSuccessEvent) { e.BilledRecurringPrice = "-1.00" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			ev := valid()
			mutate(&ev)
			got, err := parseCCBillUpgradeSuccess(&ev)
			if err == nil {
				t.Fatalf("expected validation error")
			}
			if !isCCBillValidationError(err) {
				t.Fatalf("expected ErrorTypeValidation, got %T: %v", err, err)
			}
			if !webhooks.IsWebhookErrorNonRetryable(wrapCCBillWebhookErrorForRetry(err)) {
				t.Fatalf("expected non-retryable classification for %v", err)
			}
			if ev.TransactionID != "" && got.transactionID != "812233445566778810" {
				t.Fatalf("transactionID lost on validation error: %q", got.transactionID)
			}
		})
	}
}

func TestWrapCCBillWebhookErrorForRetryKeepsBookingBlockersRetryable(t *testing.T) {
	retryable := []error{
		webhooks.NewBillingError(webhooks.ErrorTypeAmount, "Upgrade billed amount does not match expected price", nil, nil),
		fmt.Errorf("subscription not found: %w", pgx.ErrNoRows),
		errors.New("payment form id mismatch: got a, want b"),
		errors.New("database connection reset"),
	}
	for _, err := range retryable {
		if webhooks.IsWebhookErrorNonRetryable(wrapCCBillWebhookErrorForRetry(err)) {
			t.Errorf("expected retryable for %v", err)
		}
	}
	validationErr := webhooks.NewBillingError(webhooks.ErrorTypeValidation, "missing required field: billedInitialPrice", nil, nil)
	if !webhooks.IsWebhookErrorNonRetryable(wrapCCBillWebhookErrorForRetry(validationErr)) {
		t.Errorf("expected non-retryable for %v", validationErr)
	}
}
