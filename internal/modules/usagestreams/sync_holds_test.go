package usagestreams

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
)

func TestIntakeTxErrorPreservesRetryAfterTransactionTimeout(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	dropped := errors.New("connection closed")
	requireTimeout := func(got error) {
		t.Helper()
		if got != errIntakeTimeout {
			t.Fatalf("error = %v, want intake timeout", got)
		}
	}
	requireTimeout(intakeTxError(ctx, fmt.Errorf("read elapsed time: %w", &pgconn.PgError{Code: "25P04"})))
	if got := intakeTxError(ctx, dropped); got != dropped {
		t.Fatalf("error = %v, want original connection failure", got)
	}
	if got := intakeTxError(ctx, &pgconn.PgError{Code: "55P03"}); got != errLockBudget {
		t.Fatalf("error = %v, want lock budget", got)
	}
	cancel(errIntakeTimeout)
	requireTimeout(intakeTxError(ctx, dropped))
}

func TestValidateAndParseHoldsAcceptsMerchantLimitKeys(t *testing.T) {
	reg, err := currency.NewRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	session := billing.GateSessionID(uuid.Must(uuid.NewV7()))
	customer := billing.CustomerID(uuid.New())

	holds, err := validateAndParseHolds(reg, billing.SyncUsageParams{
		SessionID: session,
		Holds: []billing.UsageHold{
			{CustomerID: customer, Allowance: catalog.BalanceAllowance, Unit: "USD", Amount: "1.25"},
			{CustomerID: customer, Allowance: "quota", Unit: "calls", Amount: "5"},
			{CustomerID: customer, Allowance: "limit:daily_spend", Unit: "USD", Amount: "2.50"},
			{CustomerID: customer, Allowance: "limit:daily_calls", Unit: "calls", Amount: "10"},
		},
	})
	if err != nil {
		t.Fatalf("validateAndParseHolds valid holds failed: %v", err)
	}
	if len(holds) != 4 {
		t.Fatalf("len(holds) = %d, want 4", len(holds))
	}
	if holds[2].Allowance != "limit:daily_spend" || holds[3].Allowance != "limit:daily_calls" {
		t.Fatalf("unexpected limit holds: %+v", holds[2:])
	}

	for _, bad := range []string{"limit:", "limit:balance", "limit:UPPER", "limit:a:b", "other:key"} {
		_, err := validateAndParseHolds(reg, billing.SyncUsageParams{
			SessionID: session,
			Holds: []billing.UsageHold{
				{CustomerID: customer, Allowance: bad, Unit: "USD", Amount: "1"},
			},
		})
		if err == nil {
			t.Fatalf("validateAndParseHolds(%q) succeeded, want error", bad)
		}
		coded, ok := asCoded(err)
		if !ok || coded.Param != "holds[0].allowance" {
			t.Fatalf("validateAndParseHolds(%q) = %v, want invalid_param on holds[0].allowance", bad, err)
		}
	}
}
