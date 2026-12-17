package incidents

// The incident types. Each names who acts and what they do (Fix). A type
// raised anywhere is registered here (TestEveryRaisedTypeIsRegistered).
const (
	// ConfigInvalid: the merchant's configuration or catalog says something
	// OpenRails cannot use (a field, an account, a policy, a price without a
	// cadence, a catalog file at odds with console edits, a blocked price
	// migration, the payment page's address).
	ConfigInvalid = "config.invalid"
	// ConfigForeignDatabase: another database manages a webhook endpoint on a
	// PSP's Stripe account: two deployments, or a copy of this one, are wired
	// to it. One per PSP; its endpoints are left alone.
	ConfigForeignDatabase = "config.foreign_database"
	// ConfigPSPKeyMoved: a configuration load moved a PSP key to another
	// account, or an account to another key. One per merchant, an item per
	// key: replicas declaring different accounts under a key move it on each
	// load, and it stays one open incident.
	ConfigPSPKeyMoved = "config.psp_key_moved"
	// OrphanUnplaced: provider facts kept under the cause that stops OpenRails
	// placing them (blocks.Keep): an unmapped price, an unlinked customer, an
	// unknown charge or subscription. One per cause.
	OrphanUnplaced = "orphan.unplaced"
	// OrphanUnattributed: a provider subscription naming no plan or customer,
	// or billing several prices: no fix of a cause places it.
	OrphanUnattributed = "orphan.unattributed"
	// ProviderUnapplied: provider facts OpenRails could not apply: NMI
	// history on no subscription or an unknown schedule, a CCBill
	// reactivation.
	ProviderUnapplied = "provider.unapplied"
	// HoldControls: work waits on one of the merchant's controls (writes or
	// destructive arming). One per control, its subject (Control*).
	HoldControls = "hold.controls"
	// HoldBreaker: the destructive-action breaker tripped, the merchant's or
	// the deployment's. One per breaker class, its subject.
	HoldBreaker = "hold.breaker"
	// HoldErasures: the merchant's contact erasures passed their budget.
	HoldErasures = "hold.erasures"
	// ErasuresHeld: a contact erasure has waited a day for the customer
	// directory, which did not answer it (an item named by the erasure).
	ErasuresHeld = "erasures.held"
	// ErasuresCleanup: cleanup of a committed erasure has repeatedly failed.
	ErasuresCleanup = "erasures.cleanup"
	// HoldPSPCredentials: work waits for a PSP's credentials.
	HoldPSPCredentials = "hold.psp_credentials"
	// PSPUnavailable: a PSP has not answered for an hour.
	PSPUnavailable = "hold.psp_unavailable"
	// SolanaPlanOwner: no listed Solana cranker holds the key that owns a
	// plan (removed, or rotated away), so its pulls cannot be signed. Subject:
	// the key.
	SolanaPlanOwner = "hold.solana_plan_owner"
	// SolanaCranker: a Solana cranker cannot pay its fees (low on SOL).
	SolanaCranker = "solana.cranker"
	// PSPWebhooks: a PSP's webhooks fall silent, fail verification or miss
	// what its reads find (internal/signals' rules), its Stripe endpoint is
	// not registered, or a signed delivery was refused as a replay.
	PSPWebhooks = "psp.webhooks"
	// PSPStale: OpenRails cannot read a PSP, past its renewal deadline or with
	// refused credentials. One per PSP: the writes that act on its stale view
	// wait (HoldsPSPActing).
	PSPStale = "psp.stale"
	// ReplicasDisagree: the processes running OpenRails on this database
	// disagree: for the deployment, on its version or shared services, or
	// several run with no Redis; for a merchant, on what its provider writes
	// depend on.
	ReplicasDisagree = "replicas.disagree"
	// NoticesRefused: a merchant's notice destination refused a customer
	// notice for good.
	NoticesRefused = "notices.refused"
	// NoticesEndpoint: a merchant's customer notices wait: its destination is
	// misconfigured until a person fixes it, or has failed for a day (one
	// notice at a time calls it, the rest wait), or one notice has waited a
	// day for a reason of its own (an item named by its fact).
	NoticesEndpoint = "notices.endpoint"
	// LedgerUnbooked: a provider event the ledger could not book.
	LedgerUnbooked = "ledger.unbooked"
	// CardMissing: a saved card is gone from its vault or was never saved.
	CardMissing = "card.missing"
	// CardUpdater: a vault's account updater is refused, or an update it sent
	// could not be applied.
	CardUpdater = "card.updater"
	// OperationUnsettled: provider operations OpenRails cannot settle: stuck,
	// abandoned, of unknown outcome, released unconfirmed, answered after
	// they finished, or a Solana Pay reference it could no longer read.
	OperationUnsettled = "operation.unsettled"
	// RenewalStalled: renewals or endings held past their allowance, a
	// renewal the due pass could not bill, an NMI rebill that did not happen.
	RenewalStalled = "renewal.stalled"
	// RenewalAfterRefund: a renewal charged after its previous charge was fully refunded.
	RenewalAfterRefund = "renewal.after_refund"
	// SubscriptionTerms: a provider bills other terms than ours, off its
	// schedule or on unproven terms, or a subscription stays unverified.
	SubscriptionTerms = "subscription.terms"
	// ImportReview: an import's subscriptions no read can place, or that its
	// book ends while the provider holds them live.
	ImportReview = "import.review"
	// ChargeUnexpected: a provider-run bill charged more than its total, a
	// payment page took other than its total, or a customer paid after their
	// checkout or invoice closed.
	ChargeUnexpected = "charge.unexpected"
	// DriftDuplicateBilling: a customer (or accounts sharing an email) holds
	// overlapping live schedules or duplicate charges/purchases for one product.
	DriftDuplicateBilling = "drift.duplicate_billing"
	// DriftStillBillingCanceled: a locally ended subscription still has a live
	// schedule or recent charges at its provider with no peer live subscription.
	DriftStillBillingCanceled = "drift.still_billing_canceled"
	// DriftUnlinkedSchedule: a live provider schedule has no matching local
	// subscription row.
	DriftUnlinkedSchedule = "drift.unlinked_schedule"
	// DriftProviderEnded: a locally live subscription is ended, paused, or
	// absent at its provider.
	DriftProviderEnded = "drift.provider_ended"
	// DriftTermsMismatch: both local subscription and provider schedule are
	// live, but recurring amount, currency, cadence, or status disagree.
	DriftTermsMismatch = "drift.terms_mismatch"
	// DriftWrongAccount: one or more local subscriptions do not belong to the
	// configured provider account or subaccount (e.g., CCBill results="-4").
	DriftWrongAccount = "drift.wrong_account"
	// AccessMissing: a customer paid and holds no access.
	AccessMissing = "access.missing"
	// AccessUnjustified: access whose paid source is gone, refunded or out of
	// step with its grant.
	AccessUnjustified = "access.unjustified"
	// AccessRefunded: a refunded payment's access was not revoked.
	AccessRefunded = "access.refunded"
	// DisputesReview: a customer with disputes, payment protection waiting, or a
	// PSP's dispute rate past its program's threshold.
	DisputesReview = "disputes.review"
	// PaymentsFailing: new-card declines, rebill failures or system errors
	// rose, or NMI refused our account or our renewals (internal/signals'
	// rules).
	PaymentsFailing = "payments.failing"
	// PortalDegraded: client-side payment portal failures rose
	// (internal/signals' portal_client_failures rule).
	PortalDegraded = "portal.degraded"
	// DeploymentPaymentsFailing: deployment-wide payment processing errors rose
	// across merchants on a rail (internal/signals' deployment evaluation).
	DeploymentPaymentsFailing = "deployment.payments_failing"
	// DeploymentPortalDegraded: deployment-wide client-side payment portal
	// failures rose across merchants (internal/signals' deployment evaluation).
	DeploymentPortalDegraded = "deployment.portal_degraded"
	// UsageStoreBehind: the event store's usage total for a customer's period
	// is below what OpenRails already posted (a restore, lost ingestion), so
	// nothing more is posted or credited for it until the store catches up.
	// Subject: <customer>:<currency>:<period>.
	UsageStoreBehind = "usage.store_behind_postings"
	UsageRollupGap   = "usage.rollup_gap"
	// UsageOverbilled: usage that arrived after a posting left a posted line
	// owing less than posted under its allowances with overage charge, and
	// the meter's lines not yet posted could not take all of it off: the
	// customer is overbilled by what the evidence lists per line, which is
	// never credited back automatically. Subject: <customer>:<currency>:<period>.
	UsageOverbilled = "usage.overbilled"
	// UsageTotalOverflow: a customer's period total of a meter cell is past
	// what an int64 counts in micro-units (9.2 trillion units), so the
	// account's postings fail until a person bills the period another way.
	// Subject: <customer>:<currency>:<period>.
	UsageTotalOverflow = "usage.total_overflow"
	// UsageBatchExpired: a usage stream that had not settled for longer than
	// the event store keeps raw events sent its unsettled items; an earlier
	// attempt of them may have been stored and dropped since, so they were
	// refused usage_expired and are not billed. Subject: <stream>:<first>-<last>.
	UsageBatchExpired = "usage.batch_expired"
	// UsageRatingFailed: asynchronous rating of decoupled raw usage events
	// failed for one or more billable events (unknown customer_key, missing
	// value_property, ambiguous currency, or closed billing period); each
	// event is recorded in billing.usage_rating_failures. Subject: <event_type>.
	UsageRatingFailed = "usage.rating_failed"
	// InvariantViolation: an automated SQL invariant check detected corrupted
	// billing state for a merchant. While open, every provider write for that
	// merchant waits on the hold until the violation clears. Subject: invariant name.
	InvariantViolation = "invariant.violation"
)

// What a PSP read found that it could not apply itself: the pull engine's
// findings (internal/reconcile), one incident per record. A local correction
// that adopts what the PSP states is applied where it is found and raises
// nothing; what is left needs a person.
const (
	PullBillUnresolved        = "pull.bill.unresolved"
	PullChargeAfterCancel     = "pull.charge.after_cancel"
	PullChargeMissing         = "pull.charge.missing"
	PullChargeUnconfirmed     = "pull.charge.unconfirmed"
	PullDisputeChargeback     = "pull.dispute.chargeback"
	PullPaymentMethodMismatch = "pull.payment_method.mismatch"
	PullRefundMissing         = "pull.refund.missing"
	PullReversalUnlinked      = "pull.reversal.unlinked"
	PullSubscriptionStale     = "pull.subscription.evidence_stale"
)

const (
	operator    = "The merchant's operator: "
	deployment  = "The deployment's operator: "
	engineering = "Engineering: "
)

var registry = []Type{
	{Name: ConfigInvalid, Label: "Configuration OpenRails cannot use", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "correct the field, account, price or catalog entry the incident names; it resolves when the configuration is read again."},
	{Name: ConfigForeignDatabase, Label: "Another database uses this PSP's account", Severity: Critical, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "stop the other deployment, or give each its own Stripe account; once only this database uses the account (a restore whose source is gone for good), delete the other database's webhook endpoint or clear its openrails_database metadata at Stripe. The next endpoint pass resolves it."},
	{Name: ConfigPSPKeyMoved, Label: "A PSP key names another account", Severity: Medium, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix: operator + "check that each key the incident names now names the account meant, then resolve it; where several processes load the configuration and declare different accounts, each load moves the key again until they agree."},
	{Name: OrphanUnplaced, Label: "Provider facts OpenRails cannot place", Severity: Low, Audience: AudienceMerchant, Resolver: ByCondition, Kept: true, Grouped: true, Exclusive: true,
		Fix: operator + "map the provider price or link the provider customer; an unknown charge or subscription is placed when it appears. Discard one fact by dismissing its item with why."},
	{Name: OrphanUnattributed, Label: "Provider subscription naming no plan or customer", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition, Exclusive: true,
		Fix: operator + "give the provider's subscription its plan and customer at the provider, or end it there; it is placed when read again."},
	{Name: ProviderUnapplied, Label: "Provider facts OpenRails could not apply", Severity: Medium, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix: operator + "apply each at the provider or in OpenRails by hand, then resolve it, or dismiss it with why."},
	{Name: HoldControls, Label: "Work waits for the merchant's controls", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition, Hold: HoldsControl, Exclusive: true,
		Fix:     operator + "raise the control the incident names (writes or destructive arming) once the waiting work should run, or release (release_held) or discard (discard_held) the operations it holds.",
		Actions: []Action{ActionReleaseHeld, ActionDiscardHeld}},
	{Name: HoldBreaker, Label: "Destructive actions tripped their breaker", Severity: Critical, Audience: AudienceMerchant, Resolver: ByTimeout, Hold: HoldsDestructive, Deployment: true, Everywhere: true,
		Fix: operator + "review the destructive actions that tripped it; it ends a day after the trip, or when another authorized person resolves it. The deployment's: its operator."},
	{Name: HoldErasures, Label: "Contact erasures over their budget wait", Severity: High, Audience: AudienceMerchant, Resolver: ByPerson, Hold: HoldsErasures,
		Fix: operator + "review the waiting contact erasures; a person other than the one whose erasure opened it, holding merchant:customer:manage, resolves it, and they run."},
	{Name: ErasuresHeld, Label: "Contact erasures wait for the customer directory", Severity: High, Audience: AudienceOps, Resolver: ByRecovery,
		Fix: deployment + "restore the customer directory the host reads (its directory service or AuthKit); each erasure an item names is tried again every ten minutes, and its item clears when it runs."},
	{Name: ErasuresCleanup, Label: "Customer erasure cleanup needs attention", Severity: High, Audience: AudienceOps, Resolver: ByRecovery,
		Fix: deployment + "check the worker errors and restore the network or customer erasure callback that failed. Cleanup retries every ten minutes and clears the item when it succeeds."},
	{Name: HoldPSPCredentials, Label: "Work waits for a PSP's credentials", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition, Hold: HoldsPSP,
		Fix: operator + "update the PSP's credentials; the waiting work then runs in order."},
	{Name: PSPUnavailable, Label: "PSP not answering", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition, Hold: HoldsPSP,
		Fix: operator + "check the PSP's status and the network to it; what waits runs once it answers again."},
	{Name: SolanaPlanOwner, Label: "Solana plan owned by no listed cranker", Severity: High, Audience: AudienceOps, Resolver: ByCondition, Hold: HoldsSolanaPlan,
		Fix: deployment + "list a cranker holding the plan owner's key in solana.crankers again; its pulls then run."},
	{Name: SolanaCranker, Label: "Solana cranker low on SOL", Severity: High, Audience: AudienceOps, Resolver: ByCondition, Exclusive: true,
		Fix: deployment + "top the cranker up with SOL; pulls resume once a pass finds it funded."},
	{Name: PSPWebhooks, Label: "A PSP's webhooks are not arriving or not trusted", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "register the PSP's webhook endpoint and check its delivery and signing secret; rotate the secret when a replay was refused."},
	{Name: PSPStale, Label: "PSP data is out of date", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition, Hold: HoldsPSPActing,
		Fix: operator + "fix what the incident names (credentials, connection); it resolves once the PSP is read again and its gap caught up."},
	{Name: ReplicasDisagree, Label: "Replicas disagree", Severity: High, Audience: AudienceOps, Resolver: ByCondition, Deployment: true, Hold: HoldsWrites,
		Fix: deployment + "run one version, one configuration and one Redis on every process sharing this database; it resolves when they agree."},
	{Name: NoticesEndpoint, Label: "Customer notices wait for their destination", Severity: High, Audience: AudienceMerchant, Resolver: ByRecovery,
		Fix: operator + "fix the destination an item names (its URL, producer, signing secret or receiver), or what keeps the notice an item names from it (its payload at the receiver, the customer directory, the merchant's configuration); one notice at a time tries it again at most hourly, and every notice at once when its configuration changes or this is resolved; each item clears when its notices are delivered."},
	{Name: NoticesRefused, Label: "Customer notices refused by their destination", Severity: Medium, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix: operator + "correct the notice destination (its producer, or the customers it knows) so it takes the notice the incident names, then resolve it; a refused notice is not sent again."},
	{Name: LedgerUnbooked, Label: "Provider event the ledger could not book", Severity: High, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix: engineering + "book the event the incident names, or run the command it names, then resolve it."},
	{Name: CardMissing, Label: "Saved card missing from its vault", Severity: High, Audience: AudienceMerchant, Resolver: ByRecovery,
		Fix: operator + "ask the customer for a new card; it resolves when one is saved."},
	{Name: CardUpdater, Label: "Card updates refused or unapplied", Severity: Medium, Audience: AudienceMerchant, Resolver: ByRecovery,
		Fix: operator + "grant the vault's account updater, or review the update the incident names, then resolve it."},
	{Name: OperationUnsettled, Label: "Provider operations OpenRails cannot settle", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition, Exclusive: true,
		Fix:     operator + "check each operation at the provider; a stuck one runs or is canceled (cancel_operation), an unknown one settles from the provider's answer. An unresolved NMI sale is confirmed with its NMI transaction (confirm_sale) or, when NMI shows none, released (release_sale).",
		Actions: []Action{ActionCancelOperation, ActionConfirmSale, ActionReleaseSale}},
	{Name: RenewalStalled, Label: "Renewals not billing", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "for an elapsed OpenRails renewal, charge from now (charge_from_now) to pass over elapsed periods unbilled and charge for the renewal from now, with normal dunning on decline. Or end the subscription (end_subscription) as a merchant cancel: access ends now and the cancel counts against the destructive breaker. For other items, lift what holds the renewal or check the provider for the missing rebill.",
		Actions: []Action{ActionChargeFromNow, ActionEndSubscription}},
	{Name: RenewalAfterRefund, Label: "Renewal charged after a full refund", Severity: Medium, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix: operator + "the renewal charged as designed after its previous charge was fully refunded. If the refund meant the customer was leaving, refund this charge and cancel the subscription. Otherwise dismiss the item."},
	{Name: SubscriptionTerms, Label: "Provider bills other or unproven terms", Severity: Medium, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "read the provider's terms for the subscriptions named and correct the price or the provider's schedule."},
	{Name: ImportReview, Label: "Imported subscriptions to review", Severity: Medium, Audience: AudienceMerchant, Resolver: ByCondition, Exclusive: true,
		Fix: operator + "review the import's records: place what no read can, decide each conflict, then apply."},
	{Name: ChargeUnexpected, Label: "Customer charged other than owed", Severity: High, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix:     operator + "refund the charge (refund_charge), or keep it on the customer's balance and dismiss the item saying why.",
		Actions: []Action{ActionRefundCharge}},
	{Name: DriftDuplicateBilling, Label: "Customer billed twice", Severity: Critical, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "cancel the duplicate and issue prepaid credit for the full overlap (credit_and_takeover), cancel and refund its most recent charge within the last month (cancel_and_refund), cancel only the duplicate schedule without refunding (cancel_provider_schedule), refund an extra charge (refund_charge), or dismiss the item saying why.",
		Actions: []Action{ActionCancelAndRefund, ActionCancelProviderSchedule, ActionCreditAndTakeover, ActionRefundCharge}},
	{Name: DriftStillBillingCanceled, Label: "Canceled subscription still billing at provider", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "revive the local subscription to match the provider (adopt_or_revive), stop the provider schedule without refunding (cancel_provider_schedule), stop and refund the most recent post-cancel charge within the last month (cancel_and_refund), or dismiss the item saying why.",
		Actions: []Action{ActionAdoptOrRevive, ActionCancelProviderSchedule, ActionCancelAndRefund}},
	{Name: DriftUnlinkedSchedule, Label: "Provider bills an unlinked subscription", Severity: Critical, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "adopt the provider schedule into the local book (adopt_or_revive), stop it at the provider without refunding (cancel_provider_schedule), stop and refund its most recent charge within the last month (cancel_and_refund), or dismiss the item saying why.",
		Actions: []Action{ActionAdoptOrRevive, ActionCancelProviderSchedule, ActionCancelAndRefund}},
	{Name: DriftProviderEnded, Label: "Subscription ended, paused, or absent at provider", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "apply the provider's ended state locally (adopt_or_revive), or dismiss the item saying why.",
		Actions: []Action{ActionAdoptOrRevive}},
	{Name: DriftTermsMismatch, Label: "Provider schedule differs from local terms", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "adopt the provider schedule's recurring terms locally (adopt_or_revive), stop the provider schedule (cancel_provider_schedule), or dismiss the item saying why.",
		Actions: []Action{ActionAdoptOrRevive, ActionCancelProviderSchedule}},
	{Name: DriftWrongAccount, Label: "Subscriptions not on configured provider account", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "check whether these subscriptions belong to another subaccount in Settings › Payment providers; once added, re-reading resolves them automatically. Otherwise end each subscription as provider_ended (end_subscription) to preserve history and revoke stale access, or soft-delete zero-payment legacy import errors (soft_delete_subscription).",
		Actions: []Action{ActionEndSubscription, ActionSoftDeleteSubscription}},
	{Name: AccessMissing, Label: "Paid without access", Severity: Critical, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "grant the access paid for (grant_access); OpenRails repairs what it can prove and leaves the rest here.",
		Actions: []Action{ActionGrantAccess}},
	{Name: AccessUnjustified, Label: "Access without a paid source", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "revoke the access (revoke_access), or legitimize it with a grant (grant_access); OpenRails repairs what it can prove.",
		Actions: []Action{ActionRevokeAccess, ActionGrantAccess}},
	{Name: AccessRefunded, Label: "Refunded payment's access not revoked", Severity: Medium, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix:     operator + "revoke the access the refund paid for (revoke_access), or keep it and dismiss it saying why.",
		Actions: []Action{ActionRevokeAccess}},
	{Name: DisputesReview, Label: "Disputes need attention", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "review the customer's disputes, answer the waiting protections, or act on the PSP's dispute rate."},
	{Name: PaymentsFailing, Label: "Payments failing", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "check the PSP and the traffic behind the spike the incident names (card testing, an outage, a decline wave)."},
	{Name: PortalDegraded, Label: "Payment portal failing in browsers", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "check the checkout page, CSP headers, and payment provider scripts for the surface, driver, and reason the incident names; it resolves once client failures drop below threshold."},
	{Name: DeploymentPaymentsFailing, Label: "Payments failing across deployment", Severity: Critical, Audience: AudienceOps, Resolver: ByCondition, Deployment: true,
		Fix: deployment + "check the payment rail's status, shared gateway configuration, and network connectivity for the rail the incident names; it resolves once the deployment error rate drops below threshold."},
	{Name: DeploymentPortalDegraded, Label: "Payment portal failing across deployment", Severity: Critical, Audience: AudienceOps, Resolver: ByCondition, Deployment: true,
		Fix: deployment + "check the hosted payment page, billing-ui assets, CSP headers, and payment provider scripts for the driver and reason the incident names; it resolves once deployment client failures drop below threshold."},
	{Name: UsageStoreBehind, Label: "Usage store behind posted usage", Severity: High, Audience: AudienceOps, Resolver: ByCondition,
		Fix: deployment + "check the event store for a restore or lost ingestion; the customer's usage posts again once its total reaches what was posted."},
	{Name: UsageRollupGap, Label: "Usage rollup blocked by missing data", Severity: Critical, Audience: AudienceOps, Resolver: ByPerson, Deployment: true,
		Fix: deployment + "restore a consistent event-store backup, or verify and restore the raw usage and the contribution already counted for the named window, then run `openrails usage recheck-restored-window TABLE WINDOW_START`."},
	{Name: UsageOverbilled, Label: "Customer overbilled for usage", Severity: Medium, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix: operator + "refund or credit the customer the overbilled quantity each line of the evidence lists, at that line's price; OpenRails never credits a posted line back."},
	{Name: UsageTotalOverflow, Label: "Usage total past what OpenRails counts", Severity: High, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix: operator + "bill the period's usage another way (its total is past 9.2 trillion units of the meter), and meter it in a larger unit from now on; the account's postings fail while the period is read (retention.UsageReadWindow), so its lapsed grants stay unexpired and its merchant cannot be purged."},
	{Name: UsageBatchExpired, Label: "Usage refused as expired", Severity: High, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix: operator + "find why the host's gate did not settle its usage for that long (an outage, a stopped process kept with its outbox); the refused items are kept in the event store with their code."},
	{Name: UsageRatingFailed, Label: "Raw usage events failed rating", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "inspect GET /v1/usage/rating-failures for the unrated raw events (unknown customer_key, missing meter value_property, ambiguous currency, or closed billing period), fix the underlying customer, catalog, or producer issue, and re-submit or re-rate."},
	{Name: InvariantViolation, Label: "Billing invariant violation", Severity: Critical, Audience: AudienceOps, Resolver: ByCondition, Hold: HoldsWrites,
		Fix: engineering + "inspect the violated invariant and sample IDs with `openrails audit`, repair the corrupted state, and re-run the health pass; writes resume once the invariant returns zero violations."},

	{Name: PullBillUnresolved, Label: "Provider receipt on no schedule", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "find the schedule the provider receipt paid at the provider; it resolves when a read places it, or dismiss it saying why."},
	{Name: PullChargeAfterCancel, Label: "Provider charged after cancellation", Severity: Critical, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix:     operator + "refund the charge (refund_charge), or dismiss it saying why.",
		Actions: []Action{ActionRefundCharge}},
	{Name: PullChargeMissing, Label: "Provider charge not recorded", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "fix what stops OpenRails recording the charge (the incident names it): its customer, its price or its operation; a read then records it."},
	{Name: PullChargeUnconfirmed, Label: "CCBill rebill unconfirmed", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "check the rebill at CCBill; a read that lists it resolves it."},
	{Name: PullDisputeChargeback, Label: "Chargeback on a live subscription", Severity: Critical, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix:     operator + "revoke the subscription's access (revoke_access), or fight the dispute at the provider and dismiss it saying why.",
		Actions: []Action{ActionRevokeAccess}},
	{Name: PullPaymentMethodMismatch, Label: "Card differs at the provider", Severity: Medium, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "check the card at the provider; a read that can adopt it does."},
	{Name: PullRefundMissing, Label: "Provider refund not recorded", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "fix what stops OpenRails recording the refund (the incident names it); a read then records it."},
	{Name: PullReversalUnlinked, Label: "Reversal of an unknown sale", Severity: High, Audience: AudienceMerchant, Resolver: ByCondition,
		Fix: operator + "find the sale it reverses at the provider, then dismiss it saying why."},
	{Name: PullSubscriptionStale, Label: "Cancellation withheld on old evidence", Severity: High, Audience: AudienceMerchant, Resolver: ByPerson,
		Fix: operator + "check the subscription at the provider: a read with fresh evidence ends it, or dismiss it saying why."},
}

// The controls a hold.controls incident is about, its subject.
const (
	// ControlReadonly: the merchant's writes are readonly, or this database
	// is a copy of the book: every provider write waits.
	ControlReadonly = "readonly"
	// ControlLimited: the merchant's writes are limited: the system's writes
	// no person approved wait.
	ControlLimited = "limited"
	// ControlDisarmed: the merchant's destructive actions are disarmed.
	ControlDisarmed = "disarmed"
)

// Subjects naming one problem of a type that holds several: its incidents
// are about it, so a pass clears only its own (ClearSubject, a converge
// standing's prefix).
const (
	RenewalHeld        = "held"
	RenewalEndingsHeld = "endings_held"
	RenewalRefused     = "refused"
	RenewalMissed      = "missed"
	// RenewalDiscarded names a renewal charge or retry discarded by an operator.
	RenewalDiscarded = "discarded"
	// RenewalExpired names a scheduled renewal retry that expired before submission.
	RenewalExpired = "expired"

	OperationStuck               = "stuck"
	OperationAbandoned           = "abandoned"
	OperationRefund              = "refund"
	OperationSale                = "sale"
	OperationSubmission          = "submission"
	OperationProration           = "proration"
	OperationProviderUpdate      = "provider_update"
	OperationReleasedUnconfirmed = "released_unconfirmed"
	OperationFenced              = "fenced"
	// OperationUnwatched: a Solana Pay watch past its end that no read could
	// finish.
	OperationUnwatched = "unwatched"

	ChargeAfterCancel  = "after_cancel"
	ChargeLateInvoice  = "late_invoice"
	ChargeLateCheckout = "late_checkout"
	// ChargeOverpaid: a payment brought more than its invoice had due and no
	// rail can refund the rest.
	ChargeOverpaid = "overpaid"
	// ChargeRecoveryHeld: a won dispute recovered a reopened debt whose cash
	// payment was itself charged back: neither a write-down nor a refund
	// takes it, and it is held, no revenue, for staff.
	ChargeRecoveryHeld = "recovery_held"
)
