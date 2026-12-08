package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/incidents"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/transient"
)

func requireJobCanceled(t *testing.T, err error, msgAndArgs ...any) {
	t.Helper()
	var cancel *rivertype.JobCancelError
	require.True(t, errors.As(err, &cancel), append([]any{"expected river.JobCancelError, got %T: %v", err, err}, msgAndArgs...)...)
}

func requireJobSnoozed(t *testing.T, err error, want time.Duration) {
	t.Helper()
	var snooze *rivertype.JobSnoozeError
	require.True(t, errors.As(err, &snooze), "expected river.JobSnoozeError, got %T: %v", err, err)
	require.Equal(t, want, snooze.Duration)
}

func TestTaxCommitWaitOutcomeExponentialBackoffAndCancel(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	makeJob := func(globalSnoozes int, createdAt time.Time, waitState *taxCommitWaitState) *river.Job[jobargs.TaxReverseArgs] {
		payload := map[string]any{"snoozes": globalSnoozes}
		if waitState != nil {
			payload["output"] = waitState
		}
		meta, err := json.Marshal(payload)
		require.NoError(t, err)
		return &river.Job[jobargs.TaxReverseArgs]{
			JobRow: &rivertype.JobRow{
				Metadata:  meta,
				CreatedAt: createdAt,
			},
			Args: jobargs.TaxReverseArgs{
				MerchantID:  uuid.New(),
				InvoiceID:   uuid.New(),
				InvoiceVoid: true,
			},
		}
	}

	t.Run("exponential backoff 5s -> 15s -> 1m -> 5m while commit is outstanding", func(t *testing.T) {
		wants := []time.Duration{5 * time.Second, 15 * time.Second, time.Minute, 5 * time.Minute, 5 * time.Minute}
		var state *taxCommitWaitState
		for i, want := range wants {
			next, got := taxCommitWaitOutcome(now, makeJob(i, now.Add(-time.Minute), state), true, true)
			requireJobSnoozed(t, got, want)
			require.Equal(t, i+1, next.WaitSnoozes)
			require.False(t, next.WaitSince.IsZero())
			s := next
			state = &s
		}
	})

	t.Run("300+ readonly snoozes followed by readonly lift must NOT cancel reversal", func(t *testing.T) {
		// Job has been snoozed 350 times for 48 hours due to merchant readonly
		// posture, so global snoozes and CreatedAt are large, but dedicated
		// commit-wait state is empty.
		job := makeJob(350, now.Add(-48*time.Hour), nil)
		next, got := taxCommitWaitOutcome(now, job, true, true)
		requireJobSnoozed(t, got, 5*time.Second)
		require.Equal(t, 1, next.WaitSnoozes)
		require.True(t, next.WaitSince.Equal(now))
	})

	t.Run("TOCTOU race: TaxCommit finishes between GetInvoice and JobList proceeds to reverse", func(t *testing.T) {
		job := makeJob(1, now.Add(-30*time.Second), &taxCommitWaitState{WaitSnoozes: 1, WaitSince: now.Add(-30 * time.Second)})
		extID := "ext_tax_txn_123"
		recheckCalls := 0
		proceed, reloaded, _, checked, outstanding, err := resolveTaxCommitWait(
			t.Context(),
			now,
			job,
			func(context.Context) (bool, bool) { return true, false },
			func(context.Context) (taxReverseLoadResult, error) {
				recheckCalls++
				return taxReverseLoadResult{
					inv:        gen.BillingInvoice{ID: job.Args.InvoiceID, ExternalTaxTransactionID: &extID},
					voidInv:    true,
					waitCommit: false,
				}, nil
			},
		)
		require.NoError(t, err)
		require.True(t, proceed, "commit that landed before JobList must proceed to reverse, not cancel")
		require.Equal(t, 1, recheckCalls)
		require.True(t, checked)
		require.False(t, outstanding)
		require.NotNil(t, reloaded.inv.ExternalTaxTransactionID)
		require.Equal(t, extID, *reloaded.inv.ExternalTaxTransactionID)
	})

	t.Run("absent commit job snoozes once for race guard then cancels after recheck confirms still nil", func(t *testing.T) {
		recheckStillNil := func(context.Context) (taxReverseLoadResult, error) {
			return taxReverseLoadResult{waitCommit: true}, nil
		}
		proceed0, _, next0, _, _, err0 := resolveTaxCommitWait(
			t.Context(), now, makeJob(0, now, nil),
			func(context.Context) (bool, bool) { return true, false },
			recheckStillNil,
		)
		require.False(t, proceed0)
		requireJobSnoozed(t, err0, 5*time.Second)
		require.Equal(t, 1, next0.WaitSnoozes)

		proceed1, _, _, _, _, err1 := resolveTaxCommitWait(
			t.Context(), now.Add(10*time.Second), makeJob(1, now, &next0),
			func(context.Context) (bool, bool) { return true, false },
			recheckStillNil,
		)
		require.False(t, proceed1)
		requireJobCanceled(t, err1)
	})

	t.Run("does not cancel from snooze count alone while commit is still outstanding within max age", func(t *testing.T) {
		state := &taxCommitWaitState{WaitSnoozes: taxCommitWaitMaxSnoozes + 10, WaitSince: now.Add(-time.Hour)}
		_, got := taxCommitWaitOutcome(now, makeJob(350, now.Add(-2*time.Hour), state), true, true)
		requireJobSnoozed(t, got, 5*time.Minute)
	})

	t.Run("exceeded dedicated commit-wait max age cancels even if commit appears outstanding", func(t *testing.T) {
		state := &taxCommitWaitState{WaitSnoozes: 3, WaitSince: now.Add(-taxCommitWaitMaxAge)}
		_, got := taxCommitWaitOutcome(now, makeJob(3, now.Add(-taxCommitWaitMaxAge), state), true, true)
		requireJobCanceled(t, got)
	})

	t.Run("exceeded max commit-wait snoozes when commit not checked cancels", func(t *testing.T) {
		state := &taxCommitWaitState{WaitSnoozes: taxCommitWaitMaxSnoozes, WaitSince: now.Add(-time.Hour)}
		_, got := taxCommitWaitOutcome(now, makeJob(taxCommitWaitMaxSnoozes, now.Add(-time.Hour), state), false, false)
		requireJobCanceled(t, got)
	})
}

func TestPSPReadsErrorOutcomeCancelsOnAuthLockout(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	lockout := &ccbillint.AuthLockoutError{
		Until: now.Add(time.Hour),
		Wait:  time.Hour,
		Cause: ccbillint.ErrDataLinkAuth,
	}
	got := pspReadsErrorOutcome(fmt.Errorf("read queued: %w", lockout))
	requireJobCanceled(t, got)
	var snooze *rivertype.JobSnoozeError
	require.False(t, errors.As(got, &snooze), "CCBill AuthLockoutError must not snooze in PSPReadsWorker")

	plain := errors.New("db hiccup")
	require.ErrorIs(t, pspReadsErrorOutcome(plain), plain)
}

func TestDurableObligationsDoNotCancelWhenOptionalRuntimeDepMissing(t *testing.T) {
	// MerchantUsagePurgeWorker with DB wired but nil EventStore must retry, not cancel.
	err := (MerchantUsagePurgeWorker{DB: &db.DB{}}).Work(t.Context(), &river.Job[merchants.UsagePurgeArgs]{
		Args: merchants.UsagePurgeArgs{MerchantID: uuid.New()},
	})
	require.Error(t, err)
	var cancel *rivertype.JobCancelError
	require.False(t, errors.As(err, &cancel), "missing EventStore on worker pod must not permanently cancel durable usage purge")
}

func TestPSPTransactionsAndConvergeAndCardUpdateOutcomes(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	lockout := &ccbillint.AuthLockoutError{
		Until: now.Add(time.Hour),
		Wait:  time.Hour,
		Cause: ccbillint.ErrDataLinkAuth,
	}
	pacing := stubPacingBackoffErr{until: now.Add(20 * time.Minute)}
	plain := errors.New("transient network error")

	t.Run("PSPTransactionsWorker outcome", func(t *testing.T) {
		requireJobCanceled(t, pspTransactionsOutcome(fmt.Errorf("txns: %w", lockout), now))
		requireJobCanceled(t, pspTransactionsOutcome(fmt.Errorf("txns: %w", rails.ErrKeyRefused), now))
		requireJobSnoozed(t, pspTransactionsOutcome(pacing, now), 20*time.Minute)
		require.ErrorIs(t, pspTransactionsOutcome(plain, now), plain)
	})

	t.Run("SubscriptionConvergeWorker outcome", func(t *testing.T) {
		log := slog.New(slog.DiscardHandler)
		requireJobCanceled(t, subscriptionConvergeOutcome(t.Context(), log, lockout, now))
		requireJobCanceled(t, subscriptionConvergeOutcome(t.Context(), log, rails.ErrKeyRefused, now))
		requireJobSnoozed(t, subscriptionConvergeOutcome(t.Context(), log, pacing, now), 20*time.Minute)
		require.ErrorIs(t, subscriptionConvergeOutcome(t.Context(), log, plain, now), plain)
	})

	t.Run("NMICardUpdateWorker outcome", func(t *testing.T) {
		requireJobCanceled(t, nmiCardUpdateOutcome(lockout))
		requireJobCanceled(t, nmiCardUpdateOutcome(rails.ErrKeyRefused))
		var snooze *rivertype.JobSnoozeError
		require.True(t, errors.As(nmiCardUpdateOutcome(stubPacingBackoffErr{until: time.Now().Add(10 * time.Second)}), &snooze))
		require.ErrorIs(t, nmiCardUpdateOutcome(plain), plain)
	})
}

type stubHeldRail struct {
	rails.StaticRail
	held *psphold.Held
}

func (s *stubHeldRail) CheckArmed(context.Context, rails.PSPTarget) (bool, error) {
	if s.held != nil {
		return false, s.held
	}
	return true, nil
}
func (s *stubHeldRail) CheckWritable(context.Context, rails.PSPTarget) error { return nil }

func TestCheckPSPHeldInScopeGeneralizedBeyondNMI(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	psp := uuid.New()

	for _, rail := range []models.Rail{models.RailNMI, models.RailStripe, models.RailCCBill} {
		t.Run(string(rail), func(t *testing.T) {
			want := psphold.Missing(mid.UUID(), psp, "primary", string(rail), "secret")
			reg := rails.NewRegistry(
				&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailNMI)},
				&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailStripe)},
				&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailCCBill)},
			)
			// Replace the rail under test with a held rail.
			switch rail {
			case models.RailNMI:
				reg = rails.NewRegistry(
					&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailNMI), held: want},
					&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailStripe)},
					&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailCCBill)},
				)
			case models.RailStripe:
				reg = rails.NewRegistry(
					&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailNMI)},
					&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailStripe), held: want},
					&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailCCBill)},
				)
			case models.RailCCBill:
				reg = rails.NewRegistry(
					&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailNMI)},
					&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailStripe)},
					&stubHeldRail{StaticRail: rails.StaticRailFor(models.RailCCBill), held: want},
				)
			}

			got := checkPSPHeldInScope(t.Context(), nil, reg, mid, psp)
			require.NotNil(t, got, "rail %s hold must be detected", rail)
			require.Equal(t, string(rail), got.Rail)
			require.Equal(t, psp, got.PSPID)
		})
	}
}

func TestCustomerNoticeOutcomeDoesNotSnoozeForeverOnUnclassifiedErrors(t *testing.T) {
	job := &river.Job[notice.Args]{
		JobRow: &rivertype.JobRow{Metadata: []byte(`{"snoozes":0}`)},
		Args:   notice.Args{MerchantID: uuid.New(), EventID: "evt_1"},
	}
	log := slog.New(slog.DiscardHandler)

	t.Run("known holds and transient errors still snooze", func(t *testing.T) {
		for _, err := range []error{
			messages.ErrHeld,
			messages.ErrDirectory,
			messages.ErrNoContact,
			merchantdocs.ErrUnavailable,
			transient.ErrUnavailable,
		} {
			got := customerNoticeOutcome(t.Context(), log, job, err)
			requireJobSnoozed(t, got, time.Minute)
		}
	})

	t.Run("unclassified permanent error returns directly for bounded River retries and tolerates nil job", func(t *testing.T) {
		perm := errors.New("invalid template rendering bug")
		got := customerNoticeOutcome(t.Context(), log, job, perm)
		var snooze *rivertype.JobSnoozeError
		require.False(t, errors.As(got, &snooze), "unclassified permanent error must not snooze forever")
		require.ErrorIs(t, got, perm)

		// Guard nil job (L3).
		require.ErrorIs(t, customerNoticeOutcome(t.Context(), log, nil, perm), perm)
		requireJobSnoozed(t, customerNoticeOutcome(t.Context(), log, nil, messages.ErrDirectory), time.Minute)
	})
}

func TestWorkersCancelOnUnwiredDependenciesAndInvalidArgs(t *testing.T) {
	ctx := t.Context()

	requireJobCanceled(t, (&EventNoticeWorker{}).Work(ctx, &river.Job[eventnotice.Args]{Args: eventnotice.Args{MerchantID: uuid.New()}}))
	requireJobCanceled(t, (&SubscriptionConvergeWorker{}).Work(ctx, &river.Job[SubscriptionConvergeArgs]{Args: SubscriptionConvergeArgs{MerchantID: uuid.New()}}))
	requireJobCanceled(t, (&ProviderObjectObserveWorker{}).Work(ctx, &river.Job[jobargs.ProviderObjectObserveArgs]{Args: jobargs.ProviderObjectObserveArgs{MerchantID: uuid.New(), PSPID: uuid.New(), ObjectKind: "price", Ref: "price_1"}}))
	requireJobCanceled(t, (&ProviderObjectObserveWorker{}).Work(ctx, &river.Job[jobargs.ProviderObjectObserveArgs]{Args: jobargs.ProviderObjectObserveArgs{}}))
	requireJobCanceled(t, (&TaxCommitWorker{}).Work(ctx, &river.Job[jobargs.TaxCommitArgs]{Args: jobargs.TaxCommitArgs{MerchantID: uuid.New(), InvoiceID: uuid.New()}}))
	requireJobCanceled(t, (&TaxReverseWorker{}).Work(ctx, &river.Job[jobargs.TaxReverseArgs]{Args: jobargs.TaxReverseArgs{MerchantID: uuid.New(), InvoiceID: uuid.New(), InvoiceVoid: true}}))
	requireJobCanceled(t, (&NMICardUpdateWorker{}).Work(ctx, &river.Job[webhooks.NMICardUpdateArgs]{Args: webhooks.NMICardUpdateArgs{MerchantID: uuid.New(), PSPID: uuid.New(), Vault: "v1"}}))
	requireJobCanceled(t, (&ProviderRefreshWorker{}).Work(ctx, &river.Job[ProviderRefreshRequestArgs]{Args: ProviderRefreshRequestArgs{MerchantID: uuid.New()}}))
	requireJobCanceled(t, (&PacedProviderRefreshWorker{}).Work(ctx, &river.Job[PacedProviderRefreshArgs]{Args: PacedProviderRefreshArgs{MerchantID: uuid.New(), PSPID: uuid.New()}}))
	requireJobCanceled(t, (&PSPHistoryWorker{}).Work(ctx, &river.Job[reconcile.PSPHistoryArgs]{Args: reconcile.PSPHistoryArgs{MerchantID: uuid.New(), PSPID: uuid.New()}}))
	requireJobCanceled(t, (&PSPVaultHydrationWorker{}).Work(ctx, &river.Job[reconcile.PSPVaultHydrationArgs]{Args: reconcile.PSPVaultHydrationArgs{MerchantID: uuid.New(), PSPID: uuid.New()}}))
	requireJobCanceled(t, (&PSPResidualSweepWorker{}).Work(ctx, &river.Job[reconcile.PSPResidualSweepArgs]{Args: reconcile.PSPResidualSweepArgs{MerchantID: uuid.New(), PSPID: uuid.New()}}))
	requireJobCanceled(t, (&PSPTransactionsWorker{}).Work(ctx, &river.Job[reconcile.PSPTransactionsArgs]{Args: reconcile.PSPTransactionsArgs{MerchantID: uuid.New(), PSPID: uuid.New()}}))
	requireJobCanceled(t, (&PSPReadsWorker{}).Work(ctx, &river.Job[jobargs.PSPReadsArgs]{Args: jobargs.PSPReadsArgs{MerchantID: uuid.New(), PSPID: uuid.New()}}))
	requireJobCanceled(t, (&CCBillHistoryWorker{}).Work(ctx, &river.Job[reconcile.CCBillHistoryArgs]{Args: reconcile.CCBillHistoryArgs{MerchantID: uuid.New(), PSPID: uuid.New()}}))
	requireJobCanceled(t, (MerchantSecretCleanupWorker{}).Work(ctx, &river.Job[merchants.SecretCleanupArgs]{Args: merchants.SecretCleanupArgs{MerchantID: uuid.New()}}))
	requireJobCanceled(t, (MerchantUsagePurgeWorker{}).Work(ctx, &river.Job[merchants.UsagePurgeArgs]{Args: merchants.UsagePurgeArgs{MerchantID: uuid.New()}}))
	requireJobCanceled(t, (&PriceMigrationNoticesWorker{}).Work(ctx, &river.Job[subscriptions.PriceMigrationNoticesArgs]{Args: subscriptions.PriceMigrationNoticesArgs{MerchantID: uuid.New(), PriceMigrationID: uuid.New()}}))
	requireJobCanceled(t, (&ContactErasureWorker{}).Work(ctx, &river.Job[destructive.DrainErasuresArgs]{Args: destructive.DrainErasuresArgs{MerchantID: uuid.New()}}))
	requireJobCanceled(t, (&IncidentNoticeWorker{}).Work(ctx, &river.Job[incidents.NoticeArgs]{Args: incidents.NoticeArgs{IncidentID: uuid.New()}}))
	requireJobCanceled(t, (&CustomerNoticeWorker{}).Work(ctx, &river.Job[notice.Args]{Args: notice.Args{MerchantID: uuid.New(), EventID: "evt_1"}}))
	requireJobCanceled(t, (&PSPImportWorker{}).Work(ctx, &river.Job[pspimport.JobArgs]{Args: pspimport.JobArgs{MerchantID: uuid.New(), ImportID: uuid.New()}}))
}

func TestTaxExternalJobErrorOutcomeAndTimeout(t *testing.T) {
	require.Equal(t, 30*time.Second, taxExternalJobTimeout)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	freshCreatedAt := now.Add(-5 * time.Minute)
	staleCreatedAt := now.Add(-taxRateLimitSnoozeMaxAge)

	for _, op := range []string{"commit", "reverse"} {
		t.Run(op+"/permanent_client_refusals_raise_incident_and_cancel", func(t *testing.T) {
			permanent := []error{
				&taxhttp.Error{Provider: "avalara", Operation: op, StatusCode: 400, Retryable: false, RetryAfter: 30 * time.Second},
				&taxhttp.Error{Provider: "avalara", Operation: op, StatusCode: 404, Retryable: false},
				&taxhttp.Error{Provider: "avalara", Operation: op, StatusCode: 422, Retryable: false},
				&taxhttp.Error{Provider: "avalara", Operation: op, StatusCode: 0, Message: "blocked address", Retryable: false},
			}
			for _, cause := range permanent {
				wrapped := fmt.Errorf("wrapped: %w", cause)
				incidentsRaised := 0
				got := resolveTaxExternalJobError(t.Context(), op, now, freshCreatedAt, wrapped, func(context.Context) error {
					incidentsRaised++
					return nil
				})
				requireJobCanceled(t, got, "permanent refusal %v must cancel immediately", cause)
				require.ErrorIs(t, got, cause)
				require.Equal(t, 1, incidentsRaised, "permanent refusal must raise High incident before canceling")

				// If incident persistence fails, do not silently cancel the obligation.
				dbErr := errors.New("postgres unavailable")
				gotFail := resolveTaxExternalJobError(t.Context(), op, now, freshCreatedAt, wrapped, func(context.Context) error {
					return dbErr
				})
				var cancel *rivertype.JobCancelError
				require.False(t, errors.As(gotFail, &cancel), "failed incident write must stay retryable rather than dropping obligation")
				require.ErrorIs(t, gotFail, dbErr)
			}
		})

		t.Run(op+"/auth_401_403_and_200_invalid_response_stay_retryable", func(t *testing.T) {
			recoverable := []error{
				&taxhttp.Error{Provider: "avalara", Operation: op, StatusCode: 401, Retryable: false},
				&taxhttp.Error{Provider: "avalara", Operation: op, StatusCode: 403, Retryable: false},
				&taxhttp.Error{Provider: "avalara", Operation: op, StatusCode: 200, Code: "invalid_response", Retryable: false},
			}
			for _, cause := range recoverable {
				incidentsRaised := 0
				got := resolveTaxExternalJobError(t.Context(), op, now, freshCreatedAt, cause, func(context.Context) error {
					incidentsRaised++
					return nil
				})
				var cancel *rivertype.JobCancelError
				var snooze *rivertype.JobSnoozeError
				require.False(t, errors.As(got, &cancel), "recoverable error %v must remain retryable", cause)
				require.False(t, errors.As(got, &snooze), "recoverable error %v must not snooze", cause)
				require.Zero(t, incidentsRaised)
				require.ErrorIs(t, got, cause)
			}
		})

		t.Run(op+"/429_with_retry_after_snoozes_capped_within_window_then_retries", func(t *testing.T) {
			rateLimited := &taxhttp.Error{
				Provider:   "avalara",
				Operation:  op,
				StatusCode: 429,
				Retryable:  true,
				RetryAfter: 45 * time.Second,
			}
			requireJobSnoozed(t, taxExternalJobErrorOutcome(op, now, freshCreatedAt, fmt.Errorf("wrapped: %w", rateLimited)), 45*time.Second)

			huge := &taxhttp.Error{
				Provider:   "avalara",
				Operation:  op,
				StatusCode: 429,
				Retryable:  true,
				RetryAfter: 2 * time.Hour,
			}
			requireJobSnoozed(t, taxExternalJobErrorOutcome(op, now, freshCreatedAt, huge), taxRateLimitSnoozeCap)

			// Past taxRateLimitSnoozeMaxAge, stop snoozing so River retries exhaust cleanly.
			expired := taxExternalJobErrorOutcome(op, now, staleCreatedAt, rateLimited)
			var snooze *rivertype.JobSnoozeError
			var cancel *rivertype.JobCancelError
			require.False(t, errors.As(expired, &snooze), "429 past snooze window must fall back to River retry")
			require.False(t, errors.As(expired, &cancel))
			require.ErrorIs(t, expired, rateLimited)
		})

		t.Run(op+"/retryable_5xx_or_429_without_retry_after_retries_normally", func(t *testing.T) {
			for _, err := range []error{
				&taxhttp.Error{Provider: "avalara", Operation: op, StatusCode: 503, Retryable: true},
				&taxhttp.Error{Provider: "avalara", Operation: op, StatusCode: 429, Retryable: true},
				errors.New("transient network reset"),
			} {
				got := taxExternalJobErrorOutcome(op, now, freshCreatedAt, err)
				var cancel *rivertype.JobCancelError
				var snooze *rivertype.JobSnoozeError
				require.False(t, errors.As(got, &cancel), "retryable error must not cancel")
				require.False(t, errors.As(got, &snooze), "error without RetryAfter must not snooze")
				require.ErrorIs(t, got, err)
			}
		})
	}
}
