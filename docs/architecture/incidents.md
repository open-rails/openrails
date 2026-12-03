# Incidents

One record of every problem OpenRails sees, and how its operators hear of it. Reconciliation, converge, configuration checks, webhooks, holds and provider reads raise incidents; a provider read's incident that carries a change is a proposal a person approves or dismisses; a provider fact OpenRails cannot place is an item of its cause's incident until the cause is fixed. Operators are told through the notice inbox ([account inbox](../embedded.md#account-inbox)), and staff work incidents in the console ([billing-ui](billing-ui.md)), with the Go client or the `openrails` CLI.

## Concepts

- **Incident**: one problem of one type about one subject, a row of `incidents`: a merchant's, or with no `merchant_id` the deployment's. It holds its severity, state (`open`, `resolved` or `dismissed`), episode, when it opened, was last seen and resolved, who acknowledged it, until when it is snoozed, who resolved or dismissed it and why, its evidence and recommended action. A grouped type's incident is one per subject per PSP.
- **Item**: one record an incident is about (a subscription, a charge, an account), a row of `incident_items` keyed by the incident and `key`, with a redacted body; it clears on its own when its record recovers, and the incident resolves with its last open item. An incident holds at most `incidents.ItemCap` items open; past that it counts the ones it dropped, except kept provider facts, which are never dropped. A dismissed item is never raised again.
- **Type**: `internal/incidents` registers every type (`incidents.Types()`): its severity, who resolves it (`condition`: OpenRails once it no longer holds; `recovery`: a recovery path such as a new card; `person`; `timeout`), what the fix is and who does it (`Fix`), and the hold and actions it declares. A type raised anywhere is registered (`TestEveryRaisedTypeIsRegistered`).
- **Episode**: one opening of an incident, from its first open item to its close. A closed incident seen again opens a new episode, its acknowledgement and snooze cleared.
- **Proposal**: a `pull.*` incident carrying a `change`, its basis, evidence digest and source; only `proposals.Executor` applies it, through `/v1/merchant/pending-actions/proposals`.
- **Orphan**: a provider fact OpenRails cannot place, kept as an item of its cause's `orphan.unplaced` incident (`blocks.Keep`), with what placing it needs as its body.
- **Notice**: what one operator is told of an incident: published while it is open and needs a person, withdrawn when it closes.

## How it works

**Raising.** Every raiser calls `incidents.Raise(ctx, q, incident, items...)`: it opens the incident of that type and subject, or sees it again (a closed one opens a new episode), and records its items. `incidents.Clear`, `ClearSubject` and `ClearPrefix` clear items whose record recovered; `incidents.Resolve` closes a subject with its items. Every write settles the incidents it touched in its own transaction: an open incident with no open item resolves (`SettleIncidents`). A converge pass clears the items of its standing kinds it no longer reports, by subject prefix. A dismissed incident keeps its items and resolves when they clear.

**Routes.** `GET /v1/merchant/incidents` answers open incidents unless a state is named, most severe first, then oldest, without snoozed ones; `scope=deployment` answers the deployment's, which needs the route's `root:` permission. `GET /v1/merchant/incidents/{id}` and `GET /v1/merchant/incidents/{id}/items` read one and its items. `POST …/acknowledge` records someone on it; `POST …/snooze` hides it until a time, unless it grows graver. `POST …/dismiss` accepts it with a required reason; with `item`, dismisses one item, never raised again (the one way to discard a kept provider fact). `POST …/resolve` closes it, or one `item`, as a person's; with `approve` it first runs the structured recommendation, which also needs the permissions of the staff routes it runs (`handlers.IncidentActionRoutes`); a failed run leaves it open with the error in its reason. A `pull.*` incident answers `incident_is_proposal`, `hold.breaker` `permission_required` (it clears with its hold), and an incident of kept facts `incident_not_actionable` to all but an item's dismissal.

**Proposals.** `GET /v1/merchant/pending-actions/proposals` answers open proposals unless a state is named. `POST /v1/merchant/pending-actions/proposals/approve` takes 1 to 100 ids with an `Idempotency-Key`; each runs in its own transaction: a moved basis or evidence older than seven days resolves it `superseded`, disarmed destructive actions and readonly writes leave it open (`held`), a failure leaves it open with the error in its reason. `POST /v1/merchant/pending-actions/proposals/dismiss` dismisses with a reason. `openrails proposals foreign` dismisses a provider schedule nothing local names as not the merchant's.

**Orphans.** A live subscription on an unmapped price or unlinked provider customer, an event or charge naming an object not yet recorded, or NMI history on a vault no customer holds is kept as an item of its cause's `orphan.unplaced` incident, moving no money and canceling nothing. An item has one cause: kept under another it moves there. Fixing the cause releases it in the fixing transaction (`blocks.ReleaseOrphans`), which queues `openrails.orphans_place` while the incident is open; each placed item clears and drops its body. `openrails.hold_recheck` places the open causes no longer in force. An event that may have raced its object needs no person for an hour (`blocks.RaceWindow`). A kept body holds provider ids, amounts and codes, never a person's name, email or address; it is dropped when placed, or 540 days after it was last seen. A merchant holding open orphan items is refused a billing archive.

**Holds.** A type may hold a class of work (`incidents.Type.Hold`): every provider write of its merchant (`replicas.disagree`), one PSP's writes (`hold.psp_credentials`, `hold.psp_unavailable`), of them only those OpenRails initiates and the destructive ones (`psp.stale`: a customer's purchase runs), new destructive actions and irreversible provider writes (`hold.breaker`, the merchant's or the deployment's, which holds every merchant), contact erasures (`hold.erasures`), a Solana plan owner's pulls (`hold.solana_plan_owner`), or what a merchant's control holds (`hold.controls`, subject `readonly`, `limited`, `rebills` or `disarmed`). One gate, `holds.Check`, reads the merchant's controls and the open holding incidents for each provider write; what it stops waits on the incident (`provider_intents.blocked_by`, `psp_reads.blocked_by`) and polls nothing. A control or the replicas' agreement opens its incident when it first parks work; the others are opened by what finds them. However a holding incident closes, its transaction releases what it held, in batches of 500 with their wakes, in creation order; held work whose window ends meanwhile expires instead. Its evidence counts the waiting operations and reads when read. `openrails.hold_recheck` resolves, every five minutes, a trip past its `expires_at`, and each hold opened on parking whose truth cleared or that nothing waits on; its cost is the open holds. A breaker trip or an erasure hold is resolved by a person (`ResolveIncident` with a reason, never dismissed), other than the one whose action opened it: that restarts the breaker's windows or the erasure budget. Any other hold is neither resolved nor dismissed by a person: its cause clearing resolves it.

**Notices.** A transition that leaves an incident open and needing a person (opened, a new episode, graver) or closes one that was, queues `openrails.incident_notice` in the same transaction, and a merchant's incident records `incident.opened`, `incident.updated` or `incident.resolved` on the merchant event stream. The job reads the incident under its notice's lock and publishes its notice to each of its audience's operators, or withdraws it, through `incidents.Inbox`: `notificationinbox` adapts a `notify.Publisher`. A merchant's operators are its channel's (`NotificationChannel.Operators`, or the merchant document's `notifications.operators`), the deployment's are `Deps.DeploymentNotifications`. Each change carries the database clock as its sequence, so jobs may run in any order. Each episode is its own notice, and a new episode's publication withdraws the one before. A grouped type (orphans) has one notice per type and PSP while any is open. A notice carries the incident's link (`<console>/ops?incident=<id>`) and the actions available, each its route. No inbox or no operator tells no one; the incident stays on the console.

## Interfaces

- HTTP, `merchant:config:read` to read and `merchant:config:manage` to act (the deployment's with their `root:` twins): `GET /v1/merchant/incidents`, `GET /v1/merchant/incidents/{id}`, `GET /v1/merchant/incidents/{id}/items`, `POST /v1/merchant/incidents/{id}/acknowledge`, `POST /v1/merchant/incidents/{id}/snooze`, `POST /v1/merchant/incidents/{id}/dismiss`, `POST /v1/merchant/incidents/{id}/resolve`.
- HTTP, proposals, `merchant:pending-actions:read` and `merchant:pending-actions:manage`: `GET /v1/merchant/pending-actions/proposals`, `POST /v1/merchant/pending-actions/proposals/approve`, `POST /v1/merchant/pending-actions/proposals/dismiss` (a person only).
- Merchant events: `incident.opened`, `incident.updated`, `incident.resolved`.
- CLI: `openrails proposals` (`list`, `show`, `approve`, `dismiss`, `foreign`, `runs`).
- Jobs: `openrails.incident_notice`, `openrails.orphans_place`.

## Guarantees

### 1. Exactly-once provider calls
A proposal's provider writes go through `provider_intents`; notices call no payment provider, and a notice job is unique by its transition.

### 2. Agreement with providers
An incident records a disagreement; a proposal applies only while its basis holds, else it is `superseded`. A provider read resolves the proposals it no longer sees; an orphan's item clears when it lands by any path.

### 3. Exact money
Does not apply: incidents carry evidence, not balances.

### 4. Access control and tenant isolation
Every incident route is a merchant-configuration route; every query names the merchant, and a merchant's credential reads only its own incidents (another's is `resource_not_found`). The deployment's incidents need the route's `root:` permission in the Authenticator's root scope.

### 5. Contracts match the code
Each route is one catalog entry (`internal/http/routes/ops.go`) that generates its `Client` method, OpenAPI and TypeScript types.

### 6. Data lifecycle
`incidents` is classed rows: resolved incidents are deleted 366 days after they were resolved and last seen, with their items (`retention.ResolvedIncidents`).

### 7. Work scales with activity
A notice is queued only on a transition; nothing sweeps incidents. Writers settle only the incidents whose items they touched, by the open-items index, and a read counts a page's open items the same way (`TallyIncidentItems`).

### 8. Abuse protection
No customer-facing entry point. Item bodies are redacted (`incidents.Redact`) before they are stored.

### 9. Destructive-action safeguards
Approving proposals is a person's act, at most 100 ids a call, each cancellation admitted through the destructive policy. A breaker trip's incident cannot be resolved around its hold.
