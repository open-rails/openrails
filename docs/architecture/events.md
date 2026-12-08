# Events

OpenRails records each committed billing fact in an ordered, retained event log per merchant: the integration surface a host reads for anything OpenRails does not do itself. Customer notices are told from it ([customer notices](customer-messages.md)), and balance crossings write their facts to it. Integration guides: [events](../client.md#events) and [balance notices](../client.md#usage-and-running-charges).

## Concepts

- **Fact**: one immutable row of the event log, id `evt_…` (source `host`; legacy retained `hev_…` rows remain readable within the 90-day window) or `ntf_…` (source `notification`, internal to customer notice delivery and filtered out of external `GET /v1/events` reads and `event_log.updated` notices). A customer's erasure clears its notification facts' subject and data (`erased_at`); each keeps its position and id, and no read lists it. The erasure itself is the host fact `customer.erased`.
- **Host event**: a typed financial transition (`billing.HostEventType`): `payment.settled`, `payment.refunded`, `payment.failed`, `subscription.{created,updated,renewed,canceled,past_due,resumed,ended}` (`renewed` when a paid period follows the last, never for an upgrade, which restarts the period and is `updated`; `ended` once per ending of a canceled subscription), `dispute.{created,updated,closed}`, `invoice.{created,finalized,paid,requires_action,payment_failed,voided,marked_uncollectible}`, `customer.{created,updated,erased}`, `payment_method.{attached,detached,updated}`, `credit_grant.{created,revoked,expired}`, `checkout.session.completed`, `checkout.session.expired`, `delinquency.*`, `balance.low`, `balance.depleted`, `receivable.high` (`billing.ReceivableHostEvent`, once per crossing of what the customer owes over its amount-due line: [wallets and receivables](credits.md#balance-and-amount-due-alerts)), `product.entitlements_changed`, `mandate.revoked`, `psp.stale`, `psp.recovered` (`billing.PSPHostEvent`, once per crossing of a PSP's stale episode: [payment providers](payment-providers.md#staying-in-sync)), and `incident.{opened,updated,resolved}`. `customer.erased` (`billing.CustomerErasedHostEvent`: the customer's id and issuer, nothing of the person; written by each erasure as it runs, [customer directory](customer-directory.md#how-it-works), for a host to erase what it keeps of the customer).
- **Notification fact**: a customer-facing fact (`models.NotificationEventType`), e.g. `payment_method_failed`, `subscription_ended`, `usage_charged`, `balance_low`.
- **Cursor**: an opaque position in one merchant's stream, bound to its epoch, merchant and type filter.

## How it works

**Capture.** Producers write host facts through `hostevents.Record`, which holds each type to its shape (subject, payment, amount, currency) and appends it to the log under an id derived from its dedupe key (`hostevents.ID`), and customer facts through `billingfact.Record` under `ntf_<id>` with their notice job ([customer notices](customer-messages.md)), in the domain transaction. Each fact is appended to the merchant's log by `eventlog.Append`, which refuses a fact whose merchant differs from the context's. A transaction OpenRails commits keeps its facts as the event-log commit stage (`db.StageEventLog`), which runs after every other lock it takes: it locks each touched `eventlog_streams` row in merchant order, numbers the facts into `eventlog_events` and notifies `<schema>.eventlog`. A host's own transaction (`Charges.Start`, `Charges.Stop`) numbers them at once and holds the stream until it commits, so a host calls those methods last, commits promptly and runs at READ COMMITTED ([calling the engine](../embedded.md#calling-the-engine)). Positions are assigned under the stream lock, so no reader sees a later fact before an earlier one commits. Each fact's `recorded_at` is at least a microsecond past its stream's last (`AppendEventLogEvents`), so it too is strictly increasing in commit order, and a restored stream resumes past it by the clock: a customer notice's sequence ([customer notices](customer-messages.md#how-it-works)). `eventlog.PublicData` writes money fields as decimal strings and prefixes ids (`pay_`, `in_`, `sub_`). Facts are immutable (`eventlog_immutable`). An id the log retains appends nothing: the first fact recorded under it stands, so a transition recorded again within the 90 days collapses into the first. A billing archive carries no facts, so a restored merchant's dedupe memory starts empty. A merchant's stream is created when it is registered. A billing archive restore writes rows directly and captures nothing.

**Reading.** Both tables are keyed by `merchant_id`: a stream row per merchant, its facts by position and unique by id. `eventlog.List` reads the merchant's `source = 'host'` rows of `eventlog_events` and `eventlog_streams` in one read snapshot through the helpers module's `eventlog.Log`. Internal `source = 'notification'` rows remain in `eventlog_events` so customer-notice delivery and `customer.erased` withdrawals share one commit-ordered sequence, while external readers and `event_log.updated` notices see host facts only. A `type` filter names host event types: any other, a notification fact's type included, is `400 invalid_query` naming the host event that replaced it where one did, since a cursor filtered on it would never read a fact. OpenRails keeps no reader state. A cursor below the stream's floor is `410 event_cursor_expired`; a malformed one, or one from another merchant or filter, is `400 invalid_cursor`. `CleanupExpiredDataWorker` calls `eventlog.PruneMerchantTx` per merchant (bounded per-merchant batches; `AdvanceEventLogFloor` records the floor, so expiry is told apart from an empty page).

**Event notices.** A merchant whose document names `event_notices` is told that its log moved, Stripe's thin-event pattern: `eventlog.Append` looks the destination up when a `host` fact is appended (`eventnotice.Wanted`: only a merchant known to name none is skipped; internal `notification` facts trigger no webhook notice), and the commit stage queues one `openrails.event_notice` job per told merchant while it holds the stream's lock (`eventnotice.Queue`, unique by merchant while waiting or running). The job (`eventnotice.Deliver`) reads the stream's position after commit and posts `{"type": "event_log.updated", "data": {"merchant_id", "position"}}`, signed per Standard Webhooks with the destination's secret (`helpers/notify/webhook`), id `msg_<merchant>_<position>`, so a retry is the same message. It then completes itself under the stream's lock (`river.JobCompleteTx`): a fact committed while it posted is seen there and queues one follow-up `eventnotice.Pace` (a second) later, and a fact committed after it completes queues a new job. A failed post is retried, attempt⁴ seconds capped at an hour. No event data leaves: the host reads from its cursor, which keeps the log's order. While the merchant's writes are readonly the job sends nothing (`eventnotice.ErrReadOnly`): a copied or restored book shares its document's URL and must not tell the real host. It snoozes `eventnotice.Hold` (a minute) at a time, and raising the writes or arming the book wakes it at once (`controls.WakeNotices`, with the customer notices), when it tells the position then current; facts appended meanwhile join it. No table holds notice state; River's job is the only record.

**Balance notices.** `MoneyService.ApplyBalanceAction` checks the live balance in the transaction that changed it. An alert is open while the balance is at or under its line. `tellBalanceAlerts` reads the wallet's alert state (`credit_balances.low_alerted_at`, `depleted_alerted_at`) unlocked and tells an open alert whose column is NULL, setting it with `SetBalanceAlerts` only if the state is still what it read; a check that finds it moved first decides again, so a crossing is told once, the host event and customer notice commit together, and only an account whose alerts change is held until its check commits (OR-J25-S303). A column is cleared, re-arming its alert, when the balance is back above that alert's line, by any movement (a funding, a give-back, a credit line), or when its own line changes (`RearmLowBalanceAlerts`); the depleted alert ignores the low line. While a lapsed grant awaits its expiry nothing re-arms: the expiry owns the crossing. Crossing both thresholds in one transaction produces the two host events and one depleted customer notice. A credit expiration that depletes a balance records reason `expired`. Running accrual schedules its own future check. Balance facts are sent through the configured customer email path. A change of the merchant's default line (`openrails.settings_follow`) re-arms the alerts told before it of accounts without their own line and checks them again, narrowed to those told, whose stored balance is at or under the higher line, or with usage or running charges not yet posted: an account pushed under it only by holds is told at its next balance change. The same check judges what the customer owes in a registry currency against its amount-due line (`tellDueAlert`, `receivables.due_alerted_at`): `receivable.high` and the `receivable_high` notice commit together, once per crossing, re-armed once it is back under the line or the line changes.

## Interfaces

- Go: `Client.Events` (an `eventlog.Reader`), `Server.ListEvents`.
- HTTP: `GET /v1/events` (`merchant:events:read`).
- Configuration: `settings.balance_notices`; the event log keeps 90 days (`retention.EventLog`).
- Jobs: `openrails.balance_deadline`, `openrails.credit_expiry`, `openrails.cleanup_expired_data`, `openrails.event_notice`.
- Push: a merchant document's `event_notices` (`billing.EventNoticesConfig`); hosts verify with `openrails.VerifyEventNotice`.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: this system calls no payment provider.

### 2. Agreement with providers
Does not apply: facts are written by the systems that agree with providers; this one only records them.

### 3. Exact money
Amounts are stored native: `hostevents.Fact.Amount` is an `int64`, the stored payloads (`hostevents.Balance` and the others, `models.NotificationData`) marshal native units as strings, and `eventlog.PublicData` stringifies money before a fact is stored. `eventlog.List` reads each money field as a major-unit decimal at its payload currency's scale in the merchant's registry (`eventlog.WireData`), which `billing.BalanceHostEvent` and the other typed payloads decode. Every money host event carries its currency; nothing here converts or sums across currencies.

Checks:
- `eventlog.PublicData` lists `amount`, `available_amount`, `owed_amount` and the other money keys it stringifies, and `eventlog.WireData` converts them at read; a money key without a currency, or in a code the registry does not hold, fails the read.
- `hostevents.Record` refuses a money event type without its currency, and any other with one.
- The stored payloads (`hostevents.Balance`, `hostevents.Invoice`, …) hold `int64` fields; `billing`'s same-named payloads hold `catalog.Decimal`.

### 4. Access control and tenant isolation
`GET /v1/events` checks `needEvents`. `eventlog.List` refuses a merchant other than the context's, every per-merchant query names `merchant_id`, and a cursor binds its merchant. `eventlog.Append` refuses a fact whose merchant differs from the context's scoped merchant.

Checks:
- `eventlog.List` returns an error when `merchant.FromContext` differs from its merchant.
- Every query in `event_log.sql` except the deployment-wide prune and discovery names `merchant_id`.

### 5. Contracts match the code
`GET /v1/events` is one catalog entry (`internal/http/routes/ops.go`) that generates its `Client` method, OpenAPI and TypeScript types; the in-process and remote `Client` both send it through `Client.send`. `billing.Event`, `EventPage` and `EventListParams` are in `api/go.txt`. A fact carries a `version` for payload changes.

Checks:
- `go -C tools run ./contracts` finds `api/openapi.json`, `api/go.txt` and the route tables current.
- `TestClientProbe` sends each catalog route's `Client` method and checks its method, path and query.
- `Client.Events` maps `invalid_cursor` and `event_cursor_expired` the same way for both clients.

### 6. Data lifecycle
`internal/retention/tables.go` classes `eventlog_events` as rows (event retention) and `eventlog_streams` as state; each table comment states its class. None is partitioned. A customer's erasure clears its notification facts in the log (`eventlog.EraseCustomer`, under the stream's lock, so a fact committing beside it is cleared too), keeps its host facts, which are billing, and records `customer.erased` in the same transaction, so a host that keeps the customer's data learns of it; a merchant purge clears the merchant's notification facts under the same lock (`PurgeMerchantNotificationFacts`). Both keep each cleared fact's position and id so a cursor resting on it reads on; no read lists it.

Checks:
- `CleanupExpiredDataWorker.sweepMerchant` prunes each merchant's log in bounded batches, at `retention.EventLog`, 90 days.
- `merchantarchive` excludes the event log with reasons.
- `eventlog_immutable` refuses every update but an erasure's.

### 7. Work scales with activity
Facts are pushed at commit; readers poll their own cursor, or are told when it moved: one notice job per merchant at a time, queued by the facts themselves. Deductions record threshold crossings in their transaction. Scheduled deadlines settle expired grants and check crossings from accrual. The hourly scan retries due credit expiries. Retention discovery finds merchants with expired events through `eventlog_merchant_retention`, and `eventlog.Prune` finds them through `eventlog_expired_merchants`.

Checks:
- Balance checks run for changed balances, grant expiries and scheduled accrual deadlines.

### 8. Abuse protection
No customer-facing entry point: the log is an application route.

### 9. Destructive-action safeguards
A destructive hold's host events commit with the hold ([incidents](incidents.md#9-destructive-action-safeguards)). Pruning is bounded per pass; otherwise facts go only with a merchant purge or a customer's erasure, and a billing restore captures nothing.

Checks:
- `merchantarchive.Import` inserts archived rows directly and calls no writer: nothing is captured or sent.

## Tests

- OR-J09-S01, OR-J09-S04, OR-J13-S01, OR-J14-S05 and OR-J22-S04 commit or roll back facts with their domain transaction; OR-J31-S01 restores into a new stream where source cursors answer `event_cursor_expired`.
- OR-J39-S30: a customer's erasure clears its notification facts, keeps its billing facts and other customers', and a cursor resting on an erased fact reads on.
- OR-J07-S27: an erasure records `customer.erased` with itself, naming only the customer; a waiting erasure records none. OR-J07-S28: a host's reader, in process and over HTTP, sees it once from its cursor.
- Balance notices: OR-J25-S04, OR-J25-S37, OR-J25-S40, OR-J25-S41, OR-J25-S42, OR-J25-S47, OR-J25-S48, OR-J25-S49, OR-J25-S52 (told once a crossing, re-armed above its line or at a new line, depleted never re-told by the low line).
- OR-J39-S35: cursors past retention expire before and after pruning; a caught-up cursor reads on, and a pruned fact's id can be recorded again.
- Gaps: `internal/eventlog` has no tests of its own.
