# Customer messages

OpenRails emails a merchant's customers about their billing: receipts, payment problems, cancellations and price changes. Each message comes from a fact in the [event log](events.md); a merchant turns an event type off to send that message itself, and can replace the built-in templates. Selected notices also go to the merchant's inbox (User Intelligence), delivered from the same log. Integration guides: [customer messages](../guide.md#customer-messages), [the client](../client.md#customer-messages).

## Concepts

- **Customer message**: a row of User Intelligence's `delivery_receipts`: one fact's message on one channel (`email`) and what became of it (`billing.MessageStatus`). It keeps no body.
- **Messages document**: a merchant's `messages` document (`billing.MessageSettings`): which event types send, and templates that replace the built-in ones.
- **Notice**: an account-inbox notice: current state under a deterministic key (`notice.SubscriptionKey`, `notice.InvoiceKey`: `subscription:<id>:<kind>`, `invoice:<id>:<kind>`, or `event:<id>`). Each change carries a sequence: its fact's `recorded_at` in microseconds.

## How it works

**Queueing and sending.** Every writer of a customer fact goes through `billingfact.Record`, in the transaction that records the fact: the User Intelligence store inserts a queued email receipt once per scope, source and channel. A fact the event log retains under `ntf_<id>` also deduplicates the operation, including erased facts, `Record` appends the fact to the event log and inserts the message's `openrails.customer_message` job (`billingfact.SendArgs`, unique by args, completed included; `SendAttempts`, ten, with River's backoff) in the same transaction, so the job exists exactly when the fact commits. A fact recorded before writes nothing. A send renders from the fact as the log publishes it (`GetNotificationFactForDelivery` looks up the receipt's source in `eventlog_events`); one pruned or erased fails `event_missing`. Without a River producer bound to the transaction the fact, and the work recording it, is refused (`db.ErrNoRiverProducer`): every engine binds one, and so do the operator commands that can record one (`openrails prune`, `openrails catalog apply`, `openrails proposals`).

`Service.Send` settles a message in order, each stop where it ends: `Enabled` (the document's `enabled`, else the default: `defaults`, refined by `byDefault`, which turns `premium_ended` on for `confirmedEndings` and off a `payment_method_failed` whose `recovery_action` is `resubscribe` and a payment issue from `checkoutSources`) or `disabled`; `CustomerMessageOnTestPSP` (the fact's `psp_id`, or any PSP of its payment, invoice or subscription, with `psps.live` false) or `test_environment`; no `Deps.Email`, `failed`/`no_sender` with the `life.customer.messages_no_sender` finding; the directory's contact (`identity.Directory.Contacts`) or `no_contact`; an address `net/mail` parses within 320 bytes or `failed`/`invalid_recipient`. It renders (`Deps.MessageRenderer` when it takes the message, else `Render`; a render failure ends `render_failed` and logs its cause at WARN), then the receipt store’s `Claim` serializes admission per customer, checks the hourly count and marks it `sending` with the recipient or, past `RateCap` (ten an hour), leaves it `queued`, snoozes its job for `capRetry` (six minutes) and raises `alerting.RecordMessageRateLimit`'s `life.customer.messages_rate_limited` finding. `config.EmailSender.Send` follows; the receipt store’s `Settle` marks `sent`, back to `queued` for a retry, or `failed`: `refused` on a 5xx to `RCPT TO` (`refusalOf` reads helpers/smtp's step text), `send_failed` or `unavailable` on the last attempt. A mail outage (a network error or timeout with no reply, a 4xx before `RCPT TO`) and a refused sender (a 5xx to `AUTH` or `MAIL FROM`, `sender_refused`; no From address, `config.ErrNoFromAddress`, `no_from_address`) leave it `queued` with that code and snooze its job for 15 minutes; a snooze uses no attempt, so even the last attempt waits. Every wait ends once the message is `MaxWait` (48 hours) old: an outage or a refused sender fails it with its code, the cap ends it `rate_limited`. A refused sender raises `alerting.RecordMessageSenderRefused`'s `life.customer.messages_sender_refused`; so does a 5xx to `DATA`, which keeps only the reply code (the reply can quote the recipient) and uses an attempt, since it may be about this message. Any other failure from a message's third attempt raises `life.customer.messages_send_failing`. A send or test the sender accepts resolves all three sender findings. `settle` runs on `context.WithoutCancel` with its own timeout, so a timed-out last attempt still ends. From is the profile's `from_email` and display name, else the sender's own.

**Templates.** Built-in templates (`templates/en/<type>.subject|.txt|.html`, one `layout`) are a `billing.MessageSettings` the merchant's document overlays per event type and language. Subject and text are `text/template`, HTML `html/template`, over `billing.MessageData` (version `MessageDataVersion`), with `missingkey=error` and `functions` (comparisons, logic, `len`, `default`, `upper`, `lower`); amounts are `moneyutil.FormatAmount`. `compile` parses each part alone and `vet` refuses `range`, `define`/`block`, variables, a `template` call but the layout's one body, and every other function; a part's source is at most `maxSource` (64 KiB) and renders through `capped` (256 KiB). `typecheck` walks every branch's field chains against `billing.MessageData` by reflection, refusing arguments to a field and comparisons of unlike kinds. A document is checked by `Check` (every event type against its `Sample` in every language it names) where it loads: `checkMessages` in the app's merchant configuration sync and `merchantbootstrap.ScopeDeclaration`; a refused one is `Rejected` under `merchantdocs.MessagesDoc` and the version served before keeps serving. `Service.Preview` renders over a sample fact with the merchant's own profile and an optional candidate template; `Service.Test` sends that rendering to the merchant's `alert_email` only, `TestCap` (ten) an hour per merchant, counted in the abuse state (`Service.Abuse`).

**What the facts carry.** Endings record their cause for the confirmation: `CancelMembershipTx` (`CancelMembershipParams.EndedReason`: `admin` for staff, `refund` for a refund), `FailMembership` (`expired` or `non_recoverable` when a decline ends the subscription, with the renewal's `amount_due`; one payment-issue fact per dunning case, `subscriptions.PaymentIssueNoticeID`) and `EndDue` (`expired`); the converge `notifyPass` records `access_ended` unless a `premium_ended` of the same product was recorded at or after the close. `refund_completed` is written by `PaymentService.queueRefundReceipt` where a refund settles (one the provider reported only within `RefundReceiptWindow`, seven days of its refund time), with `voided` for a reversal `VoidTransactionID` names. `premium_started` carries the first period and, when charged, the amount (`membershipCharge`); `premium_renewed` the renewed period and, when charged, the amount.

**Account inbox.** Every change to a notice is a fact on the merchant's log, recorded in the transaction that changes the state behind it, and delivered like email: `billingfact.Record` inserts its `openrails.customer_notice` job (`notice.Args`, unique by args, completed included) when the fact changes a notice (`notice.Of`) and the merchant has a channel (`db.NoticeChannelsOf`; a channel it cannot look up then is queued for the job to resolve). `notice.Of` selects payment issues (`notice.PaymentIssueKinds`) not caused by a checkout or change click, `premium_ended` with `access_ended`, and `premium_renewed` with `downgrade_applied`, each publishing its notice; every other fact stays in the log only. An `Ongoing` fact recorded before (a renewal in dunning, a card asked for) records a `notice_updated` fact instead (`notificationinbox.Update`), the notice's whole content with its `notice_kind`, while the email stays one a case. A resolution is a `notice_resolved` fact per notice (`notificationinbox.Resolve`), naming its kind and subject. Neither sends an email. Resolutions follow the state, not the inbox, and name only the kinds that state could have published: `SubscriptionRepo.UpdateAt` resolves a subscription's payment notice and any ask for a card when it leaves `past_due`, `awaiting_method` or `unverified` for `active` or `canceled`, whoever collects it (never on entering `unverified`), its access-ended notice when it is active again, also out of `canceled`, and the card ask alone when a card takes it from `awaiting_method` to `past_due`; a card accepted for a subscription out of dunning resolves an ask made in its period (`ResolveMethodNotice`); an invoice that settles, closes or is voided resolves its collection notices when its collection failed, and its authentication notice when it awaited the customer or one of its attempts awaited or failed (`InvoiceAwaitedCustomer`; `notificationinbox.ResolveInvoice`); a new subscription, or a renewal after an access end recorded since its period began, resolves the access-ended notices of the subscriptions its product restores. A resolution of a notice never published is harmless.

The job (`notificationinbox.Deliver`) reads its fact from the log (`GetNoticeFact`; one pruned or erased delivers nothing), maps it to a publication or withdrawal and calls the merchant's channel outside any billing transaction, sequenced by the fact's `recorded_at`, strictly increasing per merchant in commit order ([event log](events.md)). Jobs run in any order and at least once: the inbox ignores a change at or below the notice's sequence, and a withdrawal's tombstone keeps it. The inbox's refusal of the change (`notify.ErrInvalid`, `notify.ErrConflict`) cancels the job; any other failure is retried with River's backoff. While the merchant's writes are readonly the job holds (`notificationinbox.ErrReadOnly`): a readonly merchant communicates nothing outside, as its email ends `readonly`. It snoozes a minute, doubling to an hour, and raising the writes wakes it at once (`blocks.Release` of `merchant.readonly`, also on arming the book); held changes then arrive in any order and the latest sequence wins. A merchant's channel (`notificationinbox.Channels`) is the host's (`Deps.Notifications`, `openrails.Notifications`: its own users and listed issuers' customers, matched exactly), else the inbox its merchant document's `notifications` names, reached with User Intelligence's signed HTTP publisher (`notify/webhook`, Standard Webhooks) and addressing every customer; none sends none.

**Email.** One sender per deployment: `Deps.Email` (`config.EmailSender`: `Send`, `CheckHealth`); nil sends none. `smtpmail.EmailSender` (`adapters/smtpmail`) wraps a `helpers/smtp` sender a host opened; the standalone server builds one from `email_smtp` (`hostdeps.NewEmailSender`; it does not connect until it sends) and lends it to AuthKit for account email (`controlplane.AuthKitSender`). Neither sets a `Message-ID`: helpers/smtp mints a random one, so a send repeated after a crash is not deduplicated by mail clients. The same sender carries merchant alerts ([findings and alerts](findings.md)). The profile's `from_email` is checked for syntax only and becomes the From and envelope sender of the deployment's mail account, so whoever may edit a merchant's profile may send as any address that account may send for. No message sets Reply-To. The built-in layout is English and dates are English, in UTC; contacts carry no language, so every customer gets the merchant's `default_language`.

## Interfaces

- Go: `Client.ListCustomerMessages`, `PreviewMessage`, `CreateTestMessage`; `Deps.Notifications` (`openrails.NotificationChannels`, `openrails.Notifications`), `Deps.Email`, `Deps.MessageRenderer`; `billing.MerchantProfile.NotificationURL`; `billing.NotificationsConfig`.
- HTTP: `GET /v1/admin/customers/{customer_id}/messages` (`merchant:customer:read`), `POST /v1/merchant/messages/preview` (`merchant:config:read`), `POST /v1/merchant/messages/test` (`merchant:config:manage`).
- Configuration: the merchant's `messages` document and `alert_email`, its document's `notifications`, `email_smtp`.
- Jobs: `openrails.customer_message`, `openrails.customer_notice`, `openrails.cleanup_expired_data`.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: this system calls no payment provider. An email is sent at least once: the message is marked `sending` before `Send` and `sent` after it, so a crash between the two can send it once more (no deterministic `Message-ID`: the sender mints its own).

### 2. Agreement with providers
Does not apply: facts are written by the systems that agree with providers. A message reads the fact's PSP only to send nothing about money a test PSP moved.

Checks:
- `CustomerMessageOnTestPSP` reads `psps.live` of the fact's payment, invoice and subscription.

### 3. Exact money
Messages format each amount once, at its currency's registered scale; the message log keeps no amount.

Checks:
- `messageData` formats every amount with `moneyutil.FormatAmount` and its fact's currency; `TestReceipts` pins `12.50 USD` and `500 JPY`.

### 4. Access control and tenant isolation
The message log is a support read (`merchant:customer:read`); a preview is a configuration read and a test a configuration change. A send or notice job binds its merchant (`merchant.WithID`) before it reads. A host's inbox receives its own users and listed issuers' customers, matched exactly; a document's inbox destination is the merchant's own, and each delivery is signed with its secret.

Checks:
- The receipt store scopes every customer read and write to its merchant ID.
- OR-J39-S16: another merchant's credential lists none of the customer's messages.
- `openrails.Notifications` takes its merchant's notices only and skips an unlisted issuer (`TestNotificationsVerifyIssuerBeforeMappingAccount`).

### 5. Contracts match the code
Every route here is one catalog entry (`internal/http/routes/messages.go`) that generates its `Client` method, OpenAPI and TypeScript types; the in-process and remote `Client` both send it through `Client.send`. `billing.CustomerMessage`, `MessageData` and `MessageSettings` are in `api/go.txt`, and templates read `MessageData` of `MessageDataVersion`.

The baseline declares `delivery_receipts` itself: the columns, constraints and indexes User Intelligence's store declares, with OpenRails' keys to `merchants` and `customers` and its `email` channel check. It holds no inbox state.

Checks:
- `go run ./scripts/contracts` finds `client_gen.go`, `api/openapi.json`, `api/go.txt` and the route tables current.
- `TestBaselineHoldsDeliveryReceipts` fails when the baseline's `delivery_receipts` lacks a column, constraint or index the store declares, or its status check differs from the store's statuses.
- OR-J39-S16 reads the message log in process and remotely alike.

### 6. Data lifecycle
`internal/retention/tables.go` classes User Intelligence's `delivery_receipts` as rows (deleted 731 days after `created_at`, `retention.CustomerMessages`: dispute evidence); its table comment states its class. A notice's facts are the log's and expire with it; the inbox's state is the inbox's. None is partitioned. A customer's erasure deletes their messages, and a merchant purge all of the merchant's; a merchant archive carries no message.

Checks:
- `CleanupExpiredDataWorker` deletes messages past 731 days in bounded batches through `DeleteBefore`.
- SCIM erasure removes the subject’s receipts and merchant purge removes that scope’s receipts.
- `merchantarchive` excludes User Intelligence's `delivery_receipts` (`excludedTables`: a restore sends nothing again). A restore records no fact, so it queues no notice (OR-J31-S01), and the destination's log resumes past the source's sequences by its clock.

### 7. Work scales with activity
A message and its send job are written by its fact's transaction; nothing reads for messages to queue. A waiting message wakes its own job only, every 15 minutes (six past the cap), until it is `MaxWait` old.

Checks:
- `billingfact.Record` queues the job with the fact (OR-J39-S26: a fleet the engine never started sends it; OR-J39-S27: a fact recorded twice queues one message and one job).
- `Claim` counts recent sends for one customer using `delivery_receipts_subject_idx`.
- `SendArgs.InsertOpts` deduplicates by args across states, completed included.
- A wait ends at `MaxWait`: OR-J39-S47 (wrong credentials, no From address) and S48 (an outage, the cap).
- A notice's change is a fact recorded by the transaction that changes its state, never a read of the inbox, and its job is queued with it: OR-J39-S49 (two subscriptions on one expired card show their payment and card notices, a card-updater replacement withdraws the card notices, the paid renewals the payment notices, and a later failure shows them again), OR-J39-S50 (a retry updates its notice's `retries_left` in place, unread again, and emails nothing more), OR-J39-S51 (dunning turning unverified keeps its notice), OR-J39-S52 (a renewal's authentication notice goes when its retried invoice closes), OR-J39-S53 (a restored subscription withdraws its access-ended notice), OR-J39-S54 (a renewal declined while its card's refresh runs is asked for a card by a refresh of its own), OR-J39-S55 (a resolution delivered before an older failure's retry leaves the notice withdrawn, over HTTP), OR-J39-S56 (a failure, two retries and a recovery delivered newest first show the last update, then end withdrawn), OR-J39-S57 (a merchant whose document names an inbox delivers there; one without queues nothing), OR-J39-S58 (the log lists the update and resolution facts, which send no email) OR-J39-S59 (a provider-collected renewal leaving dunning withdraws its card notice) and OR-J39-S60 (a notice recorded while writes are readonly reaches no inbox, then arrives once they are on).

### 8. Abuse protection
A customer is sent at most ten messages an hour; more wait. A test message goes only to the merchant's `alert_email`: its request has no address, and a merchant sends ten an hour. `alert_email` and `from_email` are one mailbox each, stored as its address. Templates escape every value in HTML, call a fixed set of functions and render in time and size linear in their source.

Checks:
- `Claim` counts under a per-customer transaction lock (OR-J39-S05, S42). Its attempt check admits one worker when two observed the same receipt (OR-J39-S32).
- `CreateTestMessageParams` names no recipient; OR-J39-S18 refuses a `to` field (`unknown_field`).
- `TestHTMLEscapesWhatItIsGiven` renders script and `javascript:` values inert.
- `Service.Test` counts `customer_message_test:<merchant>` past `TestCap` (OR-J39-S18).
- `TestTemplatesCannotGrowWithoutBound` and `TestARenderStopsAtItsCap` refuse loops, recursion and amplifying functions and cap a render.

### 9. Destructive-action safeguards
A billing restore sends customers nothing again, and a fact on a test PSP sends nothing.

Checks:
- A restore writes archived rows directly and never records a fact; the event log and User Intelligence's `delivery_receipts` are not archived: OR-J39-S02 restores a merchant whose source logged a message and finds none, and no send job, at the destination.

## Tests

- `critical/customer_messages_test.go`: OR-J39-S01 (one receipt across a replayed fact and a refused send), S02 (a restore sends nothing), S03 and S04 (`no_contact`, `test_environment`), S05 (a message past the cap waits with a finding), S06 and S30 (erasure: the message log, and the notification facts in the event log), S07 and S08 (a merchant template; a refused document), S09, S13, S14 and S15 (each cancellation cause sends one confirmation; a refund's access end none), S10 (price change), S11 (refund receipts), S12 (`Deps.MessageRenderer`), S16 (the log route), S17 (preview), S18 (test send and its cap), S19 (SMTP refusals through helpers/smtp), S20 (a last attempt cut off mid-send), S21 (a declined checkout), S22 (a refund found late), S23 (a void), S24 (the subscription receipt), S25 (a staff refund completed late), S26 (a message sent with no dispatcher running), S27 (a fact recorded twice), S32 (two attempts observed the same receipt), S41 (an outage waits without attempts; no sender), S42 (the cap holds even the last attempt), S43 (the renewal's amount), S44 (access-ended notices per product), S46 (a 5xx to `DATA`), S47 and S48 (waits end at `MaxWait`). `internal/modules/messages` has unit tests of rendering, defaults, `Check`, template bounds and type checks, and `refusalOf`.
- Inbox: OR-J39-S49 to S60 above, against User Intelligence's real store in process and behind its signed producer route; OR-J31-S01 (a restore queues no notice). `TestAccountNotificationChannel` and `TestInvoiceNotificationRecovery` (`critical/account_notifications_test.go`) run with the suite but map to no scenario id.
- Gaps: no test refuses a message with an SMTP 5xx (`refused`), fails the host's renderer to `render_failed`, or ends a provider-mirrored subscription (told as `access_ended`).
