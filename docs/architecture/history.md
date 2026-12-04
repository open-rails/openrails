# History

Append-only history of what changed, who changed it and how: configuration history (`merchant_config_changes`), every change to the catalog, to a merchant's configuration documents and to its controls. A provider write's record is its `provider_intents` row: what was sent, where, who asked, when it executed and the provider's answer ([payment providers](payment-providers.md#writes-the-provider-write-ledger)). A subscription's history reads those rows beside its own transitions. What each system records is on its page: [catalog](catalog.md), [merchant configuration](merchant-configuration.md), [payment providers](payment-providers.md). Integration guide: [`GET /v1/merchant/changes`](../client.md#merchant-configuration-and-psps).

## Concepts

- **Entry** (`billing.LogEntry`, id `log_`): when (`occurred_at`), the actor (`billing.LogActor`: `staff:<invoker>` as the route gate admitted it, `customer:<invoker>`, or `system`, `file` and `vault` where no person acted), the source (`billing.LogSource`: `api`, `console`, `customer`, `catalog_apply`, `cli`, `reload`, `job`, `webhook`, `provider_read`), the object (`billing.LogObjectType` and its id), the action (`billing.LogAction`), a versioned payload (`history.Version`), and an optional reason, request id and operation id.
- **Configuration history** (`merchant_config_changes`): products, price keys, meters and limits (`create`, `update`, `archive`, `unarchive`, `delete`, `key_add`, `key_remove`, `key_rename`, `move`), the merchant, messages, PSP and custodian documents, each changed field before and after, and the merchant's controls (`controls`: writes, rebills, destructive arming; `controls.Set`).
- **Subscription history** (`GET /v1/admin/subscriptions/{id}/history`): a subscription's transitions, billing changes and payment attempts, and one entry per provider write for it (`provider_operation`), at its creation, as it stands now: its kind, status, executed time and last failure, with who asked.

## How it works

**Writing.** `history.Record` writes entries in the caller's transaction, so an entry commits and rolls back with the change it records; the catalog's commit (`catalogHistory`) and configuration writes (`RecordConfigWrite`) use it. Every entry names its actor and source. A credential never enters the history: its field reads `"changed"` (`history.Changed`).

A price change that moves its key adds `move: {price_id, archived}` to its fields payload. A movement with no other price change has a standalone `move` entry with `version`, `revision`, `price_id` and `archived`. `GET /v1/catalog/prices/{id}/history` reads both payloads.

**Reading.** `GET /v1/merchant/changes` (`history.List`) pages one merchant's configuration history newest first, by object and time (`billing.LogListParams`). `GET /v1/catalog/prices/{id}/history` reads a price key's moves (`billing.PriceKeyMovement`). `GET /v1/admin/subscriptions/{id}/history` merges a subscription's transitions, payment attempts, billing changes and provider writes; its `terms` changes are kept permanently, beyond the 761 days its coverage states. `openrails intents --merchant M --status all --format json` lists the provider writes with who asked, when each executed and the provider's answer.

## Interfaces

- HTTP: `GET /v1/merchant/changes`, `GET /v1/catalog/prices/{id}/history`, `GET /v1/admin/subscriptions/{id}/history`; Go types `billing.LogEntry`, `LogListParams`, `LogActor`, `LogSource`, `LogObjectType`, `LogAction`.
- HTTP: `GET /v1/merchant/changes` (`merchant:config:read`), `GET /v1/catalog/prices/{id}/history` (`merchant:catalog:read`), `GET /v1/admin/subscriptions/{id}/history` (`merchant:customer:read`).
- CLI: `openrails intents`.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: [payment providers](payment-providers.md#1-exactly-once-provider-calls) keep it; the intent's `in_flight` claim commits before the call.

Checks:
- OR-J43-S08: the claim outlives the process dying mid-call, and recovery records the write once; OR-J43-S11 and S13: the breaker's sent mark.

### 2. Agreement with providers
Does not apply: the history records; the systems that agree with providers decide.

### 3. Exact money
Does not apply: entries carry field values and evidence, not balances.

### 4. Access control and tenant isolation
Each read route has its permission; every query in `merchant_config_changes.sql` and `subscription_history.sql` names `merchant_id`, and an entry's actor is the route gate's invoker, never a value the request names.

Checks:
- OR-J43-S05: configuration history lists one merchant's entries, to merchant configuration readers only.
- OR-J43-S03: a change through the API is recorded with its actor, and a credential only as changed.

### 5. Contracts match the code
The read routes are catalog entries that generate their `Client` methods, OpenAPI and TypeScript types; `billing.LogEntry` and its enums are in `api/go.txt`, and payloads carry `history.Version`.

Checks:
- `go -C tools run ./contracts` shows no removed or changed line here.

### 6. Data lifecycle
`merchant_config_changes` is permanent and append-only (`immutable_merchant_config_changes`, `immutable_merchant_config_changes_truncate`): a merchant purge keeps it, the merchant archive moves it, and a restore adds the archive's entries to the destination's own, once per merchant. A subscription's provider writes follow `provider_intents`' retention (instruction-only writes 25 months after they last changed, the rest permanent) and move with the merchant archive. Neither is partitioned.

Checks:
- `internal/retention/tables.go` classes `merchant_config_changes` `Permanent`; `internal/merchantarchive/schema.go` carries it via `pg_catalog` discovery.

### 7. Work scales with activity
Entries are written by the change they record; nothing scans the history.

### 8. Abuse protection
Does not apply: the history has no entry point of its own; its read routes are staff routes.

### 9. Destructive-action safeguards
Configuration history is permanent.

Checks:
- `merchant_config_changes` refuses updates and deletes.

## Tests

- OR-J43-S01 to S07: catalog and configuration changes recorded with their transaction, document, actor and revision; outside writes recorded once across replicas; the list route.
- OR-J43-S08, S11, S13: a claim committed before its call outlives a crash, the breaker's sent mark, a parked or stale claim.
- OR-J43-S09: a subscription's history lists each provider write once, with its outcome.
- OR-J43-S10, S12: a price key's moves, and a price migration's source archive recorded once.
