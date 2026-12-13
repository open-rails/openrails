package entitlements

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func ptrTime(t time.Time) *time.Time                                   { u := t.UTC(); return &u }
func ptrInt(v int) *int                                                { return &v }
func ptrInt32(v int32) *int32                                          { return &v }
func ptrEndReason(r models.EndReason) *models.EndReason                { return &r }
func ptrReason(r models.AccessRevokeReason) *models.AccessRevokeReason { return &r }

func findWindows(ws []ProjectedWindow, source models.AccessSourceType) []ProjectedWindow {
	var out []ProjectedWindow
	for _, w := range ws {
		if w.SourceType == source {
			out = append(out, w)
		}
	}
	return out
}

func TestComputeCustomerAccess_ActivePolicies(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	periodStart := now.Add(-3 * 24 * time.Hour)
	periodEnd := now.Add(4 * 24 * time.Hour) // 7d period -> RenewalGraceDuration = 16h48m
	subID := uuid.New()
	prodID := uuid.New()

	baseSub := func(policy models.CollectionPolicy) SubscriptionFact {
		return SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              policy,
			CurrentPeriodStartsAt:         ptrTime(periodStart),
			CurrentPeriodEndsAt:           ptrTime(periodEnd),
			ProviderAccessDefaultSnapshot: true,
			ProviderReadAt:                ptrTime(now.Add(-time.Hour)),
		}
	}
	paidRow := ExistingAccessRow{
		ID:            uuid.New(),
		ProductID:     prodID,
		SourceType:    models.AccessSourceSubscription,
		SourceID:      subID.String(),
		StartsAt:      periodStart,
		EndsAt:        ptrTime(periodEnd),
		GrantedEndsAt: ptrTime(periodEnd),
	}

	tests := []struct {
		name          string
		collectionPol models.CollectionPolicy
		inFlight      bool
		dunningPolicy DunningAccessPolicy
		wantGrace     bool
		wantGraceEnd  *time.Time
	}{
		{
			name:          "engine active keep emits open-ended grace",
			collectionPol: models.CollectionPolicyEngine,
			dunningPolicy: DunningAccessPolicy{SuspendWhenHeld: false},
			wantGrace:     true,
			wantGraceEnd:  nil,
		},
		{
			name:          "engine active suspend emits bounded grace",
			collectionPol: models.CollectionPolicyEngine,
			dunningPolicy: DunningAccessPolicy{SuspendWhenHeld: true},
			wantGrace:     true,
			wantGraceEnd:  ptrTime(periodEnd.Add(RenewalGraceDuration(7 * 24 * time.Hour))),
		},
		{
			name:          "engine active suspend with in-flight submission keeps open-ended grace",
			collectionPol: models.CollectionPolicyEngine,
			inFlight:      true,
			dunningPolicy: DunningAccessPolicy{SuspendWhenHeld: true},
			wantGrace:     true,
			wantGraceEnd:  nil,
		},
		{
			name:          "nmi_schedule active under suspend keeps open-ended grace",
			collectionPol: models.CollectionPolicyNMISchedule,
			dunningPolicy: DunningAccessPolicy{SuspendWhenHeld: true},
			wantGrace:     true,
			wantGraceEnd:  nil,
		},
		{
			name:          "provider active under suspend keeps open-ended grace",
			collectionPol: models.CollectionPolicyProvider,
			dunningPolicy: DunningAccessPolicy{SuspendWhenHeld: true},
			wantGrace:     true,
			wantGraceEnd:  nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sub := baseSub(tc.collectionPol)
			sub.HasInFlightCollection = tc.inFlight
			got := ComputeCustomerAccess(RecomputeInput{
				Subscriptions: []SubscriptionFact{sub},
				Existing:      []ExistingAccessRow{paidRow},
				Policy:        tc.dunningPolicy,
				Now:           now,
			})
			graces := findWindows(got, models.AccessSourceGrace)
			if !tc.wantGrace {
				require.Empty(t, graces)
				return
			}
			require.Len(t, graces, 1)
			require.True(t, graces[0].StartsAt.Equal(periodEnd))
			if tc.wantGraceEnd == nil {
				require.Nil(t, graces[0].EndsAt)
			} else {
				require.NotNil(t, graces[0].EndsAt)
				require.True(t, graces[0].EndsAt.Equal(*tc.wantGraceEnd), "got %s want %s", graces[0].EndsAt, tc.wantGraceEnd)
			}
		})
	}
}

func TestComputeCustomerAccess_PastDueKeepVsSuspend(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	periodStart := now.Add(-10 * 24 * time.Hour)
	periodEnd := now.Add(-3 * 24 * time.Hour)
	subID := uuid.New()
	prodID := uuid.New()
	staleGraceID := uuid.New()

	sub := SubscriptionFact{
		ID:                            subID,
		ProductID:                     prodID,
		Status:                        models.StatusPastDue,
		CollectionPolicy:              models.CollectionPolicyNMISchedule,
		CurrentPeriodStartsAt:         ptrTime(periodStart),
		CurrentPeriodEndsAt:           ptrTime(periodEnd),
		ProviderAccessDefaultSnapshot: true,
		ProviderReadAt:                ptrTime(now.Add(-time.Hour)),
	}
	paidRow := ExistingAccessRow{
		ID:            uuid.New(),
		ProductID:     prodID,
		SourceType:    models.AccessSourceSubscription,
		SourceID:      subID.String(),
		StartsAt:      periodStart,
		EndsAt:        ptrTime(periodEnd),
		GrantedEndsAt: ptrTime(periodEnd),
	}
	staleGrace := ExistingAccessRow{
		ID:         staleGraceID,
		ProductID:  prodID,
		SourceType: models.AccessSourceGrace,
		SourceID:   subID.String(),
		StartsAt:   periodEnd,
		EndsAt:     nil,
	}

	t.Run("keep retains open-ended grace in place", func(t *testing.T) {
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Existing:      []ExistingAccessRow{paidRow, staleGrace},
			Policy:        DunningAccessPolicy{SuspendDuringDunning: false},
			Now:           now,
		})
		diff := PlanAccessDiff([]ExistingAccessRow{paidRow, staleGrace}, got, now)
		require.Empty(t, diff.Inserts)
		require.Empty(t, diff.Updates)
		require.Empty(t, diff.HardDeleteGrace)
		require.Empty(t, diff.SoftDeletes)
	})

	t.Run("suspend revokes started stale grace and never resurrects past_due access", func(t *testing.T) {
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Existing:      []ExistingAccessRow{paidRow, staleGrace},
			Policy:        DunningAccessPolicy{SuspendDuringDunning: true},
			Now:           now,
		})
		graces := findWindows(got, models.AccessSourceGrace)
		require.Len(t, graces, 1)
		require.NotNil(t, graces[0].RevokedAt)
		require.True(t, graces[0].RevokedAt.Equal(now))
		require.NotNil(t, graces[0].RevokeReason)
		require.Equal(t, models.AccessRevokeDunning, *graces[0].RevokeReason)

		diff := PlanAccessDiff([]ExistingAccessRow{paidRow, staleGrace}, got, now)
		require.Empty(t, diff.Inserts)
		require.Len(t, diff.Updates, 1)
		require.Equal(t, staleGraceID, *diff.Updates[0].ExistingID)
		require.Equal(t, []uuid.UUID{staleGraceID}, diff.EndedIDs)
	})

	t.Run("suspend with no existing grace emits zero grace", func(t *testing.T) {
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Existing:      []ExistingAccessRow{paidRow},
			Policy:        DunningAccessPolicy{SuspendDuringDunning: true},
			Now:           now,
		})
		require.Empty(t, findWindows(got, models.AccessSourceGrace))
	})
}

func TestComputeCustomerAccess_DecoupledDurationAndCanceled(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	periodStart := now.Add(-2 * 24 * time.Hour)
	periodEnd := now.Add(28 * 24 * time.Hour) // 30d billing period
	subID := uuid.New()
	prodID := uuid.New()

	t.Run("shorter decoupled access duration emits no grace", func(t *testing.T) {
		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyEngine,
			CurrentPeriodStartsAt:         ptrTime(periodStart),
			CurrentPeriodEndsAt:           ptrTime(periodEnd),
			AccessDurationHoursSnapshot:   ptrInt(24 * 7), // 7d access inside 30d billing
			ProviderAccessDefaultSnapshot: false,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Now:           now,
		})
		require.Empty(t, findWindows(got, models.AccessSourceGrace))
	})

	t.Run("cancel_at_period_end removes unstarted grace and keeps paid window", func(t *testing.T) {
		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyEngine,
			CancelAtPeriodEnd:             true,
			CanceledAt:                    ptrTime(now),
			CurrentPeriodStartsAt:         ptrTime(periodStart),
			CurrentPeriodEndsAt:           ptrTime(periodEnd),
			ProviderAccessDefaultSnapshot: true,
		}
		paidRow := ExistingAccessRow{
			ID:            uuid.New(),
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			StartsAt:      periodStart,
			EndsAt:        ptrTime(periodEnd),
			GrantedEndsAt: ptrTime(periodEnd),
		}
		futureGrace := ExistingAccessRow{
			ID:         uuid.New(),
			ProductID:  prodID,
			SourceType: models.AccessSourceGrace,
			SourceID:   subID.String(),
			StartsAt:   periodEnd, // strictly in future
			EndsAt:     nil,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Existing:      []ExistingAccessRow{paidRow, futureGrace},
			Now:           now,
		})
		require.Len(t, findWindows(got, models.AccessSourceSubscription), 1)
		require.Empty(t, findWindows(got, models.AccessSourceGrace))

		diff := PlanAccessDiff([]ExistingAccessRow{paidRow, futureGrace}, got, now)
		require.Equal(t, []uuid.UUID{futureGrace.ID}, diff.HardDeleteGrace)
		require.Empty(t, diff.SoftDeletes)
	})

	t.Run("imported cancel_at_period_end without paid window preserves book-bridge grace", func(t *testing.T) {
		bookAsOf := now.Add(-24 * time.Hour)
		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			CancelAtPeriodEnd:             true,
			CanceledAt:                    ptrTime(bookAsOf),
			CurrentPeriodEndsAt:           ptrTime(periodEnd),
			ProviderReadAt:                ptrTime(now.Add(-time.Hour)),
			BookAsOf:                      ptrTime(bookAsOf),
			ProviderAccessDefaultSnapshot: true,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Now:           now,
		})
		graces := findWindows(got, models.AccessSourceGrace)
		require.Len(t, graces, 1)
		require.True(t, graces[0].StartsAt.Equal(bookAsOf))
		require.NotNil(t, graces[0].EndsAt)
		require.True(t, graces[0].EndsAt.Equal(periodEnd))
	})

	t.Run("imported cancel_at_period_end covered by paid window adds no redundant grace", func(t *testing.T) {
		bookAsOf := now.Add(-24 * time.Hour)
		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			CancelAtPeriodEnd:             true,
			CanceledAt:                    ptrTime(bookAsOf),
			CurrentPeriodEndsAt:           ptrTime(periodEnd),
			BookAsOf:                      ptrTime(bookAsOf),
			ProviderAccessDefaultSnapshot: true,
		}
		paidRow := ExistingAccessRow{
			ID:            uuid.New(),
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			StartsAt:      periodStart,
			EndsAt:        ptrTime(periodEnd),
			GrantedEndsAt: ptrTime(periodEnd),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Existing:      []ExistingAccessRow{paidRow},
			Now:           now,
		})
		require.Len(t, findWindows(got, models.AccessSourceSubscription), 1)
		require.Empty(t, findWindows(got, models.AccessSourceGrace))
	})

	t.Run("chargeback ended bounds live subscription window at canceled_at", func(t *testing.T) {
		cbAt := now.Add(-time.Hour)
		payID := uuid.New()
		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusEnded,
			EndReason:                     ptrEndReason(models.EndReasonChargeback),
			CanceledAt:                    ptrTime(cbAt),
			EndedAt:                       ptrTime(cbAt),
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			CurrentPeriodStartsAt:         ptrTime(periodStart),
			CurrentPeriodEndsAt:           ptrTime(periodEnd),
			ProviderAccessDefaultSnapshot: true,
		}
		liveSub := ExistingAccessRow{
			ID:            uuid.New(),
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			PaymentID:     &payID,
			StartsAt:      periodStart,
			EndsAt:        ptrTime(periodEnd),
			GrantedEndsAt: ptrTime(periodEnd),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods: []PaidPeriodFact{{
				SubscriptionID: subID,
				ProductID:      prodID,
				PaymentID:      &payID,
				StartsAt:       ptrTime(periodStart),
				EndsAt:         ptrTime(periodEnd),
			}},
			Existing: []ExistingAccessRow{liveSub},
			Now:      now,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.NotNil(t, subs[0].EndsAt)
		require.True(t, subs[0].EndsAt.Equal(cbAt))
		require.Empty(t, findWindows(got, models.AccessSourceGrace))
	})
}

func TestComputeCustomerAccess_RefundAndFKSafety(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	periodStart := now.Add(-2 * 24 * time.Hour)
	periodEnd := now.Add(28 * 24 * time.Hour)
	subID := uuid.New()
	prodID := uuid.New()
	payID := uuid.New()

	t.Run("refund_access_revoked revokes paid window and suppresses renewal grace", func(t *testing.T) {
		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyEngine,
			CurrentPeriodStartsAt:         ptrTime(periodStart),
			CurrentPeriodEndsAt:           ptrTime(periodEnd),
			ProviderAccessDefaultSnapshot: true,
		}
		paidRow := ExistingAccessRow{
			ID:            uuid.New(),
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			PaymentID:     &payID,
			StartsAt:      periodStart,
			EndsAt:        ptrTime(periodEnd),
			GrantedEndsAt: ptrTime(periodEnd),
		}
		futureGrace := ExistingAccessRow{
			ID:         uuid.New(),
			ProductID:  prodID,
			SourceType: models.AccessSourceGrace,
			SourceID:   subID.String(),
			StartsAt:   periodEnd,
			EndsAt:     nil,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods: []PaidPeriodFact{{
				SubscriptionID:      subID,
				ProductID:           prodID,
				PaymentID:           &payID,
				StartsAt:            ptrTime(periodStart),
				EndsAt:              ptrTime(periodEnd),
				RefundAccessRevoked: true,
			}},
			Existing: []ExistingAccessRow{paidRow, futureGrace},
			Now:      now,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.NotNil(t, subs[0].RevokedAt)
		require.Equal(t, models.AccessRevokeRefund, *subs[0].RevokeReason)
		require.Empty(t, findWindows(got, models.AccessSourceGrace))
	})

	t.Run("referenced purchase row retracted via soft-delete never hard-deleted", func(t *testing.T) {
		purchaseID := uuid.New()
		futurePurchase := ExistingAccessRow{
			ID:                      purchaseID,
			ProductID:               prodID,
			SourceType:              models.AccessSourcePurchase,
			SourceID:                payID.String(),
			PaymentID:               &payID,
			StartsAt:                now.Add(time.Hour), // future
			EndsAt:                  ptrTime(now.Add(25 * time.Hour)),
			GrantedEndsAt:           ptrTime(now.Add(25 * time.Hour)),
			ReferencedByInvoiceLine: true,
			PaymentRefundRevoked:    true,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Existing: []ExistingAccessRow{futurePurchase},
			Now:      now,
		})
		require.Empty(t, got)
		diff := PlanAccessDiff([]ExistingAccessRow{futurePurchase}, got, now)
		require.Empty(t, diff.HardDeleteGrace)
		require.Equal(t, []uuid.UUID{purchaseID}, diff.SoftDeletes)
	})

	t.Run("FK-referenced grace row is soft-deleted rather than hard-deleted", func(t *testing.T) {
		graceID := uuid.New()
		fkGrace := ExistingAccessRow{
			ID:                      graceID,
			ProductID:               prodID,
			SourceType:              models.AccessSourceGrace,
			SourceID:                subID.String(),
			StartsAt:                now.Add(time.Hour),
			EndsAt:                  nil,
			ReferencedByInvoiceLine: true,
		}
		diff := PlanAccessDiff([]ExistingAccessRow{fkGrace}, nil, now)
		require.Empty(t, diff.HardDeleteGrace)
		require.Equal(t, []uuid.UUID{graceID}, diff.SoftDeletes)
	})
}

func TestComputeCustomerAccess_BookHistoryAndImports(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	asOf := now.Add(-2 * 24 * time.Hour)
	histStart := asOf.Add(-60 * 24 * time.Hour)
	subID := uuid.New()
	prodID := uuid.New()

	unreadActiveSub := SubscriptionFact{
		ID:                            subID,
		ProductID:                     prodID,
		Status:                        models.StatusActive,
		CollectionPolicy:              models.CollectionPolicyNMISchedule,
		ProviderAccessDefaultSnapshot: true,
		BookAsOf:                      ptrTime(asOf),
	}

	t.Run("history reaching book.AsOf bridges seamlessly with zero valley", func(t *testing.T) {
		bh := ExistingAccessRow{
			ID:            uuid.New(),
			ProductID:     prodID,
			SourceType:    models.AccessSourceBookHistory,
			SourceID:      subID.String(),
			StartsAt:      histStart,
			EndsAt:        ptrTime(asOf),
			GrantedEndsAt: ptrTime(asOf),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{unreadActiveSub},
			Existing:      []ExistingAccessRow{bh},
			Now:           now,
		})
		graces := findWindows(got, models.AccessSourceGrace)
		require.Len(t, graces, 1)
		require.True(t, graces[0].StartsAt.Equal(asOf), "grace anchors at book.AsOf for zero valley")
		require.Nil(t, graces[0].EndsAt)
		require.Len(t, findWindows(got, models.AccessSourceBookHistory), 1)
	})

	t.Run("history ending strictly before book.AsOf opens NO grace", func(t *testing.T) {
		expiredEnd := asOf.Add(-5 * 24 * time.Hour)
		bh := ExistingAccessRow{
			ID:            uuid.New(),
			ProductID:     prodID,
			SourceType:    models.AccessSourceBookHistory,
			SourceID:      subID.String(),
			StartsAt:      histStart,
			EndsAt:        ptrTime(expiredEnd),
			GrantedEndsAt: ptrTime(expiredEnd),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{unreadActiveSub},
			Existing:      []ExistingAccessRow{bh},
			Now:           now,
		})
		require.Empty(t, findWindows(got, models.AccessSourceGrace))
		require.Len(t, findWindows(got, models.AccessSourceBookHistory), 1)
	})

	t.Run("omitted history fails open at book.AsOf", func(t *testing.T) {
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{unreadActiveSub},
			Now:           now,
		})
		graces := findWindows(got, models.AccessSourceGrace)
		require.Len(t, graces, 1)
		require.True(t, graces[0].StartsAt.Equal(asOf))
		require.Nil(t, graces[0].EndsAt)
	})

	t.Run("read but unconfirmed active import keeps book grace and derives no subscription window", func(t *testing.T) {
		unconfirmedSub := unreadActiveSub
		unconfirmedSub.StartedAt = ptrTime(asOf.Add(-30 * 24 * time.Hour))
		unconfirmedSub.ProviderReadAt = ptrTime(now)
		unconfirmedSub.CurrentPeriodEndsAt = nil
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{unconfirmedSub},
			Now:           now,
		})
		require.Empty(t, findWindows(got, models.AccessSourceSubscription))
		graces := findWindows(got, models.AccessSourceGrace)
		require.Len(t, graces, 1)
		require.True(t, graces[0].StartsAt.Equal(asOf))
		require.Nil(t, graces[0].EndsAt)
	})

	t.Run("book_history clamps before earlier verified subscription window", func(t *testing.T) {
		verifiedStart := asOf.Add(-10 * 24 * time.Hour)
		verifiedEnd := asOf.Add(20 * 24 * time.Hour)
		bh := ExistingAccessRow{
			ID:            uuid.New(),
			ProductID:     prodID,
			SourceType:    models.AccessSourceBookHistory,
			SourceID:      subID.String(),
			StartsAt:      histStart,
			EndsAt:        ptrTime(asOf),
			GrantedEndsAt: ptrTime(asOf),
		}
		verifiedSub := unreadActiveSub
		verifiedSub.ProviderReadAt = ptrTime(now)
		verifiedSub.CurrentPeriodStartsAt = ptrTime(verifiedStart)
		verifiedSub.CurrentPeriodEndsAt = ptrTime(verifiedEnd)

		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{verifiedSub},
			Existing:      []ExistingAccessRow{bh},
			Now:           now,
		})
		bhs := findWindows(got, models.AccessSourceBookHistory)
		require.Len(t, bhs, 1)
		require.NotNil(t, bhs[0].EndsAt)
		require.True(t, bhs[0].EndsAt.Equal(verifiedStart), "book_history clamped at verified subscription start")
		require.True(t, bhs[0].GrantedEndsAt.Equal(asOf), "granted_ends_at preserved")
	})

	t.Run("ended imported sub shortens grace in place preserving ID and granted_ends_at", func(t *testing.T) {
		bookEnd := now.Add(300 * 24 * time.Hour)
		paidEnd := now.Add(5 * 24 * time.Hour)
		graceID := uuid.New()
		endedSub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusEnded,
			EndReason:                     ptrEndReason(models.EndReasonUser),
			EndedAt:                       ptrTime(paidEnd),
			CollectionPolicy:              models.CollectionPolicyProvider,
			ProviderAccessDefaultSnapshot: true,
			BookAsOf:                      ptrTime(asOf),
		}
		existingGrace := ExistingAccessRow{
			ID:            graceID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceGrace,
			SourceID:      subID.String(),
			StartsAt:      asOf,
			EndsAt:        ptrTime(bookEnd),
			GrantedEndsAt: ptrTime(bookEnd),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{endedSub},
			Existing:      []ExistingAccessRow{existingGrace},
			Now:           now,
		})
		graces := findWindows(got, models.AccessSourceGrace)
		require.Len(t, graces, 1)
		require.NotNil(t, graces[0].ExistingID)
		require.Equal(t, graceID, *graces[0].ExistingID)
		require.True(t, graces[0].EndsAt.Equal(paidEnd))
		require.True(t, graces[0].GrantedEndsAt.Equal(bookEnd))
	})

	t.Run("manual grants are preserved verbatim untouched", func(t *testing.T) {
		grantID := uuid.New()
		grantEnd := now.Add(100 * 24 * time.Hour)
		manualGrant := ExistingAccessRow{
			ID:            grantID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceGrant,
			SourceID:      "comp-1",
			StartsAt:      now.Add(-24 * time.Hour),
			EndsAt:        ptrTime(grantEnd),
			GrantedEndsAt: ptrTime(grantEnd),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Existing: []ExistingAccessRow{manualGrant},
			Now:      now,
		})
		diff := PlanAccessDiff([]ExistingAccessRow{manualGrant}, got, now)
		require.Empty(t, diff.Inserts)
		require.Empty(t, diff.Updates)
		require.Empty(t, diff.HardDeleteGrace)
		require.Empty(t, diff.SoftDeletes)
	})

	t.Run("ended subscription ignores post-ended still-billing charges until revived", func(t *testing.T) {
		subID := uuid.New()
		endedAt := now.Add(-60 * 24 * time.Hour)
		postChargeStart := now.Add(-10 * 24 * time.Hour)
		postChargeEnd := now.Add(20 * 24 * time.Hour)
		sub := SubscriptionFact{
			ID:               subID,
			ProductID:        prodID,
			Status:           models.StatusEnded,
			EndReason:        ptrEndReason(models.EndReasonUnknown),
			EndedAt:          ptrTime(endedAt),
			CollectionPolicy: models.CollectionPolicyNMISchedule,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods: []PaidPeriodFact{{
				SubscriptionID: subID,
				ProductID:      prodID,
				StartsAt:       ptrTime(postChargeStart),
				EndsAt:         ptrTime(postChargeEnd),
			}},
			Now: now,
		})
		require.Empty(t, findWindows(got, models.AccessSourceSubscription))
		require.Empty(t, findWindows(got, models.AccessSourceGrace))
	})

	t.Run("overlapping prior period from alignment slack does not suppress current period window", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		priorStart := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		priorEnd := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC) // ended 12h ago
		curStart := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC) // overlaps priorEnd by 6h
		curEnd := time.Date(2027, 1, 9, 0, 0, 0, 0, time.UTC)
		subID := uuid.New()

		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			StartedAt:                     ptrTime(priorStart),
			CurrentPeriodStartsAt:         ptrTime(curStart),
			CurrentPeriodEndsAt:           ptrTime(curEnd),
			ProviderAccessDefaultSnapshot: true,
		}
		priorPayID := uuid.New()
		priorRow := ExistingAccessRow{
			ID:            uuid.New(),
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			PaymentID:     &priorPayID,
			StartsAt:      priorStart,
			EndsAt:        ptrTime(priorEnd),
			GrantedEndsAt: ptrTime(priorEnd),
		}
		futureGrace := ExistingAccessRow{
			ID:         uuid.New(),
			ProductID:  prodID,
			SourceType: models.AccessSourceGrace,
			SourceID:   subID.String(),
			StartsAt:   curEnd,
			EndsAt:     nil,
		}

		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods: []PaidPeriodFact{{
				SubscriptionID: subID,
				ProductID:      prodID,
				PaymentID:      &priorPayID,
				StartsAt:       ptrTime(priorStart),
				EndsAt:         ptrTime(priorEnd),
			}},
			Existing: []ExistingAccessRow{priorRow, futureGrace},
			Now:      now,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 2, "must materialize current period window alongside expired prior period")
		require.True(t, coveredByLiveSub(subs, now), "customer must have live subscription access today")
		graces := findWindows(got, models.AccessSourceGrace)
		require.Len(t, graces, 1)
		require.True(t, graces[0].StartsAt.Equal(curEnd))
	})

	t.Run("active subscription with uncovered gap before future period end anchors grace to cover today", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		startedAt := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
		futureEnd := time.Date(2027, 1, 9, 0, 0, 0, 0, time.UTC)
		subID := uuid.New()

		// Simulate a degenerate active subscription whose CurrentPeriodStartsAt
		// equals CurrentPeriodEndsAt (so no subscription window can be derived),
		// leaving [now, futureEnd) uncovered.
		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			StartedAt:                     ptrTime(startedAt),
			CurrentPeriodStartsAt:         ptrTime(futureEnd),
			CurrentPeriodEndsAt:           ptrTime(futureEnd),
			ProviderAccessDefaultSnapshot: true,
		}
		staleFutureGrace := ExistingAccessRow{
			ID:         uuid.New(),
			ProductID:  prodID,
			SourceType: models.AccessSourceGrace,
			SourceID:   subID.String(),
			StartsAt:   futureEnd,
			EndsAt:     nil,
		}

		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Existing:      []ExistingAccessRow{staleFutureGrace},
			Now:           now,
		})
		graces := findWindows(got, models.AccessSourceGrace)
		require.Len(t, graces, 1)
		require.True(t, !graces[0].StartsAt.After(now), "grace must cover today (%s), got starts_at=%s", now, graces[0].StartsAt)
		require.Nil(t, graces[0].EndsAt)
	})
}

func TestResolvePaidPeriod_FallbacksAndFailClosed(t *testing.T) {
	subID := uuid.New()
	prodID := uuid.New()
	payID := uuid.New()
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)

	t.Run("billing_interval_hours fallback resolves 720h NMI imported row", func(t *testing.T) {
		fact := resolvePaidPeriod(gen.ListCustomerPaidSubscriptionPeriodsRow{
			SubscriptionID:       subID,
			ProductID:            prodID,
			PaymentID:            &payID,
			PeriodStartsAt:       ptrTime(start),
			BillingIntervalHours: ptrInt32(720),
		})
		require.NotNil(t, fact.StartsAt)
		require.True(t, fact.StartsAt.Equal(start))
		require.NotNil(t, fact.EndsAt)
		require.True(t, fact.EndsAt.Equal(start.Add(720*time.Hour)))
	})

	t.Run("period_ends_at fallback resolves when explicit flags are unset", func(t *testing.T) {
		fact := resolvePaidPeriod(gen.ListCustomerPaidSubscriptionPeriodsRow{
			SubscriptionID: subID,
			ProductID:      prodID,
			PaymentID:      &payID,
			PeriodStartsAt: ptrTime(start),
			PeriodEndsAt:   ptrTime(end),
		})
		require.NotNil(t, fact.EndsAt)
		require.True(t, fact.EndsAt.Equal(end))
	})

	t.Run("service_starts_at and service_ends_at resolve when invoice period is nil", func(t *testing.T) {
		fact := resolvePaidPeriod(gen.ListCustomerPaidSubscriptionPeriodsRow{
			SubscriptionID:  subID,
			ProductID:       prodID,
			PaymentID:       &payID,
			ServiceStartsAt: ptrTime(start),
			ServiceEndsAt:   ptrTime(end),
		})
		require.NotNil(t, fact.StartsAt)
		require.True(t, fact.StartsAt.Equal(start))
		require.NotNil(t, fact.EndsAt)
		require.True(t, fact.EndsAt.Equal(end))
	})

	t.Run("zero-length service_ends_at falls through to billing_interval_hours", func(t *testing.T) {
		fact := resolvePaidPeriod(gen.ListCustomerPaidSubscriptionPeriodsRow{
			SubscriptionID:       subID,
			ProductID:            prodID,
			PaymentID:            &payID,
			PeriodStartsAt:       ptrTime(start),
			ServiceStartsAt:      ptrTime(start),
			ServiceEndsAt:        ptrTime(start),
			BillingIntervalHours: ptrInt32(720),
		})
		require.NotNil(t, fact.EndsAt)
		require.True(t, fact.EndsAt.Equal(start.Add(720*time.Hour)))
	})

	t.Run("unresolvable period fails closed and never projects perpetual subscription access", func(t *testing.T) {
		fact := resolvePaidPeriod(gen.ListCustomerPaidSubscriptionPeriodsRow{
			SubscriptionID: subID,
			ProductID:      prodID,
			PaymentID:      &payID,
			PeriodStartsAt: ptrTime(start),
		})
		require.Nil(t, fact.EndsAt)

		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{{
				ID:               subID,
				ProductID:        prodID,
				Status:           models.StatusActive,
				CollectionPolicy: models.CollectionPolicyNMISchedule,
			}},
			PaidPeriods: []PaidPeriodFact{fact},
			Now:         start.Add(24 * time.Hour),
		})
		require.Empty(t, findWindows(got, models.AccessSourceSubscription))
	})

	t.Run("SubscriptionWindow fails closed when hours and periodEnd are both nil", func(t *testing.T) {
		s, e, ok := SubscriptionWindow(ptrTime(start), ptrTime(start), nil, nil, false)
		require.False(t, ok)
		require.Nil(t, s)
		require.Nil(t, e)

		s, e, ok = SubscriptionWindow(ptrTime(start), ptrTime(start), ptrTime(end), nil, false)
		require.True(t, ok)
		require.NotNil(t, s)
		require.True(t, s.Equal(start))
		require.NotNil(t, e)
		require.True(t, e.Equal(end))
	})
}

func TestComputeCustomerAccess_PaymentIDBackfill(t *testing.T) {
	now := time.Date(2026, 3, 5, 12, 0, 0, 0, time.UTC)
	periodStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	subID := uuid.New()
	prodID := uuid.New()
	payID := uuid.New()
	existingID := uuid.New()

	sub := SubscriptionFact{
		ID:                            subID,
		ProductID:                     prodID,
		Status:                        models.StatusActive,
		CollectionPolicy:              models.CollectionPolicyNMISchedule,
		CurrentPeriodStartsAt:         ptrTime(periodStart),
		CurrentPeriodEndsAt:           ptrTime(periodEnd),
		ProviderAccessDefaultSnapshot: true,
	}

	t.Run("schedule-read row with nil payment_id is backfilled when paid invoice arrives", func(t *testing.T) {
		scheduleRow := ExistingAccessRow{
			ID:            existingID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			PaymentID:     nil,
			StartsAt:      periodStart,
			EndsAt:        ptrTime(periodEnd),
			GrantedEndsAt: ptrTime(periodEnd),
		}
		paid := PaidPeriodFact{
			SubscriptionID: subID,
			ProductID:      prodID,
			PaymentID:      &payID,
			StartsAt:       ptrTime(periodStart),
			EndsAt:         ptrTime(periodEnd),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods:   []PaidPeriodFact{paid},
			Existing:      []ExistingAccessRow{scheduleRow},
			Now:           now,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.NotNil(t, subs[0].ExistingID)
		require.Equal(t, existingID, *subs[0].ExistingID)
		require.NotNil(t, subs[0].PaymentID)
		require.Equal(t, payID, *subs[0].PaymentID)

		diff := PlanAccessDiff([]ExistingAccessRow{scheduleRow}, got, now)
		require.Empty(t, diff.SoftDeletes)
		require.Empty(t, diff.EndedIDs)
		require.Len(t, diff.Updates, 1)
		require.Equal(t, existingID, *diff.Updates[0].ExistingID)
		require.NotNil(t, diff.Updates[0].PaymentID)
		require.Equal(t, payID, *diff.Updates[0].PaymentID)

		// Once persisted with PaymentID, recompute is a zero-diff no-op.
		scheduleRow.PaymentID = &payID
		got2 := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods:   []PaidPeriodFact{paid},
			Existing:      []ExistingAccessRow{scheduleRow},
			Now:           now,
		})
		diff2 := PlanAccessDiff([]ExistingAccessRow{scheduleRow}, got2, now)
		require.Empty(t, diff2.Updates)
	})

	t.Run("schedule-read row without known start pulls starts_at back and backfills payment_id by granted end", func(t *testing.T) {
		laterStart := periodStart.Add(24 * time.Hour)
		scheduleRow := ExistingAccessRow{
			ID:            existingID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			PaymentID:     nil,
			StartsAt:      laterStart,
			EndsAt:        ptrTime(periodEnd),
			GrantedEndsAt: ptrTime(periodEnd),
		}
		paid := PaidPeriodFact{
			SubscriptionID: subID,
			ProductID:      prodID,
			PaymentID:      &payID,
			StartsAt:       ptrTime(periodStart),
			EndsAt:         ptrTime(periodEnd),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods:   []PaidPeriodFact{paid},
			Existing:      []ExistingAccessRow{scheduleRow},
			Now:           now,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.NotNil(t, subs[0].PaymentID)
		require.Equal(t, payID, *subs[0].PaymentID)
		require.True(t, subs[0].StartsAt.Equal(periodStart), "got %v, want real paid start %v", subs[0].StartsAt, periodStart)
	})

	t.Run("existing non-nil payment_id is preserved untouched", func(t *testing.T) {
		otherPayID := uuid.New()
		existingRow := ExistingAccessRow{
			ID:            existingID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			PaymentID:     &otherPayID,
			StartsAt:      periodStart,
			EndsAt:        ptrTime(periodEnd),
			GrantedEndsAt: ptrTime(periodEnd),
		}
		paid := PaidPeriodFact{
			SubscriptionID: subID,
			ProductID:      prodID,
			PaymentID:      &payID,
			StartsAt:       ptrTime(periodStart),
			EndsAt:         ptrTime(periodEnd),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods:   []PaidPeriodFact{paid},
			Existing:      []ExistingAccessRow{existingRow},
			Now:           now,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.NotNil(t, subs[0].PaymentID)
		require.Equal(t, otherPayID, *subs[0].PaymentID)
	})
}

func TestComputeCustomerAccess_EndedAtArrivalOrderConvergence(t *testing.T) {
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	subID := uuid.New()
	prodID := uuid.New()
	payID := uuid.New()

	t.Run("post-cancel window converges to zero live access regardless of arrival order", func(t *testing.T) {
		endedAt := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		winStart := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
		winEnd := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)

		endedSub := SubscriptionFact{
			ID:               subID,
			ProductID:        prodID,
			Status:           models.StatusEnded,
			EndReason:        ptrEndReason(models.EndReasonUser),
			EndedAt:          ptrTime(endedAt),
			CollectionPolicy: models.CollectionPolicyNMISchedule,
		}
		paid := PaidPeriodFact{
			SubscriptionID: subID,
			ProductID:      prodID,
			PaymentID:      &payID,
			StartsAt:       ptrTime(winStart),
			EndsAt:         ptrTime(winEnd),
		}

		// Order A: end -> payment.
		orderA := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{endedSub},
			PaidPeriods:   []PaidPeriodFact{paid},
			Now:           now,
		})
		require.Empty(t, findWindows(orderA, models.AccessSourceSubscription))

		// Order B: payment -> end (existing window was materialized before ended_at landed).
		existingID := uuid.New()
		preExisting := ExistingAccessRow{
			ID:            existingID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			PaymentID:     &payID,
			StartsAt:      winStart,
			EndsAt:        ptrTime(winEnd),
			GrantedEndsAt: ptrTime(winEnd),
		}
		orderB := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{endedSub},
			PaidPeriods:   []PaidPeriodFact{paid},
			Existing:      []ExistingAccessRow{preExisting},
			Now:           now,
		})
		require.Empty(t, findWindows(orderB, models.AccessSourceSubscription))

		diff := PlanAccessDiff([]ExistingAccessRow{preExisting}, orderB, now)
		require.Equal(t, []uuid.UUID{existingID}, diff.SoftDeletes)
		require.Equal(t, []uuid.UUID{existingID}, diff.EndedIDs)
	})

	t.Run("straddling window bounds to terminal ended_at regardless of arrival order", func(t *testing.T) {
		winStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		endedAt := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
		winEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		endedSub := SubscriptionFact{
			ID:               subID,
			ProductID:        prodID,
			Status:           models.StatusEnded,
			EndReason:        ptrEndReason(models.EndReasonMerchant),
			EndedAt:          ptrTime(endedAt),
			CollectionPolicy: models.CollectionPolicyNMISchedule,
		}
		paid := PaidPeriodFact{
			SubscriptionID: subID,
			ProductID:      prodID,
			PaymentID:      &payID,
			StartsAt:       ptrTime(winStart),
			EndsAt:         ptrTime(winEnd),
		}

		// Order A: end -> payment.
		orderA := findWindows(ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{endedSub},
			PaidPeriods:   []PaidPeriodFact{paid},
			Now:           now,
		}), models.AccessSourceSubscription)
		require.Len(t, orderA, 1)
		require.True(t, orderA[0].StartsAt.Equal(winStart))
		require.NotNil(t, orderA[0].EndsAt)
		require.True(t, orderA[0].EndsAt.Equal(endedAt))

		// Order B: payment -> end.
		existingID := uuid.New()
		preExisting := ExistingAccessRow{
			ID:            existingID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			PaymentID:     &payID,
			StartsAt:      winStart,
			EndsAt:        ptrTime(winEnd),
			GrantedEndsAt: ptrTime(winEnd),
		}
		orderB := findWindows(ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{endedSub},
			PaidPeriods:   []PaidPeriodFact{paid},
			Existing:      []ExistingAccessRow{preExisting},
			Now:           now,
		}), models.AccessSourceSubscription)
		require.Len(t, orderB, 1)
		require.True(t, orderB[0].StartsAt.Equal(winStart))
		require.NotNil(t, orderB[0].EndsAt)
		require.True(t, orderB[0].EndsAt.Equal(endedAt))
		require.NotNil(t, orderB[0].GrantedEndsAt)
		require.True(t, orderB[0].GrantedEndsAt.Equal(winEnd))

		diff := PlanAccessDiff([]ExistingAccessRow{preExisting}, orderB, now)
		require.Len(t, diff.Updates, 1)
		require.Equal(t, []uuid.UUID{existingID}, diff.EndedIDs)
	})
}

func TestComputeCustomerAccess_OrderIndependence(t *testing.T) {
	now := time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC)
	prodID := uuid.New()

	t.Run("stale intermediate read then corrected read drops or updates stale unbacked window", func(t *testing.T) {
		subID := uuid.New()
		staleStart := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
		staleEnd := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
		realStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		realEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		correctedSub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			CurrentPeriodStartsAt:         ptrTime(realStart),
			CurrentPeriodEndsAt:           ptrTime(realEnd),
			ProviderAccessDefaultSnapshot: true,
			ProviderReadAt:                ptrTime(now),
		}

		// Case 1: different start & end -> stale unbacked row soft-deleted, real period inserted.
		staleRowID := uuid.New()
		staleRow := ExistingAccessRow{
			ID:            staleRowID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			StartsAt:      staleStart,
			EndsAt:        ptrTime(staleEnd),
			GrantedEndsAt: ptrTime(staleEnd),
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{correctedSub},
			Existing:      []ExistingAccessRow{staleRow},
			Now:           now,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.Nil(t, subs[0].ExistingID)
		require.True(t, subs[0].StartsAt.Equal(realStart))
		require.NotNil(t, subs[0].EndsAt)
		require.True(t, subs[0].EndsAt.Equal(realEnd))

		diff := PlanAccessDiff([]ExistingAccessRow{staleRow}, got, now)
		require.Equal(t, []uuid.UUID{staleRowID}, diff.SoftDeletes)
		require.Len(t, diff.Inserts, 2) // corrected subscription window + grace

		// Case 2: same start, wrong end -> existing row updated in place (no product_access_once_key clash).
		sameStartID := uuid.New()
		sameStartStale := ExistingAccessRow{
			ID:            sameStartID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			StartsAt:      realStart,
			EndsAt:        ptrTime(staleEnd),
			GrantedEndsAt: ptrTime(staleEnd),
		}
		got2 := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{correctedSub},
			Existing:      []ExistingAccessRow{sameStartStale},
			Now:           now,
		})
		subs2 := findWindows(got2, models.AccessSourceSubscription)
		require.Len(t, subs2, 1)
		require.NotNil(t, subs2[0].ExistingID)
		require.Equal(t, sameStartID, *subs2[0].ExistingID)
		require.True(t, subs2[0].StartsAt.Equal(realStart))
		require.NotNil(t, subs2[0].EndsAt)
		require.True(t, subs2[0].EndsAt.Equal(realEnd))
		require.NotNil(t, subs2[0].GrantedEndsAt)
		require.True(t, subs2[0].GrantedEndsAt.Equal(realEnd))

		diff2 := PlanAccessDiff([]ExistingAccessRow{sameStartStale}, got2, now)
		require.Empty(t, diff2.SoftDeletes)
		require.Len(t, diff2.Updates, 1)
		require.Equal(t, sameStartID, *diff2.Updates[0].ExistingID)
	})

	t.Run("book_history survives transient overlapping subscription window and restores on retraction", func(t *testing.T) {
		subID := uuid.New()
		bhID := uuid.New()
		bhStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		bhEnd := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		transientStart := time.Date(2025, 12, 15, 0, 0, 0, 0, time.UTC) // earlier than bhStart (full overlap)
		transientEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

		bhRow := ExistingAccessRow{
			ID:            bhID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceBookHistory,
			SourceID:      subID.String(),
			StartsAt:      bhStart,
			EndsAt:        ptrTime(bhEnd),
			GrantedEndsAt: ptrTime(bhEnd),
		}
		transientSub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			CurrentPeriodStartsAt:         ptrTime(transientStart),
			CurrentPeriodEndsAt:           ptrTime(transientEnd),
			ProviderAccessDefaultSnapshot: true,
			BookAsOf:                      ptrTime(bhEnd),
		}

		// Step 1: Transient subscription window fully subsumes book_history.
		got1 := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{transientSub},
			Existing:      []ExistingAccessRow{bhRow},
			Now:           now,
		})
		diff1 := PlanAccessDiff([]ExistingAccessRow{bhRow}, got1, now)
		require.Empty(t, diff1.SoftDeletes, "book_history must never be soft-deleted")
		bhs1 := findWindows(got1, models.AccessSourceBookHistory)
		require.Len(t, bhs1, 1)
		require.NotNil(t, bhs1[0].RevokedAt)
		require.True(t, bhs1[0].RevokedAt.Equal(bhStart), "superseded book_history has zero effective span")
		require.NotNil(t, bhs1[0].RevokeReason)
		require.Equal(t, models.AccessRevokeSuperseded, *bhs1[0].RevokeReason)

		// Step 2: Transient subscription window is retracted (unconfirmed read).
		bhSuperseded := bhRow
		bhSuperseded.RevokedAt = bhs1[0].RevokedAt
		bhSuperseded.RevokeReason = bhs1[0].RevokeReason
		retractedSub := transientSub
		retractedSub.CurrentPeriodStartsAt = nil
		retractedSub.CurrentPeriodEndsAt = nil

		got2 := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{retractedSub},
			Existing:      []ExistingAccessRow{bhSuperseded},
			Now:           now,
		})
		bhs2 := findWindows(got2, models.AccessSourceBookHistory)
		require.Len(t, bhs2, 1)
		require.Nil(t, bhs2[0].RevokedAt, "book_history restores cleanly when transient window retracts")
		require.Nil(t, bhs2[0].RevokeReason)
		require.True(t, bhs2[0].StartsAt.Equal(bhStart))
		require.NotNil(t, bhs2[0].EndsAt)
		require.True(t, bhs2[0].EndsAt.Equal(bhEnd))
	})

	t.Run("closedGrace covered by delayed renewal payment does not persist or clamp future grace", func(t *testing.T) {
		subID := uuid.New()
		c1Start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		c1End := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		c2End := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		declineAt := time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC)
		pay1 := uuid.New()
		pay2 := uuid.New()
		closedGraceID := uuid.New()

		// Covered closed grace from a transient decline on Feb 3 before Feb 1..Mar 1 payment arrived.
		closedGrace := ExistingAccessRow{
			ID:           closedGraceID,
			ProductID:    prodID,
			SourceType:   models.AccessSourceGrace,
			SourceID:     subID.String(),
			StartsAt:     c1End,
			EndsAt:       nil,
			RevokedAt:    ptrTime(declineAt),
			RevokeReason: ptrReason(models.AccessRevokeDunning),
		}
		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			CurrentPeriodStartsAt:         ptrTime(c1End),
			CurrentPeriodEndsAt:           ptrTime(c2End),
			ProviderAccessDefaultSnapshot: true,
		}
		paidPeriods := []PaidPeriodFact{
			{SubscriptionID: subID, ProductID: prodID, PaymentID: &pay1, StartsAt: ptrTime(c1Start), EndsAt: ptrTime(c1End)},
			{SubscriptionID: subID, ProductID: prodID, PaymentID: &pay2, StartsAt: ptrTime(c1End), EndsAt: ptrTime(c2End)},
		}

		// Path A: had the transient closedGrace before delayed renewal settled.
		gotA := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods:   paidPeriods,
			Existing:      []ExistingAccessRow{closedGrace},
			Now:           time.Date(2026, 2, 5, 0, 0, 0, 0, time.UTC),
		})
		diffA := PlanAccessDiff([]ExistingAccessRow{closedGrace}, gotA, time.Date(2026, 2, 5, 0, 0, 0, 0, time.UTC))
		require.Equal(t, []uuid.UUID{closedGraceID}, diffA.HardDeleteGrace)

		// Path B: renewal arrived first so closedGrace never existed.
		gotB := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			PaidPeriods:   paidPeriods,
			Now:           time.Date(2026, 2, 5, 0, 0, 0, 0, time.UTC),
		})

		gracesA := findWindows(gotA, models.AccessSourceGrace)
		gracesB := findWindows(gotB, models.AccessSourceGrace)
		require.Len(t, gracesA, 1)
		require.Len(t, gracesB, 1)
		require.True(t, gracesA[0].StartsAt.Equal(c2End))
		require.True(t, gracesB[0].StartsAt.Equal(c2End))
		require.Nil(t, gracesA[0].EndsAt)
		require.Nil(t, gracesB[0].EndsAt)
	})

	t.Run("duration purchases stack deterministically by OccurredAt regardless of arrival order", func(t *testing.T) {
		t1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
		t2 := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
		p1ID, p2ID := uuid.New(), uuid.New()
		pay1, pay2 := uuid.New(), uuid.New()

		// Simulate out-of-order initial discovery at Jan 15: P2 landed first [Jan 15, Jan 25), P1 landed second [Jan 25, Feb 24).
		discover := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
		p2Wrong := ExistingAccessRow{
			ID:                 p2ID,
			ProductID:          prodID,
			SourceType:         models.AccessSourcePurchase,
			SourceID:           "line-2",
			PaymentID:          &pay2,
			StartsAt:           discover,
			EndsAt:             ptrTime(discover.Add(10 * 24 * time.Hour)),
			GrantedEndsAt:      ptrTime(discover.Add(10 * 24 * time.Hour)),
			IsDurationPurchase: true,
			OccurredAt:         ptrTime(t2),
		}
		p1Wrong := ExistingAccessRow{
			ID:                 p1ID,
			ProductID:          prodID,
			SourceType:         models.AccessSourcePurchase,
			SourceID:           "line-1",
			PaymentID:          &pay1,
			StartsAt:           discover.Add(10 * 24 * time.Hour),
			EndsAt:             ptrTime(discover.Add(40 * 24 * time.Hour)),
			GrantedEndsAt:      ptrTime(discover.Add(40 * 24 * time.Hour)),
			IsDurationPurchase: true,
			OccurredAt:         ptrTime(t1),
		}

		got := ComputeCustomerAccess(RecomputeInput{
			Existing: []ExistingAccessRow{p2Wrong, p1Wrong},
			Now:      now,
		})
		purchases := findWindows(got, models.AccessSourcePurchase)
		require.Len(t, purchases, 2)
		bySrc := make(map[string]ProjectedWindow, 2)
		for _, w := range purchases {
			bySrc[w.SourceID] = w
		}
		require.True(t, bySrc["line-1"].StartsAt.Equal(t1))
		require.True(t, bySrc["line-1"].EndsAt.Equal(t1.Add(30*24*time.Hour)))
		require.True(t, bySrc["line-2"].StartsAt.Equal(t1.Add(30*24*time.Hour)))
		require.True(t, bySrc["line-2"].EndsAt.Equal(t1.Add(40*24*time.Hour)))
	})
}

func TestComputeCustomerAccess_NilPeriodStartDerivesRealCycleStart(t *testing.T) {
	importDay := time.Date(2026, 12, 13, 0, 36, 42, 0, time.UTC)
	prodID := uuid.New()

	t.Run("hourly billing cycle derives period_end minus one cycle instead of import day", func(t *testing.T) {
		subID := uuid.New()
		startedAt := time.Date(2025, 2, 20, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC)
		wantStart := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC) // periodEnd - 720h
		hours := 720

		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			StartedAt:                     &startedAt,
			CurrentPeriodStartsAt:         nil,
			CurrentPeriodEndsAt:           &periodEnd,
			ProviderAccessDefaultSnapshot: true,
			BillingIntervalHours:          &hours,
			BookAsOf:                      &importDay,
		}

		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Now:           importDay,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.True(t, subs[0].StartsAt.Equal(wantStart), "got %v, want %v (not import day %v)", subs[0].StartsAt, wantStart, importDay)
		require.NotNil(t, subs[0].EndsAt)
		require.True(t, subs[0].EndsAt.Equal(periodEnd))

		// An existing stale import-day unbacked row is replaced cleanly, and
		// subsequent recomputes on later days are idempotent zero-diff no-ops.
		staleImportRowID := uuid.New()
		staleImportRow := ExistingAccessRow{
			ID:            staleImportRowID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			StartsAt:      importDay,
			EndsAt:        &periodEnd,
			GrantedEndsAt: &periodEnd,
		}
		repaired := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Existing:      []ExistingAccessRow{staleImportRow},
			Now:           importDay,
		})
		repairedSubs := findWindows(repaired, models.AccessSourceSubscription)
		require.Len(t, repairedSubs, 1)
		require.True(t, repairedSubs[0].StartsAt.Equal(wantStart))
		diffRepair := PlanAccessDiff([]ExistingAccessRow{staleImportRow}, repaired, importDay)
		require.Equal(t, []uuid.UUID{staleImportRowID}, diffRepair.SoftDeletes)

		goodRowID := uuid.New()
		goodRow := ExistingAccessRow{
			ID:            goodRowID,
			ProductID:     prodID,
			SourceType:    models.AccessSourceSubscription,
			SourceID:      subID.String(),
			StartsAt:      wantStart,
			EndsAt:        &periodEnd,
			GrantedEndsAt: &periodEnd,
		}
		nextDay := importDay.Add(24 * time.Hour)
		steady := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Existing:      []ExistingAccessRow{goodRow},
			Now:           nextDay,
		})
		steadySubs := findWindows(steady, models.AccessSourceSubscription)
		require.Len(t, steadySubs, 1)
		require.NotNil(t, steadySubs[0].ExistingID)
		require.Equal(t, goodRowID, *steadySubs[0].ExistingID)
		require.True(t, steadySubs[0].StartsAt.Equal(wantStart))
	})

	t.Run("monthly billing cycle backs off one calendar month", func(t *testing.T) {
		subID := uuid.New()
		startedAt := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
		wantStart := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
		months := 1

		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			StartedAt:                     &startedAt,
			CurrentPeriodStartsAt:         nil,
			CurrentPeriodEndsAt:           &periodEnd,
			ProviderAccessDefaultSnapshot: true,
			BillingIntervalMonths:         &months,
			BookAsOf:                      &importDay,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Now:           importDay,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.True(t, subs[0].StartsAt.Equal(wantStart), "got %v, want %v", subs[0].StartsAt, wantStart)
	})

	t.Run("derives deterministic cycle start for provider-discovered schedules without BookAsOf", func(t *testing.T) {
		subID := uuid.New()
		startedAt := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
		wantStart := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
		months := 1

		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			StartedAt:                     &startedAt,
			CurrentPeriodStartsAt:         nil,
			CurrentPeriodEndsAt:           &periodEnd,
			ProviderAccessDefaultSnapshot: true,
			BillingIntervalMonths:         &months,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Now:           importDay,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.True(t, subs[0].StartsAt.Equal(wantStart), "provider-discovered schedule must derive real start: got %v, want %v", subs[0].StartsAt, wantStart)
	})

	t.Run("falls back to now only when neither billing interval nor started_at is known", func(t *testing.T) {
		subID := uuid.New()
		periodEnd := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			StartedAt:                     nil,
			CurrentPeriodStartsAt:         nil,
			CurrentPeriodEndsAt:           &periodEnd,
			ProviderAccessDefaultSnapshot: true,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Now:           importDay,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.True(t, subs[0].StartsAt.Equal(importDay), "unknown cadence and start must fall back to now: got %v, want %v", subs[0].StartsAt, importDay)
	})

	t.Run("clamps derived start up to started_at for newly subscribed customers", func(t *testing.T) {
		subID := uuid.New()
		startedAt := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC) // -720h = Dec 12 00:00, earlier than startedAt
		hours := 720

		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			StartedAt:                     &startedAt,
			CurrentPeriodStartsAt:         nil,
			CurrentPeriodEndsAt:           &periodEnd,
			ProviderAccessDefaultSnapshot: true,
			BillingIntervalHours:          &hours,
			BookAsOf:                      &importDay,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Now:           importDay,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.True(t, subs[0].StartsAt.Equal(startedAt), "got %v, want startedAt %v", subs[0].StartsAt, startedAt)
	})

	t.Run("falls back to started_at when billing interval is unknown", func(t *testing.T) {
		subID := uuid.New()
		startedAt := time.Date(2026, 11, 15, 11, 4, 41, 0, time.UTC)
		periodEnd := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			StartedAt:                     &startedAt,
			CurrentPeriodStartsAt:         nil,
			CurrentPeriodEndsAt:           &periodEnd,
			ProviderAccessDefaultSnapshot: true,
			BookAsOf:                      &importDay,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Now:           importDay,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.True(t, subs[0].StartsAt.Equal(startedAt), "got %v, want startedAt %v", subs[0].StartsAt, startedAt)
	})

	t.Run("caps derived start at now when period end is more than one cycle ahead", func(t *testing.T) {
		subID := uuid.New()
		startedAt := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2027, 2, 15, 0, 0, 0, 0, time.UTC) // -720h = Jan 16 > Dec 13
		hours := 720

		sub := SubscriptionFact{
			ID:                            subID,
			ProductID:                     prodID,
			Status:                        models.StatusActive,
			CollectionPolicy:              models.CollectionPolicyNMISchedule,
			StartedAt:                     &startedAt,
			CurrentPeriodStartsAt:         nil,
			CurrentPeriodEndsAt:           &periodEnd,
			ProviderAccessDefaultSnapshot: true,
			BillingIntervalHours:          &hours,
			BookAsOf:                      &importDay,
		}
		got := ComputeCustomerAccess(RecomputeInput{
			Subscriptions: []SubscriptionFact{sub},
			Now:           importDay,
		})
		subs := findWindows(got, models.AccessSourceSubscription)
		require.Len(t, subs, 1)
		require.True(t, subs[0].StartsAt.Equal(importDay), "got %v, want min(end-cycle, now) = %v", subs[0].StartsAt, importDay)
	})
}
