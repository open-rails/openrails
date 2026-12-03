# Incidents

One record of every problem OpenRails sees, how its operators hear of it, and what they may do about it: "do X, or dismiss". Reconciliation, converge, configuration checks, webhooks, holds and provider reads raise incidents; a correction that adopts what a provider states is applied where it is found and raises none; a provider fact OpenRails cannot place is an item of its cause's incident until the cause is fixed. Operators are told through the notice inbox ([account inbox](../embedded.md#account-inbox)), and staff work incidents in the console ([billing-ui](billing-ui.md)), with the Go client or the `openrails` CLI.

## Concepts

- **Incident**: one problem of one type about one subject, a row of `incidents`: a merchant's, or with no `merchant_id` the deployment's. It holds its severity, state (`open`, `resolved` or `dismissed`), episode, when it opened, was last seen and resolved, who acknowledged it, until when it is snoozed, who resolved or dismissed it and why, its evidence and recommended action. A grouped type's incident is one per subject per PSP.
- **Item**: one record an incident is about (a subscription, a charge, an account), a row of `incident_items` keyed by the incident and `key`, with a redacted body; it clears on its own when its record recovers, and the incident resolves with its last open item. An incident holds at most `incidents.ItemCap` items open; past that it counts the ones it dropped, except kept provider facts, which are never dropped. A dismissed item is never raised again.
- **Type**: `internal/incidents` registers every type (`incidents.Types()`): its severity, who resolves it (`condition`: OpenRails once it no longer holds; `recovery`: a recovery path such as a new card; `person`; `timeout`), what the fix is and who does it (`Fix`), and the hold and actions it declares. A type raised anywhere is registered (`TestEveryRaisedTypeIsRegistered`).
- **Episode**: one opening of an incident, from its first open item to its close. A closed incident seen again opens a new episode, its acknowledgement and snooze cleared.
- **Action**: what a person may approve on an incident (`incidents.Type.Actions`, its `actions`): `refund_charge`, `cancel_and_refund`, `cancel_provider_schedule`, `revoke_access`, `grant_access`, `cancel_operation`, and on `hold.controls` `release_held` and `discard_held`. Each names its permission pair (`incidents.Spec`). What an item's action acts on is the item's `recommendation` (`internal/reconcile/recommend`).
- **Pull finding**: what a provider read found that it could not apply itself, a `pull.*` incident, one per record.
- **Orphan**: a provider fact OpenRails cannot place, kept as an item of its cause's `orphan.unplaced` incident (`blocks.Keep`), with what placing it needs as its body.
- **Notice**: what one operator is told of an incident: published while it is open and needs a person, withdrawn when it closes.

## How it works

**Raising.** A rule over a signal ([signals and rules](#signals-and-rules)) or the code that finds a problem calls `incidents.Raise(ctx, q, incident, items...)`: it opens the incident of that type and subject, or sees it again (a closed one opens a new episode), and records its items. `incidents.Clear`, `ClearSubject` and `ClearPrefix` clear items whose record recovered; `incidents.Resolve` closes a subject with its items. Every write settles the incidents it touched in its own transaction: an open incident with no open item resolves (`SettleIncidents`). A converge pass clears the items of its standing kinds it no longer reports, by subject prefix. A dismissed incident keeps its items and resolves when they clear.

**Routes.** `GET /v1/merchant/incidents` answers open incidents unless a state is named, most severe first, then oldest, without snoozed ones; `scope=deployment` answers the deployment's, which needs the route's `root:` permission. `GET /v1/merchant/incidents/{id}` and `GET /v1/merchant/incidents/{id}/items` read one and its items. `POST …/acknowledge` records someone on it; `POST …/snooze` hides it until a time, unless it grows graver. `POST …/dismiss` accepts it with a required reason; with `item`, dismisses one item, never raised again (the one way to discard a kept provider fact). `POST …/resolve` closes it, or one `item`, as a person's. A hold answers `incident_not_actionable` (its cause clearing resolves it), and an incident of kept facts `incident_not_actionable` to all but an item's dismissal.

**Actions.** `POST /v1/merchant/incidents/{id}/actions/{action}` approves one of an open incident's actions, saying why: on the items `items` names, else its one open item; a hold's `release_held` and `discard_held` on the operations it holds that `operations` names (`release_held` without any: every one, which must number `expect`, else `expected_count_mismatch` and nothing is released). Only a person approves, holding the incident route's `merchant:config:manage` and the action's own pair: `merchant:customer:manage` for a refund, cancel or access change, `merchant:pending-actions:manage` for an operation's release, discard or cancel. An action re-checks the facts it acts on before it sends anything, re-reading the charge at its PSP before a refund (`incident_facts_moved` when it is refunded, voided or charged back there) and the schedule at its provider before stopping it; a subscription live again moves the facts too. Its provider work runs through `provider_intents`, a refund or cancel admitted as the person's destructive action. Each item records the action and who approved it (`action`, `acted_by`, `acted_at`) and clears when its work completes: at once, or once every operation it queued (`intent_ids`, its `operation_ids`: a duplicate's refunds and its provider cancel) succeeded. A release makes each held system operation the approver's request (`provider_intents.approved_by`), so writes limited and held rebills no longer hold it; a discard cancels one that never reached its provider. A failure leaves the incident open with the error in its reason.

**Pull findings.** An enforcing provider read applies the local corrections that adopt what the provider states (a subscription, charge or refund it bills, a status or card it holds) and raises no incident for them; an earlier sighting resolves. What it cannot apply, or withholds (an ambiguous identity, the cancellation budget, evidence older than its first read), is a `pull.*` incident a person reads and resolves at the provider or dismisses; a charge after cancellation offers `refund_charge`, a schedule that outlives its subscription `cancel_provider_schedule`, a chargeback on a live subscription `revoke_access`. A read resolves the pull incidents it no longer sees; a dismissed one stays dismissed while seen.

**Orphans.** A live subscription on an unmapped price or unlinked provider customer, an event or charge naming an object not yet recorded, or NMI history on a vault no customer holds is kept as an item of its cause's `orphan.unplaced` incident, moving no money and canceling nothing. An item has one cause: kept under another it moves there. Fixing the cause releases it in the fixing transaction (`blocks.ReleaseOrphans`), which queues `openrails.orphans_place` while the incident is open; each placed item clears and drops its body. `openrails.hold_recheck` places the open causes no longer in force. An event that may have raced its object needs no person for an hour (`blocks.RaceWindow`). A kept body holds provider ids, amounts and codes, never a person's name, email or address; it is dropped when placed, or 540 days after it was last seen. A merchant holding open orphan items is refused a billing archive.

**Holds.** A type may hold a class of work (`incidents.Type.Hold`): every provider write of its merchant (`replicas.disagree`), one PSP's writes (`hold.psp_credentials`, `hold.psp_unavailable`), of them only those OpenRails initiates and the destructive ones (`psp.stale`: a customer's purchase runs), new destructive actions and irreversible provider writes (`hold.breaker`, the merchant's or the deployment's, which holds every merchant), contact erasures (`hold.erasures`), a Solana plan owner's pulls (`hold.solana_plan_owner`), or what a merchant's control holds (`hold.controls`, subject `readonly`, `limited`, `rebills` or `disarmed`). One gate, `holds.Check`, reads the merchant's controls and the open holding incidents for each provider write; what it stops waits on the incident (`provider_intents.blocked_by`, `psp_reads.blocked_by`) and polls nothing. A control or the replicas' agreement opens its incident when it first parks work; the others are opened by what finds them. However a holding incident closes, its transaction releases what it held, in batches of 500 with their wakes, in creation order; held work whose window ends meanwhile expires instead. Its evidence counts the waiting operations and reads when read. `openrails.hold_recheck` resolves, every five minutes, a trip past its `expires_at`, and each hold opened on parking whose truth cleared or that nothing waits on; its cost is the open holds. A breaker trip or an erasure hold is resolved by a person (`ResolveIncident` with a reason, never dismissed), other than the one whose action opened it: that restarts the breaker's windows or the erasure budget. Any other hold is neither resolved nor dismissed by a person: its cause clearing resolves it.

**Notices.** A transition that leaves an incident open and needing a person (opened, a new episode, graver) or closes one that was, queues `openrails.incident_notice` in the same transaction, and a merchant's incident records `incident.opened`, `incident.updated` or `incident.resolved` on the merchant event stream. The job reads the incident under its notice's lock and publishes its notice to each of its audience's operators, or withdraws it, through `incidents.Inbox`: `notificationinbox` adapts a `notify.Publisher`. A merchant's operators are its channel's (`NotificationChannel.Operators`, or the merchant document's `notifications.operators`), the deployment's are `Deps.DeploymentNotifications`. Each change carries the database clock as its sequence, so jobs may run in any order. Each episode is its own notice, and a new episode's publication withdraws the one before. A grouped type (orphans) has one notice per type and PSP while any is open. A notice carries the incident's link (`<console>/ops?incident=<id>`) and the actions available, each its route. No inbox or no operator tells no one; the incident stays on the console.

## Signals and rules

A **signal** is something OpenRails measures (`internal/signals`), a merchant's or the deployment's, about a subject (a webhook's source, a PSP, a PSP and who ran the attempt, a rail). A **counted** signal is an occurrence nothing else stores: `webhook.accepted`, `webhook.rejected` (a delivery to a source that failed verification), `webhook.unresolved` (the deployment's: a delivery naming no known account) and `webhook.drift` (a change a PSP read applied while no webhook had arrived since the read before). `signals.Counter.Count` sums them in each process's memory and adds the sums to `signal_counts` (one row per merchant, signal, subject and hour, kept 90 days) every two seconds, so a flood costs a counter, not a write per request. A **derived** signal reads facts already kept: `payments.new_card_declines`, `payments.rebill_failures`, `payments.system_errors`, `payments.credential_refusals` and `payments.renewal_refusals` run the metrics measures the payment health page reads, by PSP and owner.

A **rule** (`signals.Rules()`) names a signal, a window and one condition, and raises an incident of its type with subject `<rule>:<signal subject>` while the condition holds, resolving it once it no longer does. Each condition has a raise level and a lower clear level that holds an incident already raised: **threshold** (at least N in the window), **ratio** (over a percentage of a minimum volume), **rise** (a share a number of points over the baseline period before the window) and **absence** (none in the window where the baseline's pace expects some; once raised it holds until one arrives).

| Rule | Signal | Window | Condition | Incident |
|---|---|---|---|---|
| `rejected` | `webhook.rejected` | 1 hour | at least 10, held from 3 | `psp.webhooks` |
| `drift` | `webhook.drift` | 1 day | at least 3, held from 1 | `psp.webhooks` |
| `silent` | `webhook.accepted` | 1 day | none where the week before expects 3, held until 1 arrives | `psp.webhooks` |
| `new_card_declines` | `payments.new_card_declines` | 1 day | 10 points over the 28 days before (held from 5), 50 attempts in each | `payments.failing` |
| `rebill_failures` | `payments.rebill_failures` | 1 day | 10 points over the 28 days before (held from 5), 50 renewals in each | `payments.failing` |
| `rebill_failure_rate` | `payments.rebill_failures` | 1 day | over 25% (held over 20%) of 50 renewals | `payments.failing` |
| `system_errors` | `payments.system_errors` | 1 hour | over 2% (held over 1%) of 20 attempts | `payments.failing` |
| `credentials_refused` | `payments.credential_refusals` | 26 hours | at least 1, critical | `payments.failing` |
| `renewals_refused` | `payments.renewal_refusals` | 26 hours | at least 1 | `payments.failing` |

`openrails.signal_rules` evaluates them hourly for the merchants whose signals moved in the last 28 hours (a count, or a payment attempt) or with an incident a rule raised still open. A counted signal's window is whole hours, the hour holding its start included. The 26-hour windows outlast a refused renewal's longest wait between sends.

**Export.** With `Deps.Meter`, OpenRails reports `openrails.signals` (each counted signal's occurrences, by `signal`) and `openrails.incidents.open` (open incidents of every merchant and the deployment, by `type` and `severity`); no instrument names a merchant, PSP or customer. The standalone server serves them on its `/metrics`.

## Interfaces

- HTTP, `merchant:config:read` to read and `merchant:config:manage` to act (the deployment's with their `root:` twins): `GET /v1/merchant/incidents`, `GET /v1/merchant/incidents/{id}`, `GET /v1/merchant/incidents/{id}/items`, `POST /v1/merchant/incidents/{id}/acknowledge`, `POST /v1/merchant/incidents/{id}/snooze`, `POST /v1/merchant/incidents/{id}/dismiss`, `POST /v1/merchant/incidents/{id}/resolve`; `POST /v1/merchant/incidents/{id}/actions/{action}` (a person only, with the action's own pair).
- Merchant events: `incident.opened`, `incident.updated`, `incident.resolved`.
- Jobs: `openrails.incident_notice`, `openrails.orphans_place`, `openrails.signal_rules`.

## Guarantees

### 1. Exactly-once provider calls
An action's provider writes go through `provider_intents`, a refund keyed by its incident and payment, so approving it twice refunds once; notices call no payment provider, and a notice job is unique by its transition.

### 2. Agreement with providers
An incident records a disagreement; an action runs only after its re-check finds the facts it acts on still hold at the provider. A provider read resolves the pull incidents it no longer sees; an orphan's item clears when it lands by any path.

### 3. Exact money
Does not apply: incidents carry evidence, not balances.

### 4. Access control and tenant isolation
Every incident route is a merchant-configuration route; every query names the merchant, and a merchant's credential reads only its own incidents (another's is `resource_not_found`). The deployment's incidents need the route's `root:` permission in the Authenticator's root scope.

### 5. Contracts match the code
Each route is one catalog entry (`internal/http/routes/ops.go`) that generates its `Client` method, OpenAPI and TypeScript types.

### 6. Data lifecycle
`incidents` is classed rows: resolved incidents are deleted 366 days after they were resolved and last seen, with their items (`retention.ResolvedIncidents`). `signal_counts` rows are deleted 90 days after their hour (`retention.SignalCounts`).

### 7. Work scales with activity
A notice is queued only on a transition; nothing sweeps incidents. A counted signal costs one row per merchant, signal, subject and hour, however many occurrences; the rules look only at merchants whose signals moved or whose rule incidents are open. Writers settle only the incidents whose items they touched, by the open-items index, and a read counts a page's open items the same way (`TallyIncidentItems`).

### 8. Abuse protection
No customer-facing entry point. Item bodies are redacted (`incidents.Redact`) before they are stored.

### 9. Destructive-action safeguards
Approving an action is a person's act, at most 100 items a call, each refund and cancellation admitted through the destructive policy. A breaker trip's incident cannot be resolved around its hold.
