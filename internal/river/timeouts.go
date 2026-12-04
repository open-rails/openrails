package riverjobs

import (
	"slices"
	"time"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/disputejob"
	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/pspreads"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/balancedeadline"

	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/convergejob"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents/wake"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/usagedelivery"
	"github.com/open-rails/openrails/internal/usageerasure"
)

// DefaultTimeout is an OpenRails job's budget: River cancels the job past it,
// and its rescuer returns a crashed one to work no sooner.
const DefaultTimeout = 10 * time.Minute

// RescueAfter is River's RescueStuckJobsAfter when the host sets none. A
// crashed job is rescued once it has run past both this and its timeout, so
// a long pass is never rescued while it runs inside its budget.
const RescueAfter = 10 * time.Minute

// kinds are OpenRails' job kinds and their timeouts. Provider refresh gets an
// hour, as does NMI history, PSP import gets two hours, and the billing pass
// uses its scan budgets.
var kinds = map[string]time.Duration{
	balancedeadline.Kind:                 DefaultTimeout,
	usagedelivery.Kind:                   DefaultTimeout,
	usageerasure.Kind:                    DefaultTimeout,
	money.KindUsageInvoices:              DefaultTimeout,
	money.KindUsageBalances:              DefaultTimeout,
	KindSubscriptionConverge:             DefaultTimeout,
	KindProviderObjectObserve:            DefaultTimeout,
	convergejob.Kind:                     DefaultTimeout,
	disputejob.MonitorKind:               DefaultTimeout,
	disputejob.ProtectionKind:            DefaultTimeout,
	merchantconfig.TierRefreshKind:       DefaultTimeout,
	incidents.NoticeKind:                 DefaultTimeout,
	billingfact.SendKind:                 DefaultTimeout,
	notice.JobKind:                       DefaultTimeout,
	eventnotice.Kind:                     DefaultTimeout,
	wake.Kind:                            DefaultTimeout,
	paymentmethods.KindStoredCardRefresh: DefaultTimeout,
	webhooks.KindNMICardUpdate:           DefaultTimeout,
	merchants.SecretCleanupArgs{}.Kind(): DefaultTimeout,
	merchants.UsagePurgeArgs{}.Kind():    DefaultTimeout,
	merchants.KindSettingsFollow:         time.Hour,
	destructive.DrainErasuresKind:        DefaultTimeout,
	KindCleanupExpiredData:               time.Hour,
	KindProviderRefreshRequested:         time.Hour,
	KindPacedProviderRefresh:             time.Hour,
	KindMerchantHealth:                   time.Hour,
	KindSignalRules:                      time.Hour,
	KindHoldRecheck:                      DefaultTimeout,
	KindReplicaSet:                       DefaultTimeout,
	controls.DueKind:                     DefaultTimeout,
	blocks.PlaceKind:                     DefaultTimeout,
	reconcile.KindCCBillHistory:          time.Hour,
	reconcile.KindPSPCatchUp:             time.Hour,
	pspreads.Kind:                        time.Hour,
	reconcile.KindPSPHistory:             time.Hour,
	reconcile.KindPSPTransactions:        time.Hour,
	KindStripeWebhookReconcile:           DefaultTimeout,
	KindBillingPass:                      BillingPassTimeout(),
	KindImport:                           2 * time.Hour,

	// A run sends at most a bounded number of pages, then queues the next.
	subscriptions.KindPriceMigrationNotices: DefaultTimeout,
}

// Timeout is kind's budget; zero for a kind that is not OpenRails'.
func Timeout(kind string) time.Duration { return kinds[kind] }

// Kinds are OpenRails' job kinds, sorted.
func Kinds() []string {
	out := make([]string, 0, len(kinds))
	for kind := range kinds {
		out = append(out, kind)
	}
	slices.Sort(out)
	return out
}

// WorkerDefaults is River's, with the kind's budget as the job's timeout:
// the client's JobTimeout is the host's, for its own workers.
type WorkerDefaults[T river.JobArgs] struct{ river.WorkerDefaults[T] }

func (WorkerDefaults[T]) Timeout(*river.Job[T]) time.Duration {
	var args T
	return Timeout(args.Kind())
}
