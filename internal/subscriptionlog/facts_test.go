package subscriptionlog

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestScheduleStateDigest_MatchesMigration0009Formula(t *testing.T) {
	rawStatus := "active"
	custRef := "vault-123"
	planID := "plan-gold"
	items := int32(2)
	amt := int64(19990000)
	rawAmt := "19.99"
	cur := "USD"
	months := int32(1)
	pst := time.Date(2026, 5, 1, 12, 34, 56, 0, time.UTC)
	nba := time.Date(2026, 6, 1, 12, 34, 56, 789000, time.FixedZone("EDT", -4*3600))
	lba := time.Date(2026, 5, 1, 12, 34, 56, 123456999, time.UTC) // truncated to .123456
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	obs := ScheduleObservationParams{
		MerchantID:         uuid.New(),
		PspID:              uuid.New(),
		Rail:               "nmi",
		RailSubscriptionID: "sub_999",
		Status:             "active",
		RawStatus:          &rawStatus,
		RemoteCustomerRef:  &custRef,
		RemotePlanID:       &planID,
		RemoteItemCount:    &items,
		Amount:             &amt,
		RawAmount:          &rawAmt,
		Currency:           &cur,
		IntervalMonths:     &months,
		PeriodStartsAt:     &pst,
		NextBillingAt:      &nba,
		LastBilledAt:       &lba,
		StartedAt:          &started,
		ObservedAt:         pst,
		ObservationSource:  "roster",
		ExhaustiveRoster:   true,
	}

	norm, ok := NormalizeScheduleObservation(obs)
	require.True(t, ok)

	got := ScheduleStateDigest(norm)
	require.Len(t, got, 32)

	// Exact PostgreSQL concat_ws('|', ...) string produced by 0009_subscription_facts.up.sql.
	wantCanonical := strings.Join([]string{
		"active",
		"active",
		"vault-123",
		"plan-gold",
		"2",
		"19990000",
		"19.99",
		"USD",
		"",
		"1",
		"2026-05-01T12:34:56.000000Z",
		"2026-06-01T16:34:56.000789Z",
		"2026-05-01T12:34:56.123456Z",
		"2026-01-01T00:00:00.000000Z",
		"",
		"",
	}, "|")
	wantSum := sha256.Sum256([]byte(wantCanonical))
	require.Equal(t, hex.EncodeToString(wantSum[:]), hex.EncodeToString(got))

	// Stable across repeated invocations and different ObservedAt / ObservationSource.
	obs2 := norm
	obs2.ObservedAt = pst.Add(24 * time.Hour)
	obs2.ObservationSource = "probe"
	obs2.ExhaustiveRoster = false
	require.Equal(t, got, ScheduleStateDigest(obs2))

	// Mutating any canonical field alters the digest.
	obs3 := norm
	nextLater := nba.Add(time.Hour)
	obs3.NextBillingAt = &nextLater
	require.NotEqual(t, got, ScheduleStateDigest(obs3))
}

func TestNormalizeScheduleObservation_CheckConstraints(t *testing.T) {
	mid := uuid.New()
	psp := uuid.New()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// Non-mirrorable rail rejected.
	_, ok := NormalizeScheduleObservation(ScheduleObservationParams{
		MerchantID: mid, PspID: psp, Rail: "solana", RailSubscriptionID: "sol1", Status: "active", ObservedAt: now,
	})
	require.False(t, ok)

	// ExhaustiveRoster cleared when ObservationSource != roster.
	days := int32(30)
	months := int32(1)
	amt := int64(500)
	badCur := "bad!"
	badReason := "not_a_reason"
	empty := "   "
	norm, ok := NormalizeScheduleObservation(ScheduleObservationParams{
		MerchantID:         mid,
		PspID:              psp,
		Rail:               "NMI",
		RailSubscriptionID: " sub_1 ",
		Status:             "canceled",
		RawStatus:          &empty,
		Amount:             &amt,
		Currency:           &badCur,
		IntervalDays:       &days,
		IntervalMonths:     &months,
		EndReason:          &badReason,
		ObservedAt:         now,
		ObservationSource:  "probe",
		ExhaustiveRoster:   true,
	})
	require.True(t, ok)
	require.Equal(t, "nmi", norm.Rail)
	require.Equal(t, "sub_1", norm.RailSubscriptionID)
	require.False(t, norm.ExhaustiveRoster)
	require.Nil(t, norm.RawStatus)
	require.Nil(t, norm.Currency)
	require.Nil(t, norm.Amount)
	require.Nil(t, norm.IntervalDays)
	require.Nil(t, norm.IntervalMonths)
	require.Nil(t, norm.EndReason)
}

func TestBuildAppendFactParams_CheckConstraints(t *testing.T) {
	mid := uuid.New()
	subID := uuid.New()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.FixedZone("PST", -8*3600))
	nilID := uuid.Nil

	// cancel_requested must always satisfy end_reason IS NOT NULL AND immediate IS NOT NULL.
	arg, err := buildAppendFactParams(FactParams{
		MerchantID:     mid,
		SubscriptionID: subID,
		FactType:       FactCancelRequested,
		EffectiveAt:    now,
		DedupeKey:      "cancel:1",
		Source:         "operator",
		Actor:          "   ",
		Executor:       "",
		Reason:         " ",
		PriceID:        &nilID,
	})
	require.NoError(t, err)
	require.Equal(t, "admin", arg.Source)
	require.NotNil(t, arg.EndReason)
	require.Equal(t, "unknown", *arg.EndReason)
	require.NotNil(t, arg.Immediate)
	require.False(t, *arg.Immediate)
	require.Nil(t, arg.Actor)
	require.Nil(t, arg.Executor)
	require.Nil(t, arg.Reason)
	require.Nil(t, arg.PriceID)
	require.Equal(t, time.UTC, arg.EffectiveAt.Location())
	require.Equal(t, []byte("{}"), arg.Payload)

	// DedupeKey > 512 bytes is deterministically clamped within CHECK range.
	longKey := strings.Repeat("a", 600)
	arg1, err := buildAppendFactParams(FactParams{
		MerchantID: mid, SubscriptionID: subID, FactType: FactOpeningAgreement, EffectiveAt: now, DedupeKey: longKey,
	})
	require.NoError(t, err)
	require.LessOrEqual(t, len(arg1.DedupeKey), factDedupeMaxBytes)
	arg2, err := buildAppendFactParams(FactParams{
		MerchantID: mid, SubscriptionID: subID, FactType: FactOpeningAgreement, EffectiveAt: now, DedupeKey: longKey,
	})
	require.NoError(t, err)
	require.Equal(t, arg1.DedupeKey, arg2.DedupeKey)

	// Invalid fact_type or empty dedupe_key fails explicitly.
	_, err = buildAppendFactParams(FactParams{
		MerchantID: mid, SubscriptionID: subID, FactType: "bogus", EffectiveAt: now, DedupeKey: "k",
	})
	require.Error(t, err)
	_, err = buildAppendFactParams(FactParams{
		MerchantID: mid, SubscriptionID: subID, FactType: FactOpeningAgreement, EffectiveAt: now, DedupeKey: "",
	})
	require.Error(t, err)
	// Non-object JSON payload fails explicitly.
	_, err = buildAppendFactParams(FactParams{
		MerchantID: mid, SubscriptionID: subID, FactType: FactOpeningAgreement, EffectiveAt: now, DedupeKey: "k", Payload: []string{"not", "object"},
	})
	require.Error(t, err)
}

func TestImportDeclaredPayload_IncludesAccessSnapshot(t *testing.T) {
	hours := int32(720)
	p1 := importDeclaredPayload(&gen.BillingSubscription{
		CollectionPolicy:              "provider",
		Rail:                          "ccbill",
		ProductID:                     uuid.New(),
		Status:                        "active",
		ProviderAccessDefaultSnapshot: true,
	})
	require.Equal(t, true, p1["provider_access_default_snapshot"])
	require.Nil(t, p1["access_duration_hours_snapshot"])

	p2 := importDeclaredPayload(&gen.BillingSubscription{
		CollectionPolicy:              "provider",
		Rail:                          "ccbill",
		ProductID:                     uuid.New(),
		Status:                        "active",
		AccessDurationHoursSnapshot:   &hours,
		ProviderAccessDefaultSnapshot: false,
	})
	require.Equal(t, false, p2["provider_access_default_snapshot"])
	require.Equal(t, &hours, p2["access_duration_hours_snapshot"])
}
