# Customer messages

OpenRails emails a merchant's customers about their billing: receipts, payment problems, cancellations and price changes. Each message comes from a fact in the [event log](events.md); a merchant turns an event type off to send that message itself, and can replace the built-in templates. With an AuthKit account inbox wired, selected notices also go there. Integration guides: [customer messages](../guide.md#customer-messages), [the client](../client.md#customer-messages).

## Concepts

- **Customer message**: a row of User Intelligence's `delivery_receipts`: one fact's message on one channel (`email`) and what became of it (`billing.MessageStatus`). It keeps no body.
- **Messages document**: a merchant's `messages` document (`billing.MessageSettings`): which event types send, and templates that replace the built-in ones.
- **Issue key**: the exact inbox identity of a notice: `subscription:<id>:<kind>`, `invoice:<id>:<kind>` or `event:<id>`, with a revision.

## How it works

**Queueing and sending.** Every writer of a customer fact goes through `billingfact.Record`, in the transaction that records the fact: the User Intelligence store inserts a queued email receipt once per scope, source and channel. A fact the event log retains under `ntf_<id>` also deduplicates the operation, including erased facts, `Record` appends the fact to the event log and inserts the message's `openrails.customer_message` job (`billingfact.SendArgs`, unique by args, completed included; `SendAttempts`, ten, with River's backoff) in the same transaction, so the job exists exactly when the fact commits. A fact recorded before writes nothing. A send renders from the fact as the log publishes it (`GetNotificationFactForDelivery` looks up the receipt's source in `eventlog_events`); one pruned or erased fails `event_missing`. Without a River producer bound to the transaction the fact, and the work recording it, is refused (`db.ErrNoRiverProducer`): every engine binds one, and so do the operator commands that can record one (`openrails prune`, `openrails undo-run`, `openrails catalog apply`, `openrails proposals`).

`Service.Send` checks a message in order, each stop where it ends: `Enabled` (the document's `enabled`, else the default: `defaults`, refined by `byDefault`, which turns `premium_ended` on for `confirmedEndings` and off a `payment_method_failed` whose `recovery_action` is `resubscribe` and a payment issue from `checkoutSources`) or deletes its receipt when disabled, leaving the fact in the event log; `CustomerMessageOnTestPSP` (the fact's `psp_id`, or any PSP of its payment, invoice or subscription, with `psps.live` false) or `test_environment`; no `Deps.Email`, `failed`/`no_sender` with a `life.customer.messages_no_sender` finding (webhook alert); the directory's contact (`identity.Directory.Contacts`) or `no_contact`; an address `net/mail` parses within 320 bytes or `failed`/`invalid_recipient`. It renders (`Deps.MessageRenderer` when it takes the message, else `Render`); a render failure ends as `render_failed` and logs its cause at WARN with the merchant id, message id and event type. A host renderer error retries until the last attempt before that outcome. Then the receipt store’s `Claim` serializes admission per customer, checks the hourly count and marks it `sending` with the recipient or, past `RateCap` (ten per `RateWindow`, an hour), leaves it `queued` with `alerting.RecordMessageRateLimit`'s `life.customer.messages_rate_limited` finding in the same transaction. After that transaction commits, it snoozes the job for `capRetry` (`RateWindow / RateCap`, six minutes) without consuming an attempt, even on its last attempt. `billing.MessageRateLimited` remains in the public API for consumers reading old rows; `rate_limited` is no longer written. `config.EmailSender.Send` follows; the receipt store’s `Settle` marks `sent`, back to `queued` for a retry, or `failed`: `refused` on a 5xx to `RCPT TO` (`refusalOf` reads helpers/smtp's step text), `send_failed` or `unavailable` on the last attempt. Mail outages return the receipt to `queued`/`send_failed` and snooze the job for 15 minutes without consuming a River attempt, even on its last attempt: a 5xx to `AUTH` or `MAIL FROM`, or a missing From address (also raising `life.customer.messages_sender_refused`), a network error or `context.DeadlineExceeded` without an SMTP reply, or a 4xx outside `RCPT TO` and `DATA`. A 5xx to `DATA` raises the same finding with step `DATA` and its reply code only (the reply can quote the recipient) but uses an attempt like other send errors, including cancellation: it may be about this message. From the third receipt attempt, failures other than recipient or sender refusals raise `life.customer.messages_send_failing` (email alert), with no recipient or raw error in its evidence. A send or test the sender accepts resolves the sender-refused, send-failing and no-sender findings. `settle` and disabled-receipt deletion run on `context.WithoutCancel` with their own timeout, so cancellation still records the outcome. From is the profile's `from_email` and display name, else the sender's own.

`openrails messages resend --merchant NAME --status failed[,queued,sending] --since RFC3339 --until RFC3339` selects messages created in that time range (start inclusive, end exclusive); it defaults to `failed` and a dry run, and `--apply` queues new send jobs. It also recovers messages left `queued` or `sending` when a crash on the last attempt caused their job to be discarded; a `sending` receipt must have been idle for more than one hour.

**Templates.** Built-in templates (`templates/en/<type>.subject|.txt|.html`, one `layout`) are a `billing.MessageSettings` the merchant's document overlays per event type and language. Subject and text are `text/template`, HTML `html/template`, over `billing.MessageData` (version `MessageDataVersion`), with `missingkey=error` and `functions` (comparisons, logic, `len`, `default`, `upper`, `lower`); amounts are `moneyutil.FormatAmount`. `compile` parses each part alone and `vet` refuses `range`, `define`/`block`, variables, a `template` call but the layout's one body, and every other function; a part's source is at most `maxSource` (64 KiB) and renders through `capped` (256 KiB). `typecheck` walks every branch's field chains against `billing.MessageData` by reflection, refusing arguments to a field and comparisons of unlike kinds. A document is checked by `Check` (every event type against its `Sample` in every language it names) where it loads: `checkMessages` in the app's merchant configuration sync and `merchantbootstrap.ScopeDeclaration`; a refused one is `Rejected` under `merchantdocs.MessagesDoc` and the version served before keeps serving. `Service.Preview` renders over a sample fact with the merchant's own profile and an optional candidate template; `Service.Test` sends that rendering to the merchant's `alert_email` only, `TestCap` (ten) an hour per merchant, counted in the abuse state (`Service.Abuse`).

The built-in layout's greeting and footer are English, and `data.go` formats dates in English in UTC; contacts carry no language, so every customer gets the merchant's `default_language` templates. A non-English merchant must replace the layout as well as the templates; dates stay English.

**What the facts carry.** Endings record their cause for the confirmation: `CancelMembershipTx` (`CancelMembershipParams.EndedReason`: `admin` for staff, `refund` for a refund), `FailMembership` (`expired` or `non_recoverable` when a decline ends the subscription, with the renewal's `amount_due`; one payment-issue fact per dunning case, `subscriptions.PaymentIssueNoticeID`) and `ExpireAwaitingMethod` (`expired`); the converge `notifyPass` records `access_ended`, deduplicating only against a `premium_ended` fact for the same customer and product at or after the window closed. `refund_completed` is written by `PaymentService.queueRefundReceipt` where a refund settles (one the provider reported only within `RefundReceiptWindow`, seven days of its refund time), with `voided` for a reversal `VoidTransactionID` names. `premium_started` carries the first period and, when charged, the amount (`membershipCharge`); `premium_renewed` carries the renewed period and the amount charged with its currency.

`payment_method_auto_updated` has a sample and templates but no writer in OpenRails today; it is reserved for a card account-updater notice and kept for hosts and future writers.

An upcoming charge notice, for example seven days before an annual or post-trial charge, is planned but not built because no host has trials or annual prices today.

**Account inbox.** With `Deps.Notifications` set, `publishInbox` runs inside `NotificationService.create`'s transaction. `inboxKey` selects payment issues (`notificationinbox.PaymentIssueKinds`) not caused by a checkout or change click, `premium_ended` with `access_ended`, and `premium_renewed` with `downgrade_applied`; every other fact stays in the log only. `issueRevision` upserts `notification_issue_revisions` (`PublishNotificationIssue`) under `notificationinbox.RequireOrdering` (a per-merchant shared advisory lock, refused while `merchant_controls.inbox_restore_required`, which an archive restore sets), then `Sink.Publish` joins the same transaction. `notificationinbox.Withdraw` bumps and tombstones only keys that were published: on settlement (`WithdrawInvoicePaymentNotices`, `WithdrawInvoice`), an accepted card (`WithdrawMethodNotice`), confirmed payment or reinstatement (`WithdrawSubscriptionPaymentNotices`) and restored access. The channel's `Recipient` maps the exact issuer and customer UUID; `adapters/authkit.Notifications` skips other merchants and unlisted issuers. `LocalClient.ExportNotificationOrdering` takes `LockOrdering` for its snapshot; `RestoreNotificationOrdering` re-arms the channel after an archive restore.

**Email.** One sender per deployment: `Deps.Email` (`config.EmailSender`: `Send`, `CheckHealth`); nil sends none. `smtpmail.EmailSender` (`adapters/smtpmail`) wraps a `helpers/smtp` sender a host opened; the standalone server builds one from `email_smtp` (`hostdeps.NewEmailSender`; it does not connect until it sends) and lends it to AuthKit for account email (`controlplane.AuthKitSender`). Neither sets a `Message-ID`: helpers/smtp mints a random one, so a send repeated after a crash is not deduplicated by mail clients. The same sender carries merchant alerts ([findings and alerts](findings.md)).

A send whose answer from the mail server is lost is sent again on retry; `helpers/smtp` mints a random `Message-ID` per send, so a mail client cannot deduplicate the two. A deterministic `Message-ID` needs a `helpers/smtp` change first.

The profile's `from_email` is checked for syntax only and becomes the From and SMTP envelope sender through the deployment's own mail account; `alert_email`, where test messages go, is unverified too. This is safe only in a single-tenant deployment where configuration editors are trusted to send as that address: deployments hosting outside merchants must restrict who sets `from_email` (a sender-domain allow-list is planned before taking outside merchants), and its domain must be one the mail account may send for (SPF/DKIM).

There is no Reply-To: a customer who replies writes to the From address, so a merchant without `from_email` gets replies at the deployment's address; set `from_email`.

## Interfaces

- Go: `Client.ListCustomerMessages`, `PreviewMessage`, `CreateTestMessage`; `LocalClient.ExportNotificationOrdering`, `RestoreNotificationOrdering`; `Deps.Notifications` (`openrails.NotificationChannel`), `Deps.Email`, `Deps.MessageRenderer`; `billing.MerchantProfile.NotificationURL`.
- HTTP: `GET /v1/admin/customers/{customer_id}/messages` (`merchant:customer:read`), `POST /v1/merchant/messages/preview` (`merchant:config:read`), `POST /v1/merchant/messages/test` (`merchant:config:manage`).
- Configuration: the merchant's `messages` document and `alert_email`, `email_smtp`.
- Jobs: `openrails.customer_message`, `openrails.cleanup_expired_data`.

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
The message log is a support read (`merchant:customer:read`); a preview is a configuration read and a test a configuration change. A send job binds its merchant (`merchant.WithID`) before it reads. Inbox recipients are mapped by exact issuer and UUID.

Checks:
- The receipt store scopes every customer read and write to its merchant ID.
- OR-J39-S16: another merchant's credential lists none of the customer's messages.
- `adapters/authkit.Notifications` skips another merchant and an unlisted issuer.

### 5. Contracts match the code
Every route here is one catalog entry (`internal/http/routes/messages.go`) that generates its `Client` method, OpenAPI and TypeScript types; the in-process and remote `Client` both send it through `Client.send`. `billing.CustomerMessage`, `MessageData` and `MessageSettings` are in `api/go.txt`, and templates read `MessageData` of `MessageDataVersion`.

Checks:
- `go run ./scripts/contracts` finds `client_gen.go`, `api/openapi.json`, `api/go.txt` and the route tables current.
- OR-J39-S16 reads the message log in process and remotely alike.

### 6. Data lifecycle
`internal/retention/tables.go` classes User Intelligence's `delivery_receipts` as rows (deleted 731 days after `created_at`, `retention.CustomerMessages`: dispute evidence), and `notification_issue_revisions` as state; each table comment states its class. None is partitioned. Disabled messages delete their receipts at send time; their facts stay in the event log. A customer's erasure deletes their messages, and a merchant purge all of the merchant's; a merchant archive carries no message.

Checks:
- `CleanupExpiredDataWorker` deletes messages past 731 days in bounded batches through `DeleteBefore`.
- SCIM erasure removes the subject’s receipts and merchant purge removes that scope’s receipts.
- `merchantarchive` excludes User Intelligence's `delivery_receipts` and the inbox ordering state (`excludedTables`: a restore sends nothing again).

### 7. Work scales with activity
A message and its send job are written by its fact's transaction; nothing reads for messages to queue.

Checks:
- `billingfact.Record` queues the job with the fact (OR-J39-S26: a fleet the engine never started sends it; OR-J39-S27: a fact recorded twice queues one message and one job).
- `Claim` counts recent sends for one customer using `delivery_receipts_subject_idx`.
- `SendArgs.InsertOpts` deduplicates by args across states, completed included.

### 8. Abuse protection
A customer is sent at most ten messages an hour. Messages past the cap wait queued until the customer is under it, so a runaway producer shows as a growing backlog and a `life.customer.messages_rate_limited` finding. A test message goes only to the merchant's `alert_email`: its request has no address, and a merchant sends ten an hour. `alert_email` and `from_email` are one mailbox each, stored as its address. Templates escape every value in HTML, call a fixed set of functions and render in time and size linear in their source.

Checks:
- `Claim` counts under a per-customer transaction lock. Its attempt check admits one worker when two observed the same receipt (OR-J39-S31). OR-J39-S05 checks that the message past the cap waits with a finding; OR-J39-S42 sends it once the window passes, including a cap snooze on the last attempt.
- `CreateTestMessageParams` names no recipient; OR-J39-S18 refuses a `to` field (`unknown_field`).
- `TestHTMLEscapesWhatItIsGiven` renders script and `javascript:` values inert.
- `Service.Test` counts `customer_message_test:<merchant>` past `TestCap` (OR-J39-S18).
- `TestTemplatesCannotGrowWithoutBound` and `TestARenderStopsAtItsCap` refuse loops, recursion and amplifying functions and cap a render.

### 9. Destructive-action safeguards
A billing restore sends customers nothing again, and a fact on a test PSP sends nothing.

Checks:
- A restore writes archived rows directly and never records a fact; the event log and User Intelligence's `delivery_receipts` are not archived: OR-J39-S02 restores a merchant whose source logged a message and finds none, and no send job, at the destination.

## Tests

- `critical/customer_messages_test.go`: OR-J39-S01 (one receipt across a replayed fact and a refused send), S02 (a restore sends nothing), S03 and S04 (`no_contact`, `test_environment`), S05 (the message past the cap waits with a finding), S06 and S30 (erasure: the message log, and the notification facts in the event log), S07 and S08 (a merchant template; a refused document), S09, S13, S14 and S15 (each cancellation cause sends one confirmation; a refund's access end none), S10 (price change), S11 (refund receipts), S12 (`Deps.MessageRenderer`), S16 (the log route), S17 (preview), S18 (test send and its cap), S19 (SMTP refusals through helpers/smtp), S20 (a last attempt cut off mid-send), S21 (a declined checkout), S22 (a refund found late), S23 (a void), S24 (the subscription receipt), S25 (a staff refund completed late), S26 (a message sent with no dispatcher running), S27 (a fact recorded twice), S31 (two attempts observed the same receipt), S40 (operator resend after a last-attempt failure, with a dry run), S41 (outage snoozes, send-failing recovery and a missing sender finding), S42 (a cap snooze on the last attempt stays queued and sends once the window passes), S43 (an enabled renewal email shows the amount charged), S44 (access-ended notices deduplicate per product), S45 (a disabled purchase receipt keeps its fact but sends no email and leaves no message in the log), S46 (a DATA 5xx raises a sender-refused finding without its reply text and uses an attempt). `internal/modules/messages` has unit tests of rendering, defaults, `Check`, template bounds and type checks, and `refusalOf`.
- Inbox: OR-J31-S01 (a restore awaits its ordering snapshot). `TestAccountNotificationChannel` and `TestInvoiceNotificationRecovery` (`critical/account_notifications_test.go`) publish and withdraw against AuthKit's real store; they run with the suite but map to no scenario id.
- Gaps: no test refuses a message with an SMTP 5xx (`refused`), fails the host's renderer to `render_failed`, or ends a provider-mirrored subscription (told as `access_ended`).
