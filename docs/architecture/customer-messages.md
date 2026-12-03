# Customer messages

OpenRails tells a merchant's customers about their billing: receipts, payment problems, cancellations and price changes. Each message comes from a fact in the [event log](events.md) and is handed, as a `helpers/message` `Message`, to the deployment's sender (`Deps.Email`): a direct sender or User Intelligence's outbox. OpenRails keeps no record of what it sent. A merchant turns an event type off to send that message itself. Selected notices also go to the merchant's inbox (User Intelligence), delivered from the same log. Integration guides: [customer messages](../guide.md#customer-messages), [embedding](../embedded.md).

## Concepts

- **Message**: `message.Message` (`github.com/open-rails/helpers/message`): words and facts, never layout. Its `ID` is the fact's event id (`ntf_<id>`), its `Category` `openrails.<event type>`, `To` the customer (`UserID`, the customer ID, and `Email`), `Locale` `en`, `From` the merchant profile's `from_email` and display name when it has one. The sender owns layout, channel and any record.
- **Sender**: `message.Sender` (`Send`, `CheckHealth`). `message.IsRefused` is a destination refused for good.
- **Messages document**: a merchant's `messages` document (`billing.MessageSettings`): which event types send.
- **Notice**: an account-inbox notice: current state under a deterministic key (`notice.SubscriptionKey`, `notice.InvoiceKey`: `subscription:<id>:<kind>`, `invoice:<id>:<kind>`, or `event:<id>`). Each change carries a sequence: its fact's `recorded_at` in microseconds.

## How it works

**Queueing.** Every writer of a customer fact goes through `billingfact.Record`, in the transaction that records the fact. A fact the event log holds under `ntf_<id>`, erased ones included, is recorded once; `Record` appends it and inserts its `openrails.customer_message` job (`billingfact.SendArgs{MerchantID, FactID}`, unique by args, completed included; `SendAttempts`, ten, with River's backoff), so the job exists exactly when the fact commits and there is one per fact. A notice's update or resolution queues none, and nor does a fact recorded while the merchant's writes are readonly. Without a River producer bound to the transaction the fact is refused (`db.ErrNoRiverProducer`).

**Sending.** `Service.Send` reads the fact from the log (`GetNoticeFact`; one pruned or erased sends nothing) and sends nothing, completing its job, when the merchant's writes are readonly, `Enabled` says no (the document's `enabled`, else `defaults`, refined by `byDefault`, which turns `premium_ended` on for `confirmedEndings` and off a `payment_method_failed` whose `recovery_action` is `resubscribe` and a payment issue from `checkoutSources`), `CustomerMessageOnTestPSP` finds a PSP that moves no real money, there is no `Deps.Email`, or the directory's contact (`identity.Directory.Contacts`) has no address `net/mail` parses. `compose` writes the message in English from the fact and the merchant's profile. A customer is sent at most `RateCap` (ten) messages a `RateWindow` (an hour), counted in the abuse state (Redis, else memory) under `customer_message:<merchant>:<customer>`; past it the job snoozes to the next window and `alerting.RecordMessageRateLimit` raises `life.customer.messages_rate_limited`. A send the sender refuses for good (`message.IsRefused`, or `message.ErrNoAddress`) completes the job; any other failure fails it and River retries it. A message held by the cap or a failing sender past `MaxWait` (48 hours) from its fact's `recorded_at` is dropped. Each drop is logged at WARN.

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

**Account inbox.** Every change to a notice is a fact on the merchant's log, recorded in the transaction that changes the state behind it, and delivered like email: `billingfact.Record` inserts its `openrails.customer_notice` job (`notice.Args`, unique by args, completed included) when the fact changes a notice (`notice.Of`), unless the merchant is known to have no channel (`db.NoticeChannelsOf`): a process that binds no channels (an operator command) or cannot look one up then queues it for the job to resolve. `notice.Of` selects payment issues (`notice.PaymentIssueKinds`) not caused by a checkout or change click, `premium_ended` with `access_ended`, and `premium_renewed` with `downgrade_applied`, each publishing its notice; every other fact stays in the log only. An `Ongoing` fact recorded before (a renewal in dunning, a card asked for) records a `notice_updated` fact instead (`notificationinbox.Update`), the notice's whole content with its `notice_kind`, only when that content differs from what the notice's latest change on the log shows (`ListNoticeChanges`), so a repeat never marks it unread; the email stays one a case. A resolution is a `notice_resolved` fact per notice (`notificationinbox.Resolve`), naming its kind and subject. Neither sends an email. Resolutions follow the state, not the inbox, and name only the kinds that state could have published: `SubscriptionRepo.UpdateAt` resolves a subscription's payment notice and any ask for a card when it leaves `past_due`, `awaiting_method` or `unverified` for `active` or `canceled`, whoever collects it (never on entering `unverified`), its access-ended notice when it is active again, also out of `canceled`, and the card ask alone when a card takes it from `awaiting_method` to `past_due`; a card accepted for a subscription out of dunning resolves an ask still open on the log (`notificationinbox.Open`; `ResolveMethodNotice`), and records nothing when none is; an invoice that settles, closes or is voided resolves its collection notices when its collection failed (not a subscription's renewal, whose collection is told on the subscription's notices), and its authentication notice while the log shows it open (`notificationinbox.Open`; `notificationinbox.ResolveInvoice`): a retried attempt no longer shows that it awaited the customer; a new subscription, or a renewal after an access end recorded since its period began, resolves the access-ended notices of the subscriptions its product restores. A resolution of a notice never published is harmless.

The job (`notificationinbox.Deliver`) reads its fact from the log (`GetNoticeFact`; one pruned or erased delivers nothing), maps it to a publication or withdrawal and calls the merchant's channel outside any billing transaction, sequenced by the fact's `recorded_at`, strictly increasing per merchant in commit order ([event log](events.md)). Jobs run in any order and at least once: the inbox ignores a change at or below the notice's sequence, and a withdrawal's tombstone keeps it. The inbox's refusal of the change (`notify.ErrInvalid`, `notify.ErrConflict`) cancels the job; any other failure is retried with River's backoff. While the merchant's writes are readonly a publication's job holds (`notificationinbox.ErrReadOnly`): a readonly merchant tells its customers nothing new, as it sends them no message. It snoozes a minute, doubling to an hour, and raising the writes wakes it at once (`blocks.Release` of `merchant.readonly`, also on arming the book). A withdrawal only removes stale content and is delivered at once; a held, older publication arriving later is ignored. A merchant's channel (`notificationinbox.Channels`) is the host's (`Deps.Notifications`, `openrails.Notifications`: its own users and listed issuers' customers, matched exactly), else the inbox its merchant document's `notifications` names, reached with User Intelligence's signed HTTP publisher (`notify/webhook`, Standard Webhooks) and addressing every customer; none sends none.

**Sender.** One per deployment: `Deps.Email`, a `message.Sender`; nil sends none. A host wires `helpers/message/email` (one built-in layout over `helpers/smtp`), its own, or User Intelligence's outbox, which queues, retries and records each message per `ID` and channel. The standalone server builds `helpers/message/email` from `email_smtp` (`hostdeps.NewEmailSender`; it does not connect until it sends), headed by the From mailbox's name, and lends it to AuthKit for account email (`controlplane.AuthKitSender`, sensitive when the message carries a code or link). The same sender carries merchant alerts (`alerting.MailSender`, category `openrails.alert`; [findings and alerts](findings.md)). The profile's `from_email` is checked for syntax only and becomes the From of the deployment's mail account, so whoever may edit a merchant's profile may send as any address that account may send for. OpenRails sends no SMS: its messages carry no phone number.

## Interfaces

- Go: `Deps.Email` (`message.Sender`); `Deps.Notifications` (`openrails.NotificationChannels`, `openrails.Notifications`); `billing.MessageSettings`; `billing.MerchantProfile.NotificationURL`; `billing.NotificationsConfig`.
- Configuration: the merchant's `messages` document, its document's `notifications`, `email_smtp`.
- Jobs: `openrails.customer_message`, `openrails.customer_notice`.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: this system calls no payment provider. A message is sent at least once: a job that fails after its sender accepted the message sends it again. Its `ID` is the fact's, so a sender that queues (User Intelligence's outbox) sends it once per `ID` and channel.

### 2. Agreement with providers
Does not apply: facts are written by the systems that agree with providers. A message reads the fact's PSP only to send nothing about money a test PSP moved.

Checks:
- `CustomerMessageOnTestPSP` reads `psps.live` of the fact's payment, invoice and subscription (OR-J39-S04).

### 3. Exact money
Messages format each amount once, at its currency's registered scale, or the merchant's unit's.

Checks:
- `compose` formats every amount with `moneyutil.FormatAmount` (`FormatUnits` for a merchant's unit) and its fact's currency; `TestReceipts` pins `12.50 USD` and `500 JPY`.

### 4. Access control and tenant isolation
A send or notice job binds its merchant (`merchant.WithID`) before it reads, and every read names it. A host's inbox receives its own users and listed issuers' customers, matched exactly; a document's inbox destination is the merchant's own, and each delivery is signed with its secret.

Checks:
- `openrails.Notifications` takes its merchant's notices only and skips an unlisted issuer (`TestNotificationsVerifyIssuerBeforeMappingAccount`).

### 5. Contracts match the code
`billing.MessageSettings` is in `api/go.txt`; the message contract is `helpers/message`, which OpenRails imports with User Intelligence's `notify` and `notify/webhook` only (the `boundary` analyzer).

Checks:
- `go -C tools run ./contracts` finds `api/go.txt` current; `go -C tools run ./lint` runs `boundary`.
- `TestKeyedFields` requires a unique lowercase key on every field.

### 6. Data lifecycle
OpenRails stores no message. A notice's facts are the log's and expire with it; the inbox's state is the inbox's. A merchant archive carries no fact and no job.

Checks:
- A restore records no fact, so it queues no message (OR-J39-S02) and no notice (OR-J31-S01).

### 7. Work scales with activity
A message's send job is written by its fact's transaction; nothing reads for messages to queue. A message past the cap wakes its own job only, once its window ends, until it is `MaxWait` old.

Checks:
- `billingfact.Record` queues the job with the fact (OR-J39-S26: a fleet the engine never started sends it; OR-J39-S27: a fact recorded twice queues one job, keyed on the fact).
- `SendArgs.InsertOpts` deduplicates by args across states, completed included.
- A wait ends at `MaxWait` (OR-J39-S48: an outage, the cap).
- A notice's change is a fact recorded by the transaction that changes its state, never a read of the inbox, and its job is queued with it: OR-J39-S49 (two subscriptions on one expired card show their payment and card notices, a card-updater replacement withdraws the card notices, the paid renewals the payment notices, and a later failure shows them again), OR-J39-S50 (a retry updates its notice's `retries_left` in place, unread again, and emails nothing more), OR-J39-S51 (dunning turning unverified keeps its notice), OR-J39-S52 (a renewal's authentication notice goes when its retried invoice closes), OR-J39-S53 (a restored subscription withdraws its access-ended notice), OR-J39-S54 (a renewal declined while its card's refresh runs is asked for a card by a refresh of its own), OR-J39-S55 (a resolution delivered before an older failure's retry leaves the notice withdrawn, over HTTP), OR-J39-S56 (a failure, two retries and a recovery delivered newest first show the last update, then end withdrawn), OR-J39-S57 (a merchant whose document names an inbox delivers there; one without queues nothing), OR-J39-S58 (the log lists the update and resolution facts, which send no message) OR-J39-S59 (a provider-collected renewal leaving dunning withdraws its card notice) and OR-J39-S60 (a readonly merchant's ask for a card reaches no inbox until writes are on, while a resolution passes at once and the held ask stays withdrawn), OR-J39-S61 (a retry whose answer was lost, settled by the runner, withdraws its notice) and OR-J39-S62 (an unchanged repeat records nothing and leaves the notice read).

### 8. Abuse protection
A customer is sent at most ten messages an hour; more wait for the next window. `from_email` is one mailbox, stored as its address. OpenRails writes no HTML: the sender lays the message out.

Checks:
- The abuse state counts `customer_message:<merchant>:<customer>` per clock hour (OR-J39-S05, S48), shared by every instance through Redis.

### 9. Destructive-action safeguards
A billing restore sends customers nothing again, a fact on a test PSP sends nothing, and a readonly merchant sends nothing.

Checks:
- OR-J39-S02 restores a merchant whose source queued a message and finds no send job at the destination.
- OR-J39-S28: a message queued before the merchant turned readonly sends nothing, a fact recorded while readonly queues no job, and neither is sent once writes return.

## Tests

- `critical/customer_messages_test.go`, through a capturing `message.Sender` and, for S19, S41 and S48, `helpers/message/email` over `smtptest`: OR-J39-S01 (one receipt message with its fact's id, category, recipient, From, fields and link, across a replayed fact and a refused send), S02 (a restore queues nothing), S03 and S04 (no address, a test PSP), S05 (a message past the cap waits with a finding), S08 (a refused document), S09, S13 and S14 (each cancellation cause sends one confirmation), S10 (price change), S11 (refund receipts), S15 (a refund that revokes access sends its receipt and no ending), S19 (a refused recipient is not retried), S21 (a declined checkout), S22 (a refund found late), S23 (a void), S24 (the subscription receipt), S25 (a staff refund completed late), S26 (a message sent with no dispatcher running), S27 (a fact recorded twice), S30 (erasure), S41 (a mail outage is retried; no sender), S43 (the renewal's amount), S44 (access-ended notices per product), S48 (waits end at `MaxWait`); `critical/readonly_default_test.go`: S28; `critical/dunning_messages_test.go`: S29. `internal/modules/messages` has unit tests of `compose` (every event type validates; wording; keyed fields), defaults and `Check`.
- Inbox: OR-J39-S49 to S62 above, against User Intelligence's real store in process and behind its signed producer route; OR-J31-S01 (a restore queues no notice). `TestAccountNotificationChannel` and `TestInvoiceNotificationRecovery` (`critical/account_notifications_test.go`) run with the suite but map to no scenario id.
- Gaps: no scenario ends a provider-mirrored subscription (told as `access_ended`).
