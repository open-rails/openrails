# Customer notices

OpenRails tells a merchant's customers about their billing: receipts, payment problems, cancellations and price changes. Each notice comes from a fact in the [event log](events.md) and has one output: the merchant's `notify.Publisher` (`github.com/open-rails/helpers/notify`). That publisher takes each customer's notice where the customer's issuer says: an **endpoint** the merchant document names (User Intelligence in the merchant's own application, reached over signed HTTP), else the embedded host's in-process **publisher** when it addresses the customer, else **direct** (an email OpenRails sends through `Deps.Email`). A publishing destination decides how the customer hears: an inbox entry, an email or an SMS, by its own rules. OpenRails keeps no record of what it told. Integration guides: [customer messages](../guide.md#customer-messages), [embedding](../embedded.md#customer-notices).

```
notice job ──► merchant's notify.Publisher ─┬─ notify/webhook ──► the issuer's User Intelligence (merchant document, per issuer, else its default)
                                            ├─ the host's in-process publisher (Deps.Notifications, when it addresses the customer)
                                            └─ direct ──► Deps.Email (message.Sender)
```

## Concepts

- **Notice**: what one fact tells one customer: a `helpers/notify` publication or withdrawal. Its kind is `openrails.<event type>`, its data the fact's `helpers/message` `Message` (`compose`) without its recipient (`content`: `{"title", "body", "fields": [{"key", "label", "value", "type"}], "link": {"label", "url"}, "locale", "brand", "livemode"}`, `type` `data` for a field a sender does not show, `brand` the merchant's slug, its key among the receiving host's email brands, `livemode` false for a fact on a PSP that moves no real money, a test or sandbox PSP, true otherwise), its id `<merchant-id>:<key>` (`notice.ID`) and its sequence the fact's `recorded_at` in microseconds, strictly increasing per notice. One-time notices (a receipt) are keyed by their fact, `event:<id>`; ongoing ones (a payment issue, an access end) by their subscription or invoice (`notice.SubscriptionKey`, `notice.InvoiceKey`: `subscription:<id>:<kind>`, `invoice:<id>:<kind>`), updated and withdrawn by later facts.
- **Kinds**: a publication's kind is its category, the names a receiving host writes its rules against (User Intelligence's `inbox.Producer.Rules`): `openrails.one_off_purchase_completed`, `openrails.usage_charged`, `openrails.refund_completed`, `openrails.premium_started`, `openrails.premium_renewed`, `openrails.premium_ended`, `openrails.subscription_canceled`, `openrails.payment_method_failed`, `openrails.payment_method_update_required`, `openrails.payment_method_auto_updated`, `openrails.payment_authentication_required`, `openrails.invoice_collection_stopped`, `openrails.invoice_due`, `openrails.invoice_overdue`, `openrails.account_delinquent`, `openrails.account_delinquency_cleared`, `openrails.agreement_revoked`, `openrails.balance_low`, `openrails.balance_depleted`, `openrails.subscription_changed`, `openrails.subscription_plan_change_scheduled`, `openrails.subscription_reprice_scheduled` (`messages.EventTypes`; fields by kind below). All are transactional: OpenRails never publishes marketing.
- **Publisher** (`notificationinbox.Channels.Publisher`): the merchant's one `notify.Publisher`, which routes each change by its recipient's issuer (`Channel`): the merchant document's `notifications` endpoint for that issuer (`billing.NotificationsIssuer`), else its default endpoint (`billing.NotificationsConfig.URL`), in every mode, embedded included; else the host's channel (`Deps.Notifications`, `openrails.Notifications`) when it addresses the issuer (the host's own users and its listed issuers, matched exactly); else direct. Nothing is left unsent.
- **Direct** (`messages.Service.Direct`): a `notify.Publisher` that sends a publication's message through `Deps.Email`, a `message.Sender`, to the customer's address; nil `Deps.Email` sends nothing.
- **Messages document**: a merchant's `messages` document (`billing.MessageSettings`): which event types are told.

## How it works

**Queueing.** Every writer of a customer fact goes through `billingfact.Record`, in the transaction that records the fact. A fact the event log holds under `ntf_<id>`, erased ones included, is recorded once; `Record` appends it and inserts its `openrails.customer_notice` job (`notice.Args{MerchantID, EventID, ReadOnly}`, unique by args, completed included; `notice.Attempts`, ten, with River's backoff), recording whether the merchant's writes are readonly now, which the job honours. A fact that can tell nothing queues none: a one-time fact while the writes are readonly (a readonly merchant tells nothing new, then or later), and a notice's update or resolution, or an ongoing notice's fact while readonly, for a customer whose issuer no publishing destination takes (`db.NoticeDestinations`, `Channels.Publishes`; a process that binds none, an operator command, queues it for the job). Without a River producer bound to the transaction the fact is refused (`db.ErrNoRiverProducer`).

**Deciding** (`messages.Service.Deliver`). The job reads the fact from the log (`GetNoticeFact`; one pruned or erased tells nothing) and its customer (one erased tells nothing), and decides what every destination is told: nothing of a one-time fact recorded or told while the merchant's writes are readonly or `MaxWait` (48 hours) old (a backlog's); nothing of a type the merchant does not tell (`Published`: the document's `enabled`, else every ongoing notice's change, else `byDefault`, which turns `premium_ended` on for `confirmedEndings` and off a `payment_method_failed` whose `recovery_action` is `resubscribe` and a payment issue from `checkoutSources`); and marks a fact on a PSP that moves no real money (`CustomerMessageOnTestPSP`) `livemode: false`, as Stripe marks a test event: a publishing destination receives it and decides, direct sends none. A withdrawal is always handed on. It then builds the notice and hands it, with what a direct send needs (`notice.Delivery`: the fact's id and age, the sender, the customer's contact, whether a message tells it), to the merchant's publisher, outside any billing transaction.

**Publishing.** Jobs run in any order and at least once: a receiver ignores a change at or below the notice's sequence, and a withdrawal's tombstone keeps it; at User Intelligence a withdrawal also cancels the notice's email or SMS still queued. A destination that keeps its notices' state holds an ongoing notice's publication while the merchant's writes are readonly (`ErrHeld`), and raising the writes wakes it at once (`controls.WakeNotices`, also on arming the book and when the replicas agree again); a withdrawal goes at once, and a held, older publication arriving later is ignored. An endpoint is reached with the signed HTTP publisher (`helpers/notify/webhook`, Standard Webhooks) at `POST {url}/notifications/{producer}`, the producer `openrails` unless the document names one, through `config.EndpointPolicy` (`httpx`: a public address, or loopback; each connection's resolved address checked, no proxy, no redirect). One producer serves every merchant at a destination; whether a merchant tells a kind is decided here, before publishing.

**Failures.** The publisher returns its error and the job classifies it. A refusal (`notify.ErrInvalid`, `notify.ErrConflict`; User Intelligence refuses a kind it has a rule for whose title or link no sender can send) cancels the job with a `notices.refused` incident naming the notice. A broken endpoint (`notificationinbox.ErrBroken`: an HTTP 4xx but 408 or 429, a receiver reporting itself `misconfigured`, a blocked address, an entry failing `ValidateNotifications`) raises `notices.endpoint` at once, its item the endpoint (`default`, `issuer:<issuer>`, or `host`) at its configuration's digest; that destination's notices then wait without calling it (`ErrWaits`, snoozed a week), woken when the merchant's `notifications` change (`merchants` config history) or the incident closes (`incidents.WakeCustomerNotices`); a delivery clears the item. Any other failure of a destination, the endpoint unreachable included, waits and is tried again (`ErrHeld`): snoozed a minute, doubling to an hour, never given up; a notice still undelivered a day after its job was queued (`Late`) raises `notices.endpoint` too. A direct send's failure is retried with River's backoff, ten attempts in all. A destination OpenRails cannot look up now (the merchant configuration unreachable) is retried the same way.

**Sending direct** (`direct`). The direct destination sends a publication the job says a message tells (`notice.Delivery.Send`): its case's first fact, of an event type the merchant sends (`Enabled`), recorded while its writes were not readonly. It sends nothing of an update or a withdrawal, nothing not in `livemode` (a fact on a test PSP), nothing while the merchant's writes are readonly, nothing `MaxWait` old, and nothing to a customer whose contact (`identity.Directory.Contacts`) has no address `net/mail` parses. The message is the publication's data under its kind, its `ID` the fact's event id, `To` the customer (`UserID`, the customer ID, and `Email`) and `From` the merchant profile's `from_email` and display name when it has one. A customer is sent at most `RateCap` (ten) messages a `RateWindow` (an hour), counted in the abuse state (Redis, else memory) under `customer_message:<merchant>:<customer>`; past it the job snoozes to the next window and `incidents.RecordMessageRateLimit` raises `messages.rate_limited`. A send the sender refuses for good (`message.IsRefused`, or `message.ErrNoAddress`) completes the job. Each drop is logged at WARN. A host with only `Deps.Email` is told exactly as before notices went through a publisher.

**A merchant several hosts share** (one merchant and billing schema, each host an embedded engine with its own issuer and inbox) names each host's User Intelligence in its merchant document by issuer (`notifications.issuers`), not through `Deps.Notifications`: whichever host's process runs a notice's job, the customer's issuer picks the same endpoint. A host's own users (no issuer) take the default endpoint: hosts that share one inbox store, whose shared accounts see the same notices, name that store's endpoint as the default and need no per-issuer entries for their own users.

**Adopting.** Pre-launch, the switch is a hard cut: `openrails.customer_message` jobs left in the queue have no worker and are dropped with their River schema; notices published before carry other ids and data, so an adopter rebuilds its notification schema, as User Intelligence's consent columns in its `0001` already require.

**What the facts carry.** Endings record their cause for the confirmation: `CancelMembershipTx` (`CancelMembershipParams.EndedReason`: `admin` for staff), `FailMembership` (`expired` or `non_recoverable` when a decline ends the subscription, with the renewal's `amount_due`; one payment-issue fact per dunning case, `subscriptions.PaymentIssueNoticeID`) and `EndDue` (`expired`); the converge `notifyPass` records `access_ended` unless a `premium_ended` of the same product was recorded at or after the close. `refund_completed` is written by `PaymentService.queueRefundReceipt` where a refund settles (one the provider reported only within `RefundReceiptWindow`, seven days of its refund time), with `voided` for a reversal `VoidTransactionID` names. `premium_started` carries the first period and, when charged, the amount (`membershipCharge`); `premium_renewed` the renewed period and, when charged, the amount.

**Fields.** Every field has a stable lowercase `Key`. The receipts show some (labelled, `message.FieldText`); every other fact the message's fact names is a `message.FieldData` field a direct sender does not show, for a host that renders `Category` and keyed fields in its own template (`Message.Value(key)`). A key holds one value per message. Amounts are formatted at their currency's registered scale (`12.50 USD`), dates are English in UTC (`November 23, 2026`), ids are prefixed (`in_`, `pay_`, `sub_`), flags are `true` when set.

Every message carries, when known: `customer_name`, `merchant_name`, `support_url`, `occurred_at`, `currency` and `card_last4` (the card of the fact's payment, else its subscription's own card, else the customer's default card: `CustomerMessageCard`).

| Category | Shown | Data |
| --- | --- | --- |
| `openrails.one_off_purchase_completed` | `product_name`, `amount`, `invoice_number`, `occurred_at` | `invoice_id`, `payment_id` |
| `openrails.usage_charged` | `invoice_number`, `amount`, `occurred_at` | `product_name`, `invoice_id`, `payment_id` |
| `openrails.refund_completed` | `invoice_number`, `amount`, `occurred_at` | `product_name`, `invoice_id`, `payment_id`, `refunded_payment_id`, `voided` |
| `openrails.premium_started` | `amount`, `billing_period`, `occurred_at` | `product_name`, `period_starts_at`, `period_ends_at`, `subscription_id` |
| `openrails.premium_renewed` | `amount` | `product_name`, `to_product_name`, `period_starts_at`, `period_ends_at`, `subscription_id`, `downgrade_applied` |
| `openrails.premium_ended` | | `product_name`, `amount_due`, `ended_at`, `subscription_id`, `reason`, `access_ended` |
| `openrails.subscription_canceled` | | `product_name`, `ended_at`, `subscription_id`, `reason` |
| `openrails.payment_method_failed` | | `product_name`, `amount`, `amount_due`, `next_attempt_at`, `invoice_id`, `subscription_id`, `retries_left`, `retry_status`, `recovery_action` |
| `openrails.payment_method_update_required` | | `product_name`, `period_ends_at`, `subscription_id`, `reason`, `retry_status`, `recovery_action` |
| `openrails.payment_method_auto_updated` | | `product_name`, `subscription_id` |
| `openrails.payment_authentication_required` | | `product_name`, `amount`, `invoice_id`, `retry_status`, `recovery_action` |
| `openrails.invoice_collection_stopped` | | `amount_due`, `invoice_id`, `reason`, `retry_status`, `recovery_action` |
| `openrails.invoice_due`, `openrails.invoice_overdue` | | `amount_due`, `due_at`, `invoice_id`, `collection_method` |
| `openrails.account_delinquent`, `openrails.account_delinquency_cleared` | | `overdue_amount`, `overdue_invoices`, `overdue_started_at` |
| `openrails.agreement_revoked` | | `amount_due`, `effective_at`, `invoice_id` |
| `openrails.balance_low`, `openrails.balance_depleted` | | `available_amount`, `owed_amount`, `low_balance_amount`, `reason` |
| `openrails.subscription_changed` | | `product_name`, `to_product_name`, `amount`, `quantity`, `effective_at`, `subscription_id` |
| `openrails.subscription_plan_change_scheduled` | | `product_name`, `to_product_name`, `old_amount`, `new_amount`, `effective_at`, `subscription_id` |
| `openrails.subscription_reprice_scheduled` | | `product_name`, `old_amount`, `new_amount`, `effective_at`, `subscription_id` |

Any of the shown keys a category lacks may also arrive as data when its fact names it; `from_product_name`, `payment_id` and `invoice_number` can appear on any category whose fact carries them.

**Ongoing notices.** An ongoing fact recorded before (a renewal in dunning, a card asked for) records a `notice_updated` fact instead (`notificationinbox.Update`), the notice's whole content with its `notice_kind`, only when that content differs from what the notice's latest change on the log shows (`ListNoticeChanges`), so a repeat never marks it unread. A resolution is a `notice_resolved` fact per notice (`notificationinbox.Resolve`), naming its kind and subject. Neither is emailed. Resolutions follow the state, not the inbox, and name only the kinds that state could have published: `SubscriptionRepo.UpdateAt` resolves a subscription's payment notice and any ask for a card when it leaves `past_due`, `awaiting_method` or `unverified` for `active` or `canceled`, whoever collects it (never on entering `unverified`), its access-ended notice when it is active again, also out of `canceled`, and the card ask alone when a card takes it from `awaiting_method` to `past_due`; a card accepted for a subscription out of dunning resolves an ask still open on the log (`notificationinbox.Open`; `ResolveMethodNotice`), and records nothing when none is; an invoice that settles, closes or is voided resolves its collection notices when its collection failed (not a subscription's renewal, whose collection is told on the subscription's notices), and its authentication notice while the log shows it open (`notificationinbox.Open`; `notificationinbox.ResolveInvoice`): a retried attempt no longer shows that it awaited the customer; a new subscription, or a renewal after an access end recorded since its period began, resolves the access-ended notices of the subscriptions its product restores. A resolution of a notice never published is harmless.

**Sender.** `Deps.Email` is one per deployment. A host wires `helpers/message/email` (one built-in layout over `helpers/smtp`) or its own. The standalone server builds `helpers/message/email` from `email_smtp` (`hostdeps.NewEmailSender`; it does not connect until it sends), headed by the From mailbox's name, and lends the same sender to AuthKit, which words its own account email. The profile's `from_email` is checked for syntax only and becomes the From of the deployment's mail account, so whoever may edit a merchant's profile may send as any address that account may send for. A publication carries no From: the receiving host's brand for the merchant does. OpenRails sends no SMS direct: it holds no customer phone number. A publishing destination may text the customer, from its own records.

## Interfaces

- Go: `Deps.Email` (`message.Sender`); `Deps.Notifications` (`openrails.NotificationChannels`, `openrails.Notifications`); `billing.MessageSettings`; `billing.NotificationsConfig`, `billing.NotificationsIssuer`.
- Configuration: the merchant's `messages` document, its document's `notifications` (`url`, `producer`, `secrets.signing_secret`, `issuers[]` of `issuer`, `url`, `producer`, `secrets.signing_secret`, `operators`), `email_smtp`.
- Jobs: `openrails.customer_notice`.
- Incidents: `messages.rate_limited`, `notices.refused`, `notices.endpoint`.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: this system calls no payment provider. A notice is delivered at least once: a job that fails after its destination took the change sends it again. A publication's key and sequence make a repeat harmless; a direct message's `ID` is the fact's, so a sender that queues sends it once per `ID`.

### 2. Agreement with providers
Does not apply: facts are written by the systems that agree with providers. A notice reads the fact's PSP only to mark one about money a test PSP moved `livemode: false`, which direct never sends.

Checks:
- `CustomerMessageOnTestPSP` reads `psps.live` of the fact's payment, invoice and subscription (OR-J39-S04).

### 3. Exact money
Notices format each amount once, at its currency's registered scale, or the merchant's unit's.

Checks:
- `compose` formats every amount with `moneyutil.FormatAmount` (`FormatUnits` for a merchant's unit) and its fact's currency; `TestReceipts` pins `12.50 USD` and `500 JPY`.

### 4. Access control and tenant isolation
A notice job binds its merchant (`merchant.WithID`) before it reads, and every read names it. A host's channel receives its own users and listed issuers' customers, matched exactly; an endpoint is the merchant's own, operator-set only (no route edits it), and each batch is signed with its secret. A publication names its customer by ID, never by address.

Checks:
- `openrails.Notifications` takes its merchant's notices only and skips an unlisted issuer (`TestNotificationsVerifyIssuerBeforeMappingAccount`).
- OR-J39-S71: every batch verifies with the endpoint's secret.
- OR-J39-S76: a merchant two hosts' engines share tells each customer at its issuer's endpoint whichever engine runs the job, and emails one no destination addresses.
- `TestNoticeEndpointsAreCheckedPerIssuer`: an endpoint reaches a public address or loopback only; `TestAnEndpointsAnswerClassifiesItsFailure`: a blocked address is a broken endpoint.

### 5. Contracts match the code
`billing.MessageSettings` and `billing.NotificationsConfig` are in `api/go.txt`; the message contract is `helpers/message`, the notice contract `helpers/notify`, and a publication's data is pinned by `TestAPublishedNoticeCarriesItsMessageWithoutTheRecipient`. OpenRails imports nothing of User Intelligence (the `boundary` analyzer).

Checks:
- `go -C tools run ./contracts` finds `api/go.txt` current; `go -C tools run ./lint` runs `boundary`.
- `TestKeyedFields` requires a unique lowercase key on every field.

### 6. Data lifecycle
OpenRails stores no message and no destination state. A notice's facts are the log's and expire with it. A merchant archive carries no fact and no job. An erased customer's facts leave the log, so their queued jobs tell nothing.

Checks:
- A restore records no fact, so it queues no notice (OR-J39-S02, OR-J31-S01).
- OR-J39-S74: a customer erased before its notice's job runs is told nothing.

### 7. Work scales with activity
A notice's job is written by its fact's transaction; nothing reads for notices to queue. A held notice wakes its own job only.

Checks:
- `billingfact.Record` queues the job with the fact (OR-J39-S26: a fleet the engine never started sends it; OR-J39-S27: a fact recorded twice queues one job, keyed on the fact).
- `notice.Args.InsertOpts` deduplicates by args across states, completed included.
- A direct wait ends at `MaxWait` (OR-J39-S48: an outage, the cap); a publishing destination's never does (OR-J39-S72); a broken one's notices wait without calling it until it is fixed (OR-J39-S77).
- A fact that can tell nothing queues no job (OR-J39-S28, S58).
- An ongoing notice's change is a fact recorded by the transaction that changes its state, never a read of the destination: OR-J39-S49 to S62 below.

### 8. Abuse protection
A customer is sent at most ten direct messages an hour; more wait for the next window. A publishing destination keeps its own caps. `from_email` is one mailbox, stored as its address. OpenRails writes no HTML: the sender lays the message out.

Checks:
- The abuse state counts `customer_message:<merchant>:<customer>` per clock hour (OR-J39-S05, S48), shared by every instance through Redis.

### 9. Destructive-action safeguards
A billing restore tells customers nothing again, a fact on a test PSP is published not live and never emailed direct, a readonly merchant tells nothing new (by the posture its fact was recorded under, and the one its job runs under), and a notice its destination refuses is not tried again but raised.

Checks:
- OR-J39-S02 restores a merchant whose source queued a notice and finds no job at the destination.
- OR-J39-S28: a message queued before the merchant turned readonly sends nothing, and a fact recorded while it is queues no job, so neither is sent once writes return.
- OR-J39-S60: a readonly merchant's ongoing notice waits for writes while its withdrawal passes.
- OR-J39-S75: a refused notice raises `notices.refused` and is tried once.

## Tests

- Destinations, `critical/notice_destinations_test.go`: OR-J39-S70 (a failed payment published to the embedded host's publisher in its words, with the purchase's one-time notice, and no email), S71 (an embedded engine publishes to its merchant document's endpoint, signed, before the host's publisher), S72 (an unreachable endpoint is tried again and delivers once), S73 (the payment notice withdrawn when the payment succeeds), S74 (an erased customer is told nothing), S75 (a refusal raises an incident), S76 (per-issuer endpoints of a merchant two engines share; an unaddressed issuer emailed), S77 (a broken endpoint raises its incident at once and its notices wait until it is resolved), S78 (a test PSP's fact published with `livemode: false` and never emailed direct, even once the PSP is live).
- Direct, `critical/customer_messages_test.go`, through a capturing `message.Sender` and, for S19, S41 and S48, `helpers/message/email` over `smtptest`: OR-J39-S01 (one receipt message with its fact's id, category, recipient, From, fields and link, across a replayed fact and a refused send), S02 (a restore queues nothing), S03 and S04 (no address, a test PSP), S05 (a message past the cap waits with an incident), S08 (a refused document), S09, S13 and S14 (each cancellation cause sends one confirmation), S10 (price change), S11 (refund receipts), S15 (a refund that revokes access sends its receipt and no ending), S19 (a refused recipient is not retried), S21 (a declined checkout), S22 (a refund found late), S23 (a void), S24 (the subscription receipt), S25 (a staff refund completed late), S26 (a message sent with no dispatcher running), S27 (a fact recorded twice), S30 (erasure), S41 (a mail outage is retried; no sender), S43 (the renewal's amount), S44 (access-ended notices per product), S48 (waits end at `MaxWait`); `critical/readonly_default_test.go`: S28; `critical/dunning_messages_test.go`: S29 (a dunning case emails twice at most). `internal/modules/messages` has unit tests of `compose` (every event type validates; wording; keyed fields), the published data, defaults and `Check`.
- Ongoing notices, `critical/account_notifications_test.go`, against User Intelligence's real store in process and behind its signed producer route: OR-J39-S49 (two subscriptions on one expired card show their payment and card notices, a card-updater replacement withdraws the card notices, the paid renewals the payment notices, and a later failure shows them again), S50 (a retry updates its notice's `retries_left` in place, unread again, and emails nothing more), S51 (dunning turning unverified keeps its notice), S52 (a renewal's authentication notice goes when its retried invoice closes), S53 (a restored subscription withdraws its access-ended notice), S54 (a renewal declined while its card's refresh runs is asked for a card by a refresh of its own), S55 (a resolution delivered before an older failure's retry leaves the notice withdrawn, over HTTP), S56 (a failure, two retries and a recovery delivered newest first show the last update, then end withdrawn), S57 (a merchant whose document names an endpoint publishes there; one without is emailed direct), S58 (the log lists the update and resolution facts; with no publishing destination they queue no job), S59 (a provider-collected renewal leaving dunning withdraws its card notice), S60 (a readonly merchant's ask waits for writes; a resolution passes and the held ask stays withdrawn), S61 (a retry whose answer was lost, settled by the runner, withdraws its notice) and S62 (an unchanged repeat records nothing and leaves the notice read). `TestAccountNotificationChannel` and `TestInvoiceNotificationRecovery` run with the suite but map to no scenario id.
- Gaps: no scenario ends a provider-mirrored subscription (told as `access_ended`); no scenario holds a one-time notice of a readonly merchant at a publishing destination.
