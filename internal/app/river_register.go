package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	btcust "github.com/open-rails/openrails/internal/custodians/basistheory"
	hscust "github.com/open-rails/openrails/internal/custodians/hyperswitch"
	"github.com/open-rails/openrails/internal/erasure"
	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/solana/pull"
	ccbillrail "github.com/open-rails/openrails/internal/rails/ccbill"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
	"github.com/open-rails/openrails/internal/reconcile"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// addBillingWorkersToRegistry adds billing workers to an existing worker registry.
// OpenRails' own River and the host fleet's RiverJobs use this registry.
func (r *Runtime) addBillingWorkersToRegistry(ctx context.Context, registry *river.Workers) error {
	workers := &workerSet{river: registry}
	if err := r.validateBillingWorkerRuntime(); err != nil {
		return err
	}
	// Workers that resolve per-merchant secrets need the merchants service, even
	// on embedded hosts that build no HTTP server. No-op when already set; a
	// failure to arm fails boot.
	if err := r.EnsureMerchantsService(ctx); err != nil {
		return fmt.Errorf("arm merchants service: %w", err)
	}

	clock := timeutil.FirstClock(r.Clock)
	// One registry feeds every worker that runs intents; IntentRunner builds
	// the same set, so per-type semantics never diverge.
	if err := addWorker(workers, &riverjobs.IncidentNoticeWorker{
		DB: r.DB, Channels: r.NoticeChannels, ConsoleURL: r.ConsoleURL, Log: r.Log, DeliveryFailures: r.incidentDeliveryFailures,
	}); err != nil {
		return fmt.Errorf("add incident notice worker: %w", err)
	}
	intentRegistry := r.buildIntentRegistry(clock)
	if r.Verifier == nil {
		r.Verifier = &reconcile.Verifier{
			DB: r.DB, Clock: clock, DeferDelete: r.DeferredDeletes,
			Builder:  r.PullClients(),
			Disputes: r.Disputes,
			VerifyObservedUnknowns: func(ctx context.Context, mid billing.MerchantID, ids []uuid.UUID) error {
				return r.IntentRunner().VerifyUnknownByIDs(merchant.WithID(ctx, mid), ids)
			},
			Log: r.Log,
		}
		r.Verifier.Start()
	}
	// A stale PSP's catch-up, queued by an import, a read that succeeds while
	// it is stale, and the due pass every hour.
	if err := addWorker(workers, &riverjobs.PSPCatchUpWorker{Verifier: r.Verifier}); err != nil {
		return fmt.Errorf("add PSP catch-up worker: %w", err)
	}
	refresh, paced := r.refreshWorkers(clock)
	if err := addWorker(workers, refresh); err != nil {
		return fmt.Errorf("add provider refresh worker: %w", err)
	}
	if err := addWorker(workers, paced); err != nil {
		return fmt.Errorf("add paced provider refresh worker: %w", err)
	}
	cleanupConfig := riverjobs.DefaultCleanupConfig()
	if err := addWorker(workers, &riverjobs.CleanupExpiredDataWorker{
		DB:          r.DB,
		RiverSchema: r.riverSchema(),
		Clock:       clock,
		Config:      cleanupConfig,
		Log:         r.Log,
	}); err != nil {
		return fmt.Errorf("add cleanup expired data worker: %w", err)
	}
	if err := addWorker(workers, r.CardRetentionWorker(clock)); err != nil {
		return fmt.Errorf("add card retention worker: %w", err)
	}
	// Stored cards a vault must be asked about: one refresh per card, queued on
	// an expired or reissued decline and ahead of each renewal.
	var updaters payments.AccountUpdaters
	if r.CollectionResolver != nil {
		updaters = r.CollectionResolver
	}
	if err := addWorker(workers, &riverjobs.StoredCardRefreshWorker{DB: r.DB, Clock: clock, Updaters: updaters, Intents: r.intentRunner(intentRegistry, clock), Lifecycle: r.SubscriptionLifecycleService, Log: r.Log}); err != nil {
		return fmt.Errorf("add stored card refresh worker: %w", err)
	}
	// Vaults an NMI Account Updater summary named, each read for its cards'
	// new details.
	nmiClients := r.NMIArmer()
	if err := addWorker(workers, &riverjobs.NMICardUpdateWorker{DB: r.DB, Updater: &nmirail.NMICardUpdater{DB: r.DB, Clock: clock, NMI: nmiClients, Lifecycle: r.SubscriptionLifecycleService, Log: r.Log}}); err != nil {
		return fmt.Errorf("add nmi card update worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.UsageErasureWorker{DB: r.DB}); err != nil {
		return fmt.Errorf("add usage erasure worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.BalanceDeadlineWorker{DB: r.DB, Ledger: r.LedgerService}); err != nil {
		return fmt.Errorf("add balance deadline worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.UsageBalancesWorker{DB: r.DB, Ledger: r.LedgerService}); err != nil {
		return fmt.Errorf("add usage balances worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.UsageBackfillWorker{
		DB:     r.DB,
		Ledger: r.LedgerService,
		FX:     r.FXProvider,
		Fair:   r.UsageSyncGate,
		Clock:  clock,
		Log:    r.Log,
	}); err != nil {
		return fmt.Errorf("add usage backfill worker: %w", err)
	}
	// A customer's convergence, queued by each mutation that changed it.
	if err := addWorker(workers, &riverjobs.CustomerConvergeWorker{
		DB: r.DB, Config: r.Config, Clock: clock,
	}); err != nil {
		return fmt.Errorf("add customer converge worker: %w", err)
	}
	// A PSP's dispute monitoring programs, queued by each chargeback and
	// fraud warning, and by a sale while one of its findings is open.
	if err := addWorker(workers, &riverjobs.DisputeMonitorWorker{DB: r.DB, Disputes: r.Disputes}); err != nil {
		return fmt.Errorf("add dispute monitor worker: %w", err)
	}
	// What a chargeback or fraud warning calls for, once the gates admit it.
	if err := addWorker(workers, &riverjobs.PaymentProtectionWorker{DB: r.DB, Disputes: r.Disputes}); err != nil {
		return fmt.Errorf("add payment protection worker: %w", err)
	}
	// The replica set's incidents, as its members' disagreement stands.
	if err := addWorker(workers, &riverjobs.ReplicaSetWorker{DB: r.DB, Log: r.Log}); err != nil {
		return fmt.Errorf("add replica set worker: %w", err)
	}
	// The rules over the signals, for merchants whose signals moved.
	if err := addWorker(workers, &riverjobs.SignalRulesWorker{DB: r.DB, Clock: clock, Merchants: r.Merchants}); err != nil {
		return fmt.Errorf("add signal rules worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.FastSignalRulesWorker{DB: r.DB, Clock: clock, Merchants: r.Merchants}); err != nil {
		return fmt.Errorf("add fast signal rules worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.UsageRollupWorker{DB: r.DB}); err != nil {
		return fmt.Errorf("add usage rollup worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.UsageRatingWorker{
		DB:     r.DB,
		Ledger: r.LedgerService,
		FX:     r.FXProvider,
		Fair:   r.UsageSyncGate,
		Clock:  clock,
		Log:    r.Log,
	}); err != nil {
		return fmt.Errorf("add usage rating worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.AllowanceFoldsWorker{DB: r.DB, Ledger: r.LedgerService}); err != nil {
		return fmt.Errorf("add allowance folds worker: %w", err)
	}
	// Health findings and timed access lapses, for merchants with activity.
	if err := addWorker(workers, &riverjobs.MerchantHealthWorker{
		DB: r.DB, Config: r.Config, Clock: clock,
	}); err != nil {
		return fmt.Errorf("add merchant health worker: %w", err)
	}
	// Accepted operations carry their own durable River lifecycle job.
	if err := addWorker(workers, &riverjobs.ProviderOperationWorker{
		DB: r.DB, Config: r.Config, Clock: clock, Runner: r.intentRunner(intentRegistry, clock),
		Log: r.Log,
	}); err != nil {
		return fmt.Errorf("add provider operation worker: %w", err)
	}
	// Webhook wake-ups: the coalesced per-subscription fetch-and-converge job
	// the Stripe/NMI subscription-state handlers enqueue.
	if err := addWorker(workers, &riverjobs.SubscriptionConvergeWorker{
		Registry:                     r.Rails,
		DB:                           r.DB,
		Config:                       r.Config,
		Rails:                        r.RailConfigs,
		Clock:                        clock,
		PriceService:                 r.PriceService,
		ProductService:               r.ProductService,
		SubscriptionRepo:             r.SubscriptionRepo,
		SubscriptionLifecycleService: r.SubscriptionLifecycleService,
		PaymentService:               r.PaymentService,
		Importer:                     r.PSPImporter,
		Contacts:                     r.Contacts,
		Log:                          r.Log,
	}); err != nil {
		return fmt.Errorf("add subscription converge worker: %w", err)
	}
	// Catalog objects a Stripe event announced, read by id.
	if err := addWorker(workers, &riverjobs.ProviderObjectObserveWorker{Catalogs: r.ProviderCatalogs, Log: r.Log}); err != nil {
		return fmt.Errorf("add provider object observe worker: %w", err)
	}
	// PSP imports: a read-only pull of a PSP, then its landing.
	if err := addWorker(workers, &riverjobs.PSPImportWorker{Importer: r.PSPImporter}); err != nil {
		return fmt.Errorf("add psp import worker: %w", err)
	}
	// One PSP's new transactions, read forward once a day.
	if err := addWorker(workers, &riverjobs.PSPTransactionsWorker{Verifier: r.Verifier, Rails: r.Rails}); err != nil {
		return fmt.Errorf("add psp transactions worker: %w", err)
	}
	// One PSP's transaction history, read back once after its subscriptions.
	if err := addWorker(workers, &riverjobs.PSPHistoryWorker{Verifier: r.Verifier, Rails: r.Rails}); err != nil {
		return fmt.Errorf("add psp history worker: %w", err)
	}
	// One PSP's customer vaults, streamed page-by-page in the background for
	// additive card metadata hydration and unambiguous payment method linking.
	if err := addWorker(workers, &riverjobs.PSPVaultHydrationWorker{Verifier: r.Verifier, Rails: r.Rails}); err != nil {
		return fmt.Errorf("add psp vault hydration worker: %w", err)
	}
	// Phase 3 post-history residual sweep: probes unread legacy-imported
	// canceled subscriptions with zero billing evidence after history completes.
	if err := addWorker(workers, &riverjobs.PSPResidualSweepWorker{Verifier: r.Verifier, Rails: r.Rails}); err != nil {
		return fmt.Errorf("add psp residual sweep worker: %w", err)
	}
	// One PSP's queued subscription reads, in its rail's batches.
	if err := addWorker(workers, &riverjobs.PSPReadsWorker{Verifier: r.Verifier, Rails: r.Rails}); err != nil {
		return fmt.Errorf("add psp reads worker: %w", err)
	}
	// A CCBill PSP's DataLink history, read back for what its imported
	// subscriptions did not record, a live account's a request an hour.
	if err := addWorker(workers, &riverjobs.CCBillHistoryWorker{DB: r.DB, Clock: clock, Pulls: r.Verifier.Builder}); err != nil {
		return fmt.Errorf("add ccbill history worker: %w", err)
	}
	// Each Stripe PSP's webhook endpoint, queued when the PSP or the boot's
	// configuration changes, at a superseded endpoint's retirement, and daily.
	if err := addWorker(workers, &riverjobs.StripeWebhookReconcileWorker{
		Rails:     r.Rails,
		DB:        r.DB,
		Config:    r.Config,
		Merchants: r.Merchants,
		Clock:     clock,
		Reload:    r.reloadMerchantConfig,
		Log:       r.Log,
	}); err != nil {
		return fmt.Errorf("add stripe webhook reconcile worker: %w", err)
	}
	// A merchant purge's Vault cleanup and event store deletion, queued with
	// the purge.
	if err := addWorker(workers, &riverjobs.MerchantSecretCleanupWorker{Merchants: r.Merchants}); err != nil {
		return fmt.Errorf("add merchant secret cleanup worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.MerchantUsagePurgeWorker{DB: r.DB}); err != nil {
		return fmt.Errorf("add merchant usage purge worker: %w", err)
	}
	// A merchant's settings change, followed into its work in flight; the
	// change's history entry queued it.
	if err := addWorker(workers, &riverjobs.SettingsFollowWorker{DB: r.DB, Ledger: r.LedgerService, Clock: clock, Reload: r.reloadMerchantConfig}); err != nil {
		return fmt.Errorf("add settings follow worker: %w", err)
	}
	// A merchant's notifications change, its kept contacts forgotten an hour
	// later as the configuration then served says; the change's history entry
	// queued it.
	if err := addWorker(workers, &riverjobs.ContactsForgetWorker{DB: r.DB, Destinations: r.NoticeChannels, Reload: r.reloadMerchantConfig}); err != nil {
		return fmt.Errorf("add contacts forget worker: %w", err)
	}
	// Customer notices: each fact's job, queued with it, told through the
	// merchant's destination.
	if err := addWorker(workers, &riverjobs.CustomerNoticeWorker{Messages: r.Messages, Log: r.Log}); err != nil {
		return fmt.Errorf("add customer notice worker: %w", err)
	}
	// A merchant's host told that its event log moved, queued with the facts.
	if err := addWorker(workers, &riverjobs.EventNoticeWorker{DB: r.DB, Client: eventnotice.NewClient(), Log: r.Log}); err != nil {
		return fmt.Errorf("add event notice worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.TaxCommitWorker{
		DB:         r.DB,
		Clock:      clock,
		Calculator: r.TaxCalculator,
		Log:        r.Log,
	}); err != nil {
		return fmt.Errorf("add tax commit worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.TaxReverseWorker{
		DB:         r.DB,
		Clock:      clock,
		Calculator: r.TaxCalculator,
		Log:        r.Log,
	}); err != nil {
		return fmt.Errorf("add tax reverse worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.ContactErasureWorker{Eraser: erasure.Eraser{DB: r.DB, Admissions: r.DestructiveAdmissions, Contacts: r.Contacts, Clock: r.Clock}}); err != nil {
		return fmt.Errorf("add contact erasure worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.CustomerErasureCleanupWorker{DB: r.DB, OnCustomerErased: r.OnCustomerErased}); err != nil {
		return fmt.Errorf("add customer erasure cleanup worker: %w", err)
	}
	if err := addWorker(workers, &riverjobs.PriceMigrationNoticesWorker{Migrations: r.PriceMigrationService}); err != nil {
		return fmt.Errorf("add price migration notices worker: %w", err)
	}
	// Usage invoices: due accounts billed, due collections queued as
	// operations; a full page continues in its own job.
	usage := &riverjobs.UsageInvoiceWorker{DB: r.DB, Ledger: r.LedgerService, Money: r.Collector, Config: r.Config, Clock: clock, Log: r.Log}
	if err := addWorker(workers, usage); err != nil {
		return fmt.Errorf("add usage invoice worker: %w", err)
	}
	// Every due scan, in turn, at the top of each hour. Renewals, retries and
	// lapses are critical: a day overdue fails job progress.
	dunning := r.DunningWorker(clock)
	// What a released control held runs now, not at the hour.
	if err := addWorker(workers, &riverjobs.MerchantDueWorker{Dunning: dunning}); err != nil {
		return fmt.Errorf("add merchant due worker: %w", err)
	}
	// The open holds, rechecked where their truth lives.
	truth := holds.Truth{PSPHeld: r.pspHeld, PlanOwnerUnheld: r.solanaPlanOwnerUnheld}
	if err := addWorker(workers, &riverjobs.HoldRecheckWorker{DB: r.DB, Truth: truth, Clock: clock, Log: r.Log}); err != nil {
		return fmt.Errorf("add hold recheck worker: %w", err)
	}
	// The provider facts a fixed cause held, placed again.
	if err := addWorker(workers, &riverjobs.OrphanPlaceWorker{DB: r.DB, Replay: r.WebhookDispatcher.Replay, PlaceTransactions: r.Verifier.PlaceTransactions, Clock: clock, Log: r.Log}); err != nil {
		return fmt.Errorf("add orphan place worker: %w", err)
	}
	creditExpiry := &riverjobs.CreditExpiryWorker{DB: r.DB, Ledger: r.LedgerService, Log: r.Log}
	delinquency := &riverjobs.DelinquencyWorker{DB: r.DB, Clock: clock, Log: r.Log}
	expiry := &riverjobs.CheckoutExpiryWorker{DB: r.DB, Checkouts: r.Checkouts, Pages: r.Collector, Clock: clock}
	storedCards := &riverjobs.StoredCardRefreshDueWorker{DB: r.DB, Clock: clock, Merchants: func() *merchants.Service { return r.Merchants }, Posture: r.Posture(), Tokens: r.CollectionResolver, Log: r.Log}
	renewalReminders := &riverjobs.RenewalRemindersWorker{DB: r.DB, Merchants: func() *merchants.Service { return r.Merchants }, Clock: clock, Log: r.Log}
	posting := &riverjobs.UsagePostingWorker{DB: r.DB, Ledger: r.LedgerService, Log: r.Log}
	periodEndCancels := &riverjobs.CancelAtPeriodEndWorker{DB: r.DB, Lifecycle: r.SubscriptionLifecycleService, Clock: clock, Log: r.Log}
	scans := []riverjobs.Scan{
		// A day's usage posts once its day ends, before anything bills it.
		{Kind: riverjobs.KindUsagePosting, Run: posting.Pass, DueBy: posting.DueBy},
		// Period-end cancellations whose paid period ended finalize before
		// dunning or renewals run.
		{Kind: riverjobs.KindCancelAtPeriodEnd, Run: periodEndCancels.Pass, DueBy: periodEndCancels.DueBy},
		{Kind: riverjobs.KindDunning, Run: dunning.Pass, DueBy: dunning.DueBy},
		{Kind: riverjobs.KindPSPReadRetry, Run: r.Verifier.RetryDue},
		{Kind: riverjobs.KindCreditExpiry, Run: creditExpiry.Pass, DueBy: creditExpiry.DueBy},
		{Kind: riverjobs.KindDelinquency, Run: delinquency.Pass},
		{Kind: riverjobs.KindCheckoutExpiry, Run: expiry.Pass, DueBy: expiry.DueBy},
		// Price migrations' provider-run subscribers entering their last period
		// before their move: each gets its push.
		{Kind: riverjobs.KindPriceMigrationPushes, Run: r.PriceMigrationService.ScanPushes},
	}
	commitsWorker := &riverjobs.CommitsWorker{DB: r.DB, Commits: r.Commits, Clock: clock, Log: r.Log}
	scans = append(scans,
		riverjobs.Scan{Kind: ledger.KindUsageInvoices, Run: usage.Pass, DueBy: usage.DueBy},
		riverjobs.Scan{Kind: riverjobs.KindCommits, Run: commitsWorker.Pass, DueBy: commitsWorker.DueBy},
		riverjobs.Scan{Kind: riverjobs.KindStoredCardRefreshDue, Run: storedCards.Pass},
		riverjobs.Scan{Kind: riverjobs.KindRenewalReminders, Run: renewalReminders.Pass},
		riverjobs.Scan{Kind: riverjobs.KindOperationWakes, Run: (&riverjobs.OperationWakes{DB: r.DB, Clock: clock, Log: r.Log}).Pass},
	)
	for i := range scans {
		scans[i].Timeout = riverjobs.ScanBudget(scans[i].Kind)
	}
	if err := addWorker(workers, &riverjobs.BillingPassWorker{DB: r.DB, Scans: scans, Clock: clock, Log: r.Log}); err != nil {
		return fmt.Errorf("add billing pass worker: %w", err)
	}
	r.riverCompositionMu.Lock()
	r.riverWorkers = workers.added
	r.riverCompositionMu.Unlock()
	return nil
}

// workerSet is a River registry and the workers added to it.
type workerSet struct {
	river *river.Workers
	added []any
}

// addWorker registers an OpenRails worker. Its timeout is its kind's budget,
// which job health reads; the client's JobTimeout is the host's.
func addWorker[T river.JobArgs](workers *workerSet, worker river.Worker[T]) error {
	var args T
	want := riverjobs.Timeout(args.Kind())
	if want == 0 {
		return fmt.Errorf("%s is not an OpenRails job kind", args.Kind())
	}
	if got := worker.Timeout(&river.Job[T]{JobRow: &rivertype.JobRow{Kind: args.Kind()}}); got != want {
		return fmt.Errorf("%s: timeout %s is not its kind's budget %s", args.Kind(), got, want)
	}
	if err := river.AddWorkerSafely(workers.river, jobLogged[T]{worker}); err != nil {
		return err
	}
	workers.added = append(workers.added, worker)
	return nil
}

// jobLogged logs its worker's job with the job's kind, id and attempt.
type jobLogged[T river.JobArgs] struct{ river.Worker[T] }

func (w jobLogged[T]) Work(ctx context.Context, job *river.Job[T]) error {
	return w.Worker.Work(logx.With(ctx, "job_kind", job.Kind, "job_id", job.ID, "attempt", job.Attempt), job)
}

// NMIArmer returns the store-armed NMI client resolver backed by this runtime.
func (r *Runtime) NMIArmer() *nmirail.NMIArmer {
	if r == nil {
		return nil
	}
	return &nmirail.NMIArmer{
		DB:          r.DB,
		MerchantsFn: func() *merchants.Service { return r.Merchants },
		Factory:     r.NMIClients,
		Log:         r.Log,
	}
}

// buildIntentRegistry registers the handler of every provider intent type.
func (r *Runtime) buildIntentRegistry(clock clockwork.Clock) *intents.Registry {
	// Every provider intent arms per merchant at drain time: NMI through
	// NMIArmer, CCBill and Stripe through RailConfigs.
	nmiClients := r.NMIArmer()
	cancels := intents.NewProviderCancelHandler(
		nmirail.NewNMICancelAdapter(r.DB, nmiClients, clock),
		striperail.NewStripeCancelAdapter(r.DB, r.RailConfigs, r.StripeClients, clock),
		ccbillrail.NewCCBillCancelAdapter(r.DB, r.RailConfigs, clock, r.ProviderEndpoints.CCBillDataLinkURL, r.DataLinkPacing()), // an unarmed rail parks
	)
	refunds := intents.NewRefundHandler(r.DB, clock,
		nmirail.NewRefundAdapter(r.DB, nmiClients, clock),
		striperail.NewRefundAdapter(r.DB, r.RailConfigs, clock, r.StripeClients),
		ccbillrail.NewCCBillRefundAdapter(r.DB, r.RailConfigs, clock, r.ProviderEndpoints.CCBillDataLinkURL, r.DataLinkPacing()),
	)
	tierChanges := intents.NewTierChangeHandler(
		checkout.NewNMITierChangeAdapter(r.Collector),
		checkout.NewStripeTierChangeAdapter(r.Collector),
		r.SolanaPlanChanges(clock),
	)
	rebill := nmirail.NewManualRebillHandler(r.DB, r.Config, nmiClients, clock)
	rebill.DeferDelete = newProviderCancelScheduler(r.DB, intents.OriginSystem, "terminal recurring recovery")
	invColHandler := checkout.NewInvoiceCollectionHandler(r.DB, r.MoneyCharger, r.CollectionResolver, r.Invoices, r.Posture(), clock)
	invColHandler.Breaker = r.Collector.Breaker()
	invColHandler.PSPDisarmed = r.PSPPostureDisarmed
	subColHandler := checkout.NewSubscriptionCollectionHandler(r.DB, r.CollectionResolver, r.Config, clock)
	subColHandler.Invoices = r.Invoices
	subColHandler.Breaker = r.Collector.Breaker()
	subColHandler.PSPDisarmed = r.PSPPostureDisarmed
	registry := intents.NewRegistry(
		nmirail.NewNMIRecurringConfirmationHandler(r.DB, nmiClients, clock),
		cancels,
		&nmirail.CardEditHandler{DB: r.DB, Resolver: nmiClients, Lifecycle: r.SubscriptionLifecycleService, Clock: clock},
		nmirail.NewNMIPaymentSourceUpdateHandler(r.DB, nmiClients, clock), // payment-method swap
		nmirail.NewNMISchedulePauseHandler(r.DB, nmiClients, clock),
		nmirail.NewNMIScheduleTakeoverHandler(r.DB, nmiClients, clock),
		refunds,
		striperail.NewStripeResumeHandler(r.DB, r.RailConfigs, r.StripeClients, clock),
		striperail.NewStripePaymentMethodDomainHandler(r.RailConfigs, r.StripeClients),
		rebill,
		// Invoice collection rides the intent ledger like every other money
		// mover.
		invColHandler,
		subColHandler,
		// Write-through kinds live with their domain services, which every
		// worker runtime has (validateBillingWorkerRuntime): an accepted
		// operation of an unregistered kind would never run.
		checkout.NewCardSaleIntentHandler(r.Log, r.Collector),
		checkout.NewInitialMembershipIntentHandler(r.Log, r.Collector, r.Rails),
		checkout.NewStripeSubscriptionItemHandler(r.Collector),
		tierChanges,
		// A price migration's moves carried to Stripe and NMI schedules, and
		// pushed Stripe schedules released on cancel.
		intents.NewPriceMigrationPushHandler(r.DB, r.PriceMigrationService),
		intents.NewPriceMigrationReleaseHandler(r.DB, r.PriceMigrationService, clock),
		// Durable user-initiated vault writes; a handler with no rail client
		// parks rather than fails.
		intents.NewMethodDeleteHandler(
			nmirail.NewMethodDeleteAdapter(r.DB, nmiClients, clock),
			func() *hscust.MethodDeleteAdapter {
				a := hscust.NewMethodDeleteAdapter(r.DB, r.Config, clock)
				a.ConfigFn = r.EffectiveConfig
				return a
			}(),
			btcust.NewMethodDeleteAdapter(r.DB, r.RailPaymentMethodService, clock),
		),
		// A declined card's vault, removed on the breaker's cleanup allowance.
		nmirail.NewNMIVaultDiscardHandler(nmiClients),
		nmirail.NewNMICardVaultHandler(r.DB, nmiClients, intents.NewStore(r.DB), r.Posture(), clock),
	)
	// An account-updater request is billed and may mint a vault token.
	if r.CollectionResolver != nil {
		registry.Register(&riverjobs.AccountUpdaterHandler{DB: r.DB, Clock: clock, Updaters: r.CollectionResolver, Lifecycle: r.SubscriptionLifecycleService, Policy: intents.DefaultBackoff, Log: r.Log})
	}
	// Solana recurring pull: signature write-ahead before the send, chain-read
	// verification after it. The verify leg reads the chain with the intent's
	// merchant-armed client.
	solanaPull := pull.Handler{DB: r.DB, Clock: clock, Lifecycle: r.SubscriptionLifecycleService, Store: intents.NewStore(r.DB), Log: r.Log}
	if r.SolanaCranker != nil {
		solanaPull.Cranker = r.SolanaCranker
		solanaPull.Gas = r.checkSolanaCrankerGas
	}
	if r.SolanaRPCResolver != nil {
		solanaPull.Chain = r.SolanaRPCResolver.ChainReader()
	}
	registry.Register(pull.NewHandler(solanaPull))
	return registry
}

// intentRunner builds a Runner over a registry. Its gate reads each merchant's
// write posture; a nil Config reads as readonly and parks everything.
func (r *Runtime) intentRunner(registry *intents.Registry, clock clockwork.Clock) *intents.Runner {
	runner := &intents.Runner{
		CardAbuseGuard:    r.CardAbuseGuard,
		CardFailureLedger: r.CardFailureLedger,
		Store:             intents.NewStore(r.DB),
		Registry:          registry,
		Rails:             r.Rails,
		Admissions:        r.DestructiveAdmissions,
		Clock:             clock,
		// Its writes, rebills and destructive arming: a change of them
		// holds or releases its operations on every node.
		Controls: r.Posture(),
		Log:      r.Log,
	}
	return runner
}

// Posture reads merchants' provider write postures.
func (r *Runtime) Posture() controls.View {
	return controls.View{DB: r.DB}
}

// DunningWorker is the billing pass's due scan, as the fleet runs it.
func (r *Runtime) DunningWorker(clock clockwork.Clock) *riverjobs.DunningWorker {
	w := &riverjobs.DunningWorker{DB: r.DB, Config: r.Config, Clock: clock, Rails: r.Rails, EngineCollections: r.Collector, Lifecycle: r.SubscriptionLifecycleService,
		DeferDelete: r.DeferredDeletes, Log: r.Log}
	if r.Verifier != nil {
		w.Readers = &r.Verifier.Builder
	}
	return w
}

// IntentRunner returns a Runner for synchronous enqueue+execute from request
// paths, over a fresh registry built like the workers'.
func (r *Runtime) IntentRunner() *intents.Runner {
	clock := timeutil.FirstClock(r.Clock)
	return r.intentRunner(r.buildIntentRegistry(clock), clock)
}

func (r *Runtime) validateBillingWorkerRuntime() error {
	if r == nil {
		return fmt.Errorf("runtime is required")
	}
	if r.DB == nil {
		return fmt.Errorf("billing worker runtime DB is required")
	}
	if r.Config == nil {
		return fmt.Errorf("billing worker runtime config is required")
	}
	if r.SubscriptionRepo == nil {
		return fmt.Errorf("billing worker runtime subscription service is required")
	}
	if r.CustomerSubscriptionService == nil {
		return fmt.Errorf("billing worker runtime user subscription service is required")
	}
	if r.SubscriptionLifecycleService == nil {
		return fmt.Errorf("billing worker runtime subscription lifecycle service is required")
	}
	if r.EntitlementService == nil {
		return fmt.Errorf("billing worker runtime entitlement service is required")
	}
	if r.WebhookDispatcher == nil {
		return fmt.Errorf("billing worker runtime webhook dispatcher is required")
	}
	if r.Collector == nil {
		return fmt.Errorf("billing worker runtime collector is required")
	}
	if r.RailPaymentMethodService == nil {
		return fmt.Errorf("billing worker runtime payment method service is required")
	}
	if r.Messages == nil {
		return fmt.Errorf("billing worker runtime customer messages are required")
	}
	return nil
}

// buildRiverPeriodicJobs declares the periodic passes whose gate this runtime
// opens.
func (r *Runtime) buildRiverPeriodicJobs(cfg *river.Config) []*river.PeriodicJob {
	var jobs []*river.PeriodicJob
	for _, p := range riverjobs.Periodics {
		jobs = append(jobs, r.periodicJob(cfg, p))
	}
	return jobs
}

// refreshWorkers are the provider refresh's workers: an operator request runs
// bounded window pulls, CCBill DataLink and reconciliation for the merchant,
// and a paced PSP's refresh (a live CCBill account) reads a request per slot
// of the runtime's DataLinkPacing.
func (r *Runtime) refreshWorkers(clock clockwork.Clock) (*riverjobs.ProviderRefreshWorker, *riverjobs.PacedProviderRefreshWorker) {
	refresh := &riverjobs.ProviderRefreshWorker{
		Rails:       r.Rails,
		DB:          r.DB,
		Config:      r.Config,
		Clock:       clock,
		Merchants:   r.Merchants, // per-merchant store-armed pulls
		DeferDelete: r.DeferredDeletes,
		Contacts:    r.Contacts,
		Verifier:    r.Verifier,
		Disputes:    r.Disputes,
		Signals:     r.Signals,
		RecoverUsagePayment: func(ctx context.Context, psp uuid.UUID, transaction string) error {
			mid, err := merchant.Require(ctx)
			if err != nil {
				return err
			}
			receipt, err := checkout.ReadObservedNMIUsageReceipt(ctx, r.Rails, mid.UUID(), psp, transaction)
			if err != nil {
				return err
			}
			_, err = r.Collector.RecoverObservedUsagePayment(ctx, receipt)
			var owned *checkout.UsageRecoveryOperationOwned
			if errors.As(err, &owned) {
				if wakeErr := intents.NewStore(r.DB).WakeOperation(ctx, owned.OperationID, clock.Now()); wakeErr != nil {
					return wakeErr
				}
			}
			return err
		},
		Log: r.Log,
	}
	return refresh, &riverjobs.PacedProviderRefreshWorker{Refresh: refresh}
}

// PullClients arms the merchant's read-only provider clients: what a pull,
// a PSP read and an incident action's re-check read the provider with.
func (r *Runtime) PullClients() reconcile.MerchantFetcherBuilder {
	if r.Verifier != nil {
		return r.Verifier.Builder
	}
	return reconcile.MerchantFetcherBuilder{Rails: r.Rails, Config: r.Config, Merchants: r.Merchants, DB: r.DB, Log: r.Log}
}
