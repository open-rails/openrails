package payments

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/retention"
)

func i16(v int16) *int16  { return &v }
func sp(s string) *string { return &s }

func baseRetentionFacts() gen.LoadCardRetentionFactsRow {
	return gen.LoadCardRetentionFactsRow{
		ID:                     uuid.New(),
		MerchantID:             uuid.New(),
		CustomerID:             uuid.New(),
		Rail:                   "nmi",
		Custodian:              models.CustodianNMI,
		CardVaultID:            uuid.New(),
		RailCustomerRef:        sp("vault_1"),
		RailMethodRef:          sp("bill_1"),
		Status:                 CardStatusActive,
		ChargeVia:              "pan_proxy",
		VaultEnvironment:       sp("live"),
		ActiveVaultEnvironment: "live",
	}
}

func TestEvaluateCardRetentionClasses(t *testing.T) {
	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)

	t.Run("closed card waits 30 days then erases", func(t *testing.T) {
		f := baseRetentionFacts()
		f.Status = CardStatusClosed
		f.ClosedAt = now.Add(-29 * retention.Day)
		dec := EvaluateCardRetention(f, now)
		if dec.Action != CardRetentionReschedule || dec.NextDueAt == nil || !dec.NextDueAt.Equal(f.ClosedAt.Add(retention.ClosedCardRetention)) {
			t.Fatalf("got %+v, want reschedule to +30d", dec)
		}

		f.ClosedAt = now.Add(-30 * retention.Day)
		dec = EvaluateCardRetention(f, now)
		if dec.Action != CardRetentionErase || dec.Class != ErasureReasonClosed {
			t.Fatalf("got %+v, want erase closed", dec)
		}
	})

	t.Run("compromised card waits 45 days and clears on approval or rotation", func(t *testing.T) {
		f := baseRetentionFacts()
		f.LastDeclineAt = now.Add(-44 * retention.Day)
		f.LastDeclineReason = string(billing.DeclineStolenCard)
		dec := EvaluateCardRetention(f, now)
		if dec.Action != CardRetentionReschedule || dec.NextDueAt == nil || !dec.NextDueAt.Equal(f.LastDeclineAt.Add(retention.CompromisedCardRetention)) {
			t.Fatalf("got %+v, want reschedule to +45d", dec)
		}

		f.LastDeclineAt = now.Add(-45 * retention.Day)
		dec = EvaluateCardRetention(f, now)
		if dec.Action != CardRetentionErase || dec.Class != ErasureReasonCompromised {
			t.Fatalf("got %+v, want erase compromised", dec)
		}

		// Subsequent approval disqualifies compromised.
		fApproved := f
		fApproved.LastApprovedAt = f.LastDeclineAt.Add(time.Hour)
		dec = EvaluateCardRetention(fApproved, now)
		if dec.Action != CardRetentionSkip {
			t.Fatalf("approved since decline: got %+v, want skip", dec)
		}

		// Subsequent rotation disqualifies compromised.
		fRotated := f
		changed := f.LastDeclineAt.Add(24 * time.Hour)
		fRotated.CardChangedAt = &changed
		dec = EvaluateCardRetention(fRotated, now)
		if dec.Action != CardRetentionSkip {
			t.Fatalf("rotated since decline: got %+v, want skip", dec)
		}

		// Suspected fraud (non-confirmed) does not qualify as compromised.
		fSuspected := f
		fSuspected.LastDeclineReason = string(billing.DeclineSuspectedFraud)
		dec = EvaluateCardRetention(fSuspected, now)
		if dec.Action != CardRetentionSkip {
			t.Fatalf("suspected fraud: got %+v, want skip", dec)
		}
	})

	t.Run("expired card uses 13 months from latest anchor and keeps unexpired or unknown-expiry cards", func(t *testing.T) {
		// Unexpired valid card of churned customer is kept (rescheduled to expiry+13mo).
		f := baseRetentionFacts()
		f.CardExpYear, f.CardExpMonth = i16(2028), i16(12)
		dec := EvaluateCardRetention(f, now)
		wantDue := time.Date(2030, time.February, 1, 0, 0, 0, 0, time.UTC)
		if dec.Action != CardRetentionReschedule || dec.NextDueAt == nil || !dec.NextDueAt.Equal(wantDue) {
			t.Fatalf("unexpired card: got %+v, want reschedule %v", dec, wantDue)
		}

		// Unknown expiry never qualifies as expired.
		fUnknown := baseRetentionFacts()
		dec = EvaluateCardRetention(fUnknown, now)
		if dec.Action != CardRetentionSkip || dec.NextDueAt != nil {
			t.Fatalf("unknown expiry: got %+v, want skip", dec)
		}

		// Expired 2025-04 -> expires 2025-05-01 -> +13mo = 2026-06-01 <= 2026-06-15 -> erase!
		fExp := baseRetentionFacts()
		fExp.CardExpYear, fExp.CardExpMonth = i16(2025), i16(4)
		dec = EvaluateCardRetention(fExp, now)
		if dec.Action != CardRetentionErase || dec.Class != ErasureReasonExpired {
			t.Fatalf("expired card: got %+v, want erase expired", dec)
		}

		// Later approved charge shifts the 13-month anchor forward.
		fExpCharge := fExp
		fExpCharge.LastApprovedAt = time.Date(2025, time.July, 1, 0, 0, 0, 0, time.UTC)
		dec = EvaluateCardRetention(fExpCharge, now)
		wantShifted := time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC)
		if dec.Action != CardRetentionReschedule || dec.NextDueAt == nil || !dec.NextDueAt.Equal(wantShifted) {
			t.Fatalf("shifted by approval: got %+v, want reschedule %v", dec, wantShifted)
		}

		// Later dependency ending also shifts the 13-month anchor forward.
		fExpDep := fExp
		fExpDep.LastDependencyEndedAt = time.Date(2025, time.August, 10, 0, 0, 0, 0, time.UTC)
		dec = EvaluateCardRetention(fExpDep, now)
		wantDepDue := time.Date(2026, time.September, 10, 0, 0, 0, 0, time.UTC)
		if dec.Action != CardRetentionReschedule || dec.NextDueAt == nil || !dec.NextDueAt.Equal(wantDepDue) {
			t.Fatalf("shifted by dependency ending: got %+v, want reschedule %v", dec, wantDepDue)
		}
	})

	t.Run("replaced and stripe rows are skipped", func(t *testing.T) {
		f := baseRetentionFacts()
		f.Status = CardStatusReplaced
		f.CardExpYear, f.CardExpMonth = i16(2020), i16(1)
		if dec := EvaluateCardRetention(f, now); dec.Action != CardRetentionSkip {
			t.Fatalf("replaced: got %+v, want skip", dec)
		}

		fStripe := baseRetentionFacts()
		fStripe.Custodian = models.CustodianStripe
		fStripe.CardExpYear, fStripe.CardExpMonth = i16(2020), i16(1)
		if dec := EvaluateCardRetention(fStripe, now); dec.Action != CardRetentionSkip {
			t.Fatalf("stripe: got %+v, want skip", dec)
		}
	})
}

func TestEvaluateCardRetentionBlockers(t *testing.T) {
	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	wantRecheck := now.Add(retention.CardRetentionBlockedRecheck)

	cases := []struct {
		name    string
		mutate  func(*gen.LoadCardRetentionFactsRow)
		blocker string
	}{
		{"live_subscription", func(f *gen.LoadCardRetentionFactsRow) { f.HasLiveSubscription = true }, "live_subscription"},
		{"unresolved_provider_stop", func(f *gen.LoadCardRetentionFactsRow) { f.HasUnresolvedProviderStop = true }, "unresolved_provider_stop"},
		{"live_mandate", func(f *gen.LoadCardRetentionFactsRow) { f.HasLiveMandate = true }, "live_mandate"},
		{"customer_default", func(f *gen.LoadCardRetentionFactsRow) { f.IsCustomerDefault = true }, "customer_default"},
		{"pending_operation", func(f *gen.LoadCardRetentionFactsRow) { f.HasPendingOperation = true }, "pending_operation"},
		{"open_payable", func(f *gen.LoadCardRetentionFactsRow) { f.HasOpenPayable = true }, "open_payable"},
		{"unresolved_refund", func(f *gen.LoadCardRetentionFactsRow) { f.HasUnresolvedRefund = true }, "unresolved_refund"},
		{"environment_mismatch", func(f *gen.LoadCardRetentionFactsRow) { f.ActiveVaultEnvironment = "test" }, "environment_mismatch"},
		{"shared_vault_no_billing_id", func(f *gen.LoadCardRetentionFactsRow) {
			f.NativeVaultAliases = 1
			f.RailMethodRef = nil
		}, "shared_vault_no_billing_id"},
		{"platform_alias_or_network_token", func(f *gen.LoadCardRetentionFactsRow) {
			f.Custodian = models.CustodianPlatform
			f.CustodianAliases = 1
		}, "custodian_handle_shared_or_network_token"},
		{"unlinked_nmi_schedule", func(f *gen.LoadCardRetentionFactsRow) { f.HasUnlinkedNmiSchedule = true }, "unlinked_nmi_schedule"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := baseRetentionFacts()
			f.Status = CardStatusClosed
			f.ClosedAt = now.Add(-40 * retention.Day)
			tc.mutate(&f)
			dec := EvaluateCardRetention(f, now)
			if dec.Action != CardRetentionBlocked || dec.Class != ErasureReasonClosed || dec.Blocker != tc.blocker {
				t.Fatalf("got %+v, want blocked (%s)", dec, tc.blocker)
			}
			if dec.NextDueAt == nil || !dec.NextDueAt.Equal(wantRecheck) {
				t.Fatalf("next due = %v, want %v", dec.NextDueAt, wantRecheck)
			}
		})
	}
}
