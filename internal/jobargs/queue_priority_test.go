package jobargs

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

type captureWakeInserter struct {
	args river.JobArgs
	opts *river.InsertOpts
	now  func() time.Time
}

func (c *captureWakeInserter) Insert(_ context.Context, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	c.args = args
	c.opts = opts
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: 1}}, nil
}

func (c *captureWakeInserter) Retry(_ context.Context, _ int64) error { return nil }

func (c *captureWakeInserter) Now() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func TestQueueIsolationAndPriorities(t *testing.T) {
	t.Run("subscription_converge routes to dedicated converge queue with webhook ahead of background", func(t *testing.T) {
		webhookArgs := SubscriptionConvergeArgs{
			MerchantID:            uuid.New(),
			PSPID:                 uuid.New(),
			Rail:                  "nmi",
			SubscriptionReference: "sub-webhook",
			EventType:             "recurring.subscription.update",
		}
		webhookOpts := webhookArgs.InsertOpts()
		require.Equal(t, QueueConverge, webhookOpts.Queue)
		require.Equal(t, 2, webhookOpts.Priority)

		var capWebhook captureWakeInserter
		require.NoError(t, EnqueueWake(t.Context(), &capWebhook, webhookArgs, time.Second))
		require.Equal(t, QueueConverge, capWebhook.opts.Queue)
		require.Equal(t, 2, capWebhook.opts.Priority)

		bgArgs := SubscriptionConvergeArgs{
			MerchantID:            uuid.New(),
			PSPID:                 uuid.New(),
			Rail:                  "nmi",
			SubscriptionReference: "sub-gap",
		}
		bgOpts := bgArgs.InsertOpts()
		require.Equal(t, QueueConverge, bgOpts.Queue)
		require.Equal(t, 3, bgOpts.Priority)

		var capBG captureWakeInserter
		require.NoError(t, EnqueueWake(t.Context(), &capBG, bgArgs, time.Second))
		require.Equal(t, QueueConverge, capBG.opts.Queue)
		require.Equal(t, 3, capBG.opts.Priority)
	})

	t.Run("customer_converge routes to converge queue at lowest priority", func(t *testing.T) {
		opts := (CustomerConvergeArgs{}).InsertOpts()
		require.Equal(t, QueueConverge, opts.Queue)
		require.Equal(t, 4, opts.Priority)
	})

	t.Run("provider_object_observe stays on billing queue", func(t *testing.T) {
		var capObs captureWakeInserter
		require.NoError(t, EnqueueWake(t.Context(), &capObs, ProviderObjectObserveArgs{
			MerchantID: uuid.New(),
			PSPID:      uuid.New(),
			ObjectKind: "price",
			Ref:        "price_123",
		}, time.Second))
		require.Equal(t, Queue, capObs.opts.Queue)
		require.Equal(t, 2, capObs.opts.Priority)
	})

	t.Run("EnqueueWake schedules relative to the inserter clock", func(t *testing.T) {
		fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
		capClock := captureWakeInserter{now: func() time.Time { return fixed }}
		require.NoError(t, EnqueueWake(t.Context(), &capClock, ProviderObjectObserveArgs{
			MerchantID: uuid.New(),
			PSPID:      uuid.New(),
			ObjectKind: "price",
			Ref:        "price_clock",
		}, 0))
		require.True(t, capClock.opts.ScheduledAt.Equal(fixed.Add(WakeDebounce)))
	})

	t.Run("phase 1 and 2a psp jobs run on billing queue at highest priority", func(t *testing.T) {
		for name, opts := range map[string]river.InsertOpts{
			"psp_reads":    (PSPReadsArgs{}).InsertOpts(),
			"psp_history":  (PSPHistoryArgs{}).InsertOpts(),
			"psp_catch_up": (PSPCatchUpArgs{}).InsertOpts(),
		} {
			require.Equal(t, Queue, opts.Queue, name)
			require.Equal(t, 1, opts.Priority, name)
		}
		for name, opts := range map[string]river.InsertOpts{
			"psp_vault_hydration": (PSPVaultHydrationArgs{}).InsertOpts(),
			"psp_residual_sweep":  (PSPResidualSweepArgs{}).InsertOpts(),
		} {
			require.Equal(t, Queue, opts.Queue, name)
			require.Equal(t, 3, opts.Priority, name)
		}
	})
}
