package servicelog

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

type stubSubDB struct {
	gen.DBTX
	sub gen.BillingSubscription
}

func (db *stubSubDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if !strings.Contains(sql, "GetSubscriptionByID") {
		return errRow{err: fmt.Errorf("unexpected query: %s", sql)}
	}
	return subRow{sub: db.sub}
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

type subRow struct{ sub gen.BillingSubscription }

func (r subRow) Scan(dest ...any) error {
	s := r.sub
	// Populate the fields GetSubscriptionByID scans (matching column order in subscriptions.sql.go).
	// We only need SubStatus, CancelType, EndedAt; scan pointers by index via reflection-free assignment
	// by verifying the exact count against gen.BillingSubscription.
	vals := []any{
		s.ID, s.PriceID, s.ProductID, s.Status, s.Rail, s.CollectionPolicy, s.CardSubscription,
		s.RailSubscriptionID, s.PaymentMethodID, s.CurrentPeriodStartsAt, s.CurrentPeriodEndsAt,
		s.StartedAt, s.EndedAt, s.CanceledAt, s.CancelType, s.CreatedAt, s.UpdatedAt, s.TierGroup,
		s.DeletionScheduledAt, s.MerchantID, s.CustomerID, s.PspID, s.DeletedAt, s.RowVersion,
		s.AccessDurationHoursSnapshot, s.Quantity, s.ProviderAccessDefaultSnapshot, s.RailSubscriptionKey,
		s.CheckoutSessionID, s.ProviderReadAt, s.TermsSource, s.TermsPriceID, s.TermsAmount,
		s.TermsCurrency, s.TermsCadenceHours, s.TermsCadenceMonths, s.TermsAnchorAt, s.TermsDueAt,
		s.RailState, s.PendingFromPriceID, s.PendingPriceID, s.PendingQuantity, s.PendingEffectiveAt,
		s.PendingAt, s.TierChangeReceipt, s.CalendarAnchorAt, s.CancelAtPeriodEnd, s.SubStatus,
	}
	if len(dest) != len(vals) {
		return fmt.Errorf("GetSubscriptionByID column count changed: got %d, want %d", len(dest), len(vals))
	}
	for i := range dest {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = vals[i].(uuid.UUID)
		case **uuid.UUID:
			*d = vals[i].(*uuid.UUID)
		case *string:
			*d = vals[i].(string)
		case **string:
			*d = vals[i].(*string)
		case *bool:
			*d = vals[i].(bool)
		case **bool:
			*d = vals[i].(*bool)
		case *time.Time:
			*d = vals[i].(time.Time)
		case **time.Time:
			*d = vals[i].(*time.Time)
		case *int32:
			*d = vals[i].(int32)
		case **int32:
			*d = vals[i].(*int32)
		case *int64:
			*d = vals[i].(int64)
		case **int64:
			*d = vals[i].(*int64)
		case *[]byte:
			*d = vals[i].([]byte)
		default:
			return fmt.Errorf("unsupported scan dest %T at %d", dest[i], i)
		}
	}
	return nil
}

func TestPlanPreservesFullDeferralForStillBillingLegacyUnknown(t *testing.T) {
	merchantID := uuid.New()
	subID := uuid.New()
	legacyEnded := time.Date(2025, 11, 6, 0, 0, 0, 0, time.UTC)
	periodStart := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	periodEnd := periodStart.Add(30 * 24 * time.Hour)
	hours := int32(720)
	legacySubStatus := "legacy_unknown"
	unknownCancel := "unknown"
	userSubStatus := "user_cancel"
	userCancel := "user"

	inv := gen.BillingInvoice{
		MerchantID:     merchantID,
		SubscriptionID: &subID,
		PeriodStartsAt: &periodStart,
		PeriodEndsAt:   &periodEnd,
	}
	line := gen.BillingInvoiceLine{
		ID:                   uuid.New(),
		MerchantID:           merchantID,
		SubscriptionID:       &subID,
		BillingIntervalHours: &hours,
	}

	t.Run("legacy_unknown_ended_before_service_start_keeps_nil_ended", func(t *testing.T) {
		q := gen.New(&stubSubDB{sub: gen.BillingSubscription{
			ID:         subID,
			MerchantID: merchantID,
			Status:     "ended",
			SubStatus:  &legacySubStatus,
			CancelType: &unknownCancel,
			EndedAt:    &legacyEnded,
		}})
		svc, ended, _, ready, err := plan(t.Context(), q, inv, line, nil, periodStart)
		require.NoError(t, err)
		require.True(t, ready)
		require.True(t, svc.Starts.Equal(periodStart))
		require.True(t, svc.Ends.Equal(periodEnd))
		require.Nil(t, ended, "still-billing legacy_unknown renewal must not clamp service_ended_at")
	})

	t.Run("legacy_unknown_ended_mid_period_still_truncates", func(t *testing.T) {
		midEnd := periodStart.Add(10 * 24 * time.Hour)
		q := gen.New(&stubSubDB{sub: gen.BillingSubscription{
			ID:         subID,
			MerchantID: merchantID,
			Status:     "ended",
			SubStatus:  &legacySubStatus,
			CancelType: &unknownCancel,
			EndedAt:    &midEnd,
		}})
		_, ended, _, ready, err := plan(t.Context(), q, inv, line, nil, periodStart)
		require.NoError(t, err)
		require.True(t, ready)
		require.NotNil(t, ended)
		require.True(t, ended.Equal(midEnd))
	})

	t.Run("terminal_user_cancel_before_service_start_still_truncates", func(t *testing.T) {
		q := gen.New(&stubSubDB{sub: gen.BillingSubscription{
			ID:         subID,
			MerchantID: merchantID,
			Status:     "ended",
			SubStatus:  &userSubStatus,
			CancelType: &userCancel,
			EndedAt:    &legacyEnded,
		}})
		_, ended, _, ready, err := plan(t.Context(), q, inv, line, nil, periodStart)
		require.NoError(t, err)
		require.True(t, ready)
		require.NotNil(t, ended)
		require.True(t, ended.Equal(legacyEnded))
	})
}
