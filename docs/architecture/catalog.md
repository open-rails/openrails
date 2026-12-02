# Catalog

What a merchant sells: products, fixed and metered prices, meters and usage limits, and how recurring subscribers move to other prices and products ([price migrations](#moving-subscribers-to-other-prices-and-products)). It changes by documents (`catalog.Application`) an operator applies and by edits from the console, the catalog routes and `Client` methods; starting OpenRails never applies one (`internal/engine/engine.go`). Guides: [catalog](../client.md#catalog), [billing export](../standalone.md#backup-and-restore).

## Concepts

- **Product**: a merchant-set `key` (unique in the merchant), display fields, entitlements, tier group and rank, ownership rule, credit grant. Products are edited in place. The product revision advances on changes to the product and its entitlement keys. Prices and limits have their own revisions.
- **Limit**: a meter, a ceiling and a window under a merchant-wide key. A definition names a product or a customer tier as its audience. Currency limits use the built-in `rated-spend` meter.
- **Merchant units**: a credit grant may count one of the merchant's own units and a metered price may charge usage in one. A fixed price in one is a one-off the customer's balance pays, never recurring, a trial, `customer_amount`, per seat, sold via a method, or the price of a credit product. A document names a fixed price in a unit by `currency` and `fixed.unit_amount` (the `amount` shorthand cannot read its scale); one the merchant does not declare is `currency_unsupported` (`checkCatalogUnits`).
- **Price**: an immutable financial version of a price key, id `product:key:vN` (`billing.PriceID`). The key is merchant-set and unique within its product; changing a price's terms writes the next version (`v2`, `v3`, …) and archives the current one, whose subscribers stay on it until a price migration moves them. `Price.Revision` is the key's concurrency counter, read from its rows: its versions plus their in-place edits (`prices.edits`: `archived`, `sell_via`, a delete or revive, a change to its PSP links). An edit names the revision it read and is refused (`409 revision_mismatch`) once the key has a newer version or an edit since; the check and the write share the merchant's catalog lock.
- A **fixed Price** holds the amount and terms of a checkout or renewal. A **metered Price** names a meter and holds the rules for charging its usage. OpenRails writes the accepted metered price ID, currency and terms into an immutable usage print. Archiving a metered version ends its use for new events. Previously accepted usage posts from its print.
- **Version and revision**: a *version* is a new immutable row (only prices have versions); a *revision* counts edits to something mutable (products, and price keys through their versions).
- **Provider price**: mirrors an NMI plan, Stripe price or CCBill FlexForm; read,
  never written. Its **binding** (`price_psp_bindings`) names the object.
- **PSP link**: a `price_psp_bindings` row states its PSP's `rail` (foreign key `(merchant_id, psp_id, rail)` to `psps`) and only that rail's ids: NMI `plan_id`; Stripe `price_ref`; CCBill `recurring_billing_option_id`, `flex_id` or both; Solana `plan_pda`, with its on-chain `plan_id`.
- **Catalog revision**: the merchant-wide revision advances when a transaction changes its catalog. It guards entitlement replacements spanning multiple products. Each independently editable object has its own revision.
- **Price migration** (`price_migrations`, id `pmig_`): moves a price's subscribers to another recurring price, possibly of another product; each subscriber's **move** is a `scheduled_changes` row.

## How it works

**One write path.** Every edit and application is a catalog command
(`catalogCommand`, `internal/service/catalog_admission.go`):

1. Plan under the catalog lock, writing nothing (`catalogReadLocked`,
   `readCatalogState`): list the existing objects it changes.
2. Admit them, if any, as one destructive command (`destructive.CatalogChange`).
3. Commit in one merchant transaction (`catalogMutation`): lock the revision
   (`LockCatalogRevision`), record the change's history (`recordCatalogHistory`), refuse a new recurring benefit overlap (`catalog_benefit_overlap`) and finish the admission.
4. If the catalog moved since planning, or a changed object was not admitted
   (`errCatalogSnapshotMoved`), release the admission as no-effect and plan
   again, up to three times, then answer `409 catalog_revision_conflict`.

**History.** The commit compares the catalog before and after (`readCatalogState`) and appends one `merchant_config_changes` entry per changed object ([history](history.md)) (`catalogHistory`, `internal/service/catalog_history.go`) through `history.Record`, in the same transaction, so an entry commits and rolls back with its change. A product, price key, meter or limit gets `create`, `update`, `archive`, `unarchive` or `delete` with each changed field before and after; a product's keys get `key_add`, `key_remove` and `key_rename` entries of their own (a rename is what `replaceEntitlements` reported); a price key records a move (`priceMove`) when it comes to name another of its versions, or none because the price, its product or both were archived or the price deleted; its object's entry adds `move: {price_id, archived}` to the fields payload, carrying the public id of the version it names or stopped naming. A move without another price change keeps its standalone `move` entry, and `ListPriceHistory` reads both. Every entry but a delete carries the object's revision after the change: a product's, which a price change never moves, or a price key's. The actor is the route gate's invoker (`staff:<id>`) or `system`; the source is `console` for a signed-in person, `api`, `catalog_apply` for a document (with its `application_id`) or `cli` for the operator's apply.

Every writer of the catalog tables calls `catalogrev` in its transaction: `catalogrev.Authored` advances `merchants.catalog_revision` once per transaction for the first row written (`openrails.catalog_revision_merchant_ids` remembers it), unless `openrails.catalog_batch_merchant_id` names the merchant (a document or a restore, which set it themselves; a document with `AdvanceCatalogRevision`). A write that changes nothing advances nothing; one that finds the merchant row held by another transaction is refused as a serialization failure (`40001`) to retry. A product, meter or limit write advances the object's `revision` when its content changed; a price version's revision and public id (`catalogrev.PriceIdentity`) are set by the writer, and each in-place change counts one of its `edits`. A product's moved tier group is refused while a live subscription of it has a plan change in flight, else its subscriptions take it (`catalogrev.TierGroupMoved`, through `subscriptionlog`). A PSP link is checked against its price (`checkBinding`): our prices link only published Solana plans, a provider's price its one provider's object.

**Prices are versions.** `writeCatalogPrice` archives the key's current row and creates or revives the row whose id derives from the terms (`RevivePrice`); the key's move is folded into its change's payload in `merchant_config_changes`, while a product's archive makes a standalone `move` entry; a price migration archives its sources with the catalog command, as an edit. `immutable_price_terms` lets only `archived`, `updated_at`, `deleted_at`, `sell_via` and `edits` change, so an invoice keeps its terms. Product keys are valid-time rows in `product_entitlements`; a change emits `product.entitlements_changed`. `DeleteProduct` soft-deletes only what nothing refers to (`ProductHoldsReferences`, `PricesHoldReferences`), else `409 product_in_use`.

**Applying a document.** Validate and hash the canonical input, including its preconditions. Under the catalog lock, return a completed receipt if its hash already applied. Otherwise compare each declaration's `expected_revision` against its current product, price key, meter or limit. Stale changes are listed in `Conflicts`. Equal declarations requiring no work preserve the current state. Prepare provider references only for admitted declarations outside the database transaction. Commit if the merchant catalog revision still matches the prepared snapshot, or prepare again. A document with a conflict or warning is retryable. The finding `life.catalog.conflicts` tracks conflicts until a complete apply resolves it.

Entitlement replacements compare one `expected_catalog_revision` for the entire set of affected products. Replacement runs before product declarations. An explicit entitlement declaration with the product's current revision controls the final entitlement list. The rest of the document preserves omitted objects.

**Provider prices.** NMI and Stripe terms come from `provider_catalog_objects`
via `providerobjects.Observer`, read by id when absent (`readProviderPriceTerms`,
`observedTerms`); CCBill declares its terms. The row is `provider_owned` with a
`provider_snapshot`, its id salted with the provider object (`providerPriceID`).
A provider that does not answer refuses a new provider price and leaves an
existing one on cached terms, with a warning. An NMI plan may declare its amount
and billing interval: while NMI does not answer, a new price takes them with a
warning and stays unconfirmed (`VerifyPrice` reads `unknown`) until NMI does;
when NMI answers, its own terms win and a declaration that differs is a warning. Stripe product and price events queue
`ProviderObjectObserveWorker`, which syncs the unmapped-price finding.

**Solana plans.** A recurring USD price of ours that sells on Solana gets an
on-chain plan (`publishSolanaPlan`) whose id derives from price, mint and
treasury (`solanaPlanID`); `verifySolanaCatalogReference` reads it back. Under a
`limited` or `readonly` merchant write posture only an existing plan is attached.

`internal/catalogrules` validates charge models and rates usage in integer micros ([usage billing](usage-billing.md)); `StripeCatalogService` (webhook endpoints) is [payment providers](payment-providers.md).

Tables: `products`, `product_entitlements`, `prices`, `price_psp_bindings`, `catalog_meters`, `catalog_limits`, `catalog_applications`; read-only here, `provider_catalog_objects`.

### Moving subscribers to other prices and products

A price migration (`PriceMigrationService`, `internal/modules/subscriptions/price_migration.go`) moves the subscribers of one price (`from_price_id`), or of every version of a price key, archived ones included, but the target (`product_key` and `price_key`, stored as `from_product_id` and `from_price_key`), to `to_price_id`. The target must be recurring and live (`400 invalid_param`, `422 price_change_target_archived`) and may belong to another product; a `from_price_id` in another currency is refused (`422 price_change_currency_mismatch`). Nothing is prorated, charged early or re-anchored: the first renewal on or after `effective_at` (now when omitted) bills the target.

**Preview and create.** The cohort is every `active`, `past_due` or `awaiting_method` subscription on a source price, counted (`CountMigrationCohort`) up to its highest id then (`LastMigrationCohortID`), and read a page of 100 at a time in (price, id) order (`ListMigrationCohortPage`), never whole. `PreviewPriceMigration` answers `matched` and `classify`s the first 1,000 (`classified`): the counts by rail and each one's disposition (by key, with no `to_price_id`, only the count). `CreatePriceMigration` (`Service.CreatePriceMigration`) admits one command for every subscriber counted and every source it archives (`Admit`). With `archive_source` (default true) it then archives each source through the catalog command, under that admission (`archiveUnder`): the catalog lock and the edit's ownership of `archived`, so a document still declaring the source is reported as a conflict instead of selling it again (OR-J19-S09); an archive that fails is a `warnings` entry on the created migration, never a refusal. Only then, the sources no longer selling, `Record` counts the cohort again and writes the `price_migrations` row and the first page in one transaction, so no one who bought in between is left behind. A page is read and classified before its transaction (`readPage`: the merchant's configuration, PSP pushability decided once per PSP, notice); in the transaction each subscriber, locked under a savepoint and checked again, gets its move (`ScheduleChange`), notice and push, or a terminal `blocked` row, once per migration however its price moves between sources (`ListMigrationMoves`). A full page queues the next as an `openrails.price_migration` job, which reaches it in one transaction with its own completion; after the last page, a cancel, or a page that failed its last attempt (`StopWalk`, finding `life.price_migration.stopped`), `subscriptions_skipped` becomes `matched` less the moves made and the admission's preparation ends: `preparing` is true until then. A migration gone with its merchant ends its job.

**Who moves.** A subscription is skipped, with no move, when it already has a scheduled change, is in another currency, or would pay more inside the notice window unacknowledged; or, while recording, when it left the source price or an accepted renewal owns its terms (`rebill_terms_committed`). It is blocked, by what bills it:

- OpenRails charges (engine): a calendar price on either side.
- Stripe Billing: a source or target with no Stripe price (`target_price_missing_rail_config`).
- An NMI schedule: another billing cycle (`nmi_interval_mismatch`), an amount finer than cents (`nmi_amount_not_cent_representable`), or no declared account reaching it (`rail_requires_user_action`).
- CCBill and Solana: always (`rail_requires_user_action`); only the customer's own redirect or signature changes them.

`fallback_policy` records the operator's wish for blocked subscriptions: `keep_grandfathered` (default) leaves them on the old price; `cancel_at_period_end` is recorded only, OpenRails cancels nothing.

**Notice.** `costRises` compares amount × the seats the renewal bills, over the cadence, exactly; a month counts at its least favourable length and a price without a cadence as a rise. A rise whose `effective_at` falls inside `reprice_notice_window_days` (default 30, `DefaultPriceIncreaseNoticeDays`; 0 disables it) is skipped unless `acknowledge_short_notice`, which the move keeps as `acknowledged_short_notice`. Every move queues the customer's price-change notice in its transaction: `subscription_reprice_scheduled`, or `subscription_plan_change_scheduled` naming `to_product_id` when the product changes, with old and new amounts and `effective_at`.

**Admission.** `admitMigration` admits one `destructive.CatalogChange` before any subscriber is read: a unit per subscriber counted (before the archive: one who buys in that instant is moved, uncounted) and per source it archives, within the destructive ceilings (a breach is a hold, `429 rate_limit_exceeded`), so a migration past them is refused whole, archive included (OR-J19-S15). Holds and ceilings are checked then, once: a hold opened later stops no page; only a cancel does. The same request from the same actor shares the command (`claim`, never waiting and never under the admissions lock): it answers the migration recorded under it, records it when none was, or, while another request holds the command, `409 price_migration_in_progress` (OR-J19-S19); concurrent identical requests that both claimed it find, the second to record, the first's migration under the command's row lock (OR-J19-S17), and `Record` refuses a command already ended. A replay archives what is still on sale under the same command. Once a source is archived, creation outlives its caller (`context.WithoutCancel`) and records the migration (OR-J19-S18); should recording still fail, the command stays `started` and the identical retry records it with no new unit. A creation interrupted before any archive recorded nothing: its admission ends `no_effect` and the retry is admitted afresh (OR-J19-S14). `archiveUnder` plans again when the catalog moved under its plan. The command stays open, its units reserved, until its last scheduled move resolves (`SettlePriceMigration`).

**Provider-run subscriptions.** A Stripe or NMI move carries a `price_migration_push` operation (`QueuePush`), due at once, or at the period end when `effective_at` lies beyond it, so no rebill flips early. `PushMove` plants a Stripe subscription schedule that switches at period end with the same seats (`ScheduleSubscriptionPriceChange`), or sets the NMI schedule's amount with `update_subscription`, keeping `plan_payments`, and reads it back (`PushPlanAmount`). A failed push retries on the backoff. One the provider can never take blocks the move with a stable reason and raises `life.price_migration.blocked`, one per migration and reason (OR-J19-S08): no provider reference, period end or Stripe price (`rail_push_failed`, `target_price_missing_rail_config`), an NMI schedule on a named plan (`nmi_named_plan`), stating no `plan_payments` (`nmi_plan_payments_unknown`) or gone (`nmi_schedule_missing`), or no declared account reaching it (`rail_requires_user_action`); a read of the merchant's configuration that fails is transient and retried, never a block (`CanPush`). One that no longer applies (subscription ended or moved, target gone or archived) skips it. CCBill and Solana are never pushed.

**Cancel and list.** `CancelPriceMigration` sets `canceled_at` and ends the walk in the same transaction, a page job still queued or not (each page holds the migration's row, `LockPriceMigration`; OR-J19-S16), and cancels each still-scheduled move under its subscription's lock, with its waiting push; resolved moves stay, archived sources stay archived, and it spends no unit. A move an accepted renewal owns refuses it (`409 rebill_terms_committed`) until that renewal resolves. A provider-run Stripe subscription whose schedule may be planted is listed in `rail_release_required`: release that schedule in Stripe, or the price still changes. A staff change back to an engine subscription's current price and seats takes that one out (`ReplaceScheduledChange`). `ListPriceMigrations` pages newest first, by `ids` or by `product_key` and `price_key`; `matched` and creation skips are stored, the other counts are read from the moves and `preparing` from the admission.

**Applying a move.** Each subscriber's move applies at its renewal, by what bills it:

- Engine: once due (`effective_at` reached, `IsDue`), `PrepareRenewalTerms` bills the target's amount, seats and cadence from the renewal's boundary, and `applyRenewalTerms` marks the move applied (`ApplyChange`) as the renewal commits.
- Stripe: Stripe switches the price at period end; converge adopts it (`AdoptProviderPrice`), and `ProviderMovedPrice` applies the move.
- NMI schedule: the push lands in the last period before `effective_at`, and the subscription moves at once (`applyNow`), since NMI bills the new amount from its next rebill.
- A move to another product grants that product's access from the next renewal; a Stripe move swaps it as it is adopted.
- While an accepted renewal owns the terms, a move can be neither scheduled nor canceled (`RefuseOwnedRebillTerms`, `rebill_terms_committed`), so that renewal bills what it admitted. Each resolution drops the move's waiting push and settles its migration if it was the last (`resolved`).

**Retiring prices and products.** Archiving stops sales and keeps subscribers; a migration moves them. A price or product a migration, a move or a PSP import's price pick refers to is never deleted (`PricesHoldReferences`, `ProductHoldsReferences`; OR-J38-S77): `DeleteProduct` answers `409 product_in_use` so archive it explicitly.

Tables: `price_migrations`; moves are `scheduled_changes` ([subscriptions](subscriptions.md)).

## Interfaces

- Go (`*Client`): the product, price (`CreateProviderPrice`, `ListPriceHistory`
  included), meter and limit methods and `ApplyCatalog`;
  `CatalogApplicationReceipt.String`, `catalog.ReadFile`, `billing.BuyerPrices`.
  Reads are cached per handle (`ReadCatalog`, `ReadMeters`).
- HTTP: `POST /v1/catalog/apply`, `GET /v1/catalog/document`, `/v1/catalog/products`, `/v1/catalog/prices`, `POST /v1/catalog/provider-prices`, `/v1/catalog/meters`, `/v1/catalog/limits`; reads need `merchant:catalog:read`, writes `merchant:catalog:manage` (or `root:` twins). No public route reads the catalog.
- Price migrations: `PreviewPriceMigration`, `CreatePriceMigration`, `ListPriceMigrations`, `GetPriceMigration`, `CancelPriceMigration` on `POST /v1/catalog/price-migrations/preview`, `POST /v1/catalog/price-migrations`, `GET /v1/catalog/price-migrations`, `GET /v1/catalog/price-migrations/{id}`, `POST /v1/catalog/price-migrations/{id}/cancel`, with the catalog permissions (preview is a read); events `subscription_reprice_scheduled`, `subscription_plan_change_scheduled` ([events](../client.md#events)); configuration `reprice_notice_window_days`.
- CLI: `openrails catalog apply FILE --merchant NAME`;
  `openrails billing export|import` preserves the catalog in the billing archive.

## Guarantees

### 1. Exactly-once provider calls

Catalog edits and documents write nothing to NMI, Stripe or CCBill. Their one provider write, a Solana plan, is published before the price row commits: in a document's preparation, or in `createPriceLinks` for one price, before any transaction or the catalog lock, `ProductData` too (`inlinePriceLinks`, OR-J37-S71); a price written under the lock without prepared links is refused. The address derives from price, mint and treasury, so a publish whose commit failed is reattached, not repeated.

A price migration writes to Stripe and NMI only through its `price_migration_push` operations, each a `provider_intents` row committed with its move and keyed by it. Both Stripe writes carry the move's key, so a retry after a lost answer replays them; the NMI amount push is idempotent and read back.

Checks:
- `internal/service/catalog_*.go` and `providerobjects` only read NMI and Stripe
  (`ObserveByID` with `providerobjects.ViaRead`).
- `PublishPlan`'s re-publish guard returns a matching plan and refuses others.
- Under a limited or readonly write posture, `publishSolanaPlan` only reads the chain (`errRemoteWritesDisabled`).
- `QueuePush` enqueues in the move's transaction with key `price_migration_push:` and the move's id.
- OR-J19-S02: a failed NMI push retries without a second migration or push; OR-J19-S07: a lost Stripe schedule create replays its key.

### 2. Agreement with providers

A provider price keeps the terms observed in `provider_catalog_objects`, where pulls, webhooks and by-id reads keep the latest observation. New terms become a new version only at the next apply. A lost Stripe event is caught by the next event or a pull ([imports](imports.md)); `GET /v1/catalog/prices/{id}/verification` (`VerifyPrice`) re-reads the provider (`VerifyPublicPriceSync`).

A migration's NMI move applies only after the schedule reads back the target amount (`PushPlanAmount`); a Stripe move waits for Stripe to bill the target.

Checks:
- `observedTerms` keeps a deleted object's last terms and refuses one with no
  fixed amount.
- OR-J38-S05 and OR-J15-S08 cover the Stripe observation path.
- OR-J19-S07: after the push, the Stripe move stays scheduled until Stripe switches.

### 3. Exact money

`parseAmount` reads `9.99 USD` into the registry's integer scale, refusing extra
decimals and int64 overflow; `currency.ForPrice` refuses a stablecoin price. NMI
and Stripe decimals convert through `moneyutil.DecimalToRailMinor` and
`RailMinorToNative`; a Solana plan amount uses the mint's on-chain decimals, and
`PublishPlan` refuses any other scale. No catalog path converts FX.

A migration never changes a subscriber's currency, pushes an NMI amount only when it is whole cents (`NativeToRailMinorExact`), and compares costs for the notice in `big.Int` (`costRises`).

Checks:
- OR-J05-S01 and OR-J05-S02 pin exact amounts and refuse bad ones.
- `immutable_price_terms` refuses an update to `amount` or `currency`.
- OR-J19-S02 pins the pushed NMI amount `"20.00"`; OR-J19-S06 the notice per unit of time and seats.

### 4. Access control and tenant isolation

Catalog routes are `Group: CatalogAdmin, Auth: AuthMerchant`; their level maps
to the read or manage pair (`internal/http/routes/permissions.go`). The service
takes the merchant from the context (`merchant.Require`) and writes in
`MerchantTx`; tables key on `(merchant_id, …)`. The CLI requires `--merchant`.

The migration routes are catalog routes too, declared in `internal/http/routes/subscriptions.go`; `PriceMigrationService` takes the merchant the same way.

Checks:
- OR-J01-S05 and OR-J01-S07 send catalog calls across merchants.
- OR-J04-S02 keeps cached catalog reads bound to their merchant.
- Every query in `products.sql` and `prices.sql` names `merchant_id`.
- Every query in `price_migrations.sql`, and the cohort queries, names `merchant_id`; OR-J01-S02 sends each migration route without a credential.

### 5. Contracts match the code

The `catalog` package, `billing` catalog types and `Client` methods are in
`api/go.txt`, the routes in `api/openapi.json`, the tables in `api/schema.txt`;
documents carry `schema_version` (`catalog.ApplicationSchemaVersion`). The
in-process `Client` reaches the same handlers (`internal/http/inprocess`), and
`ApplyOperatorCatalog` normalizes its document through the JSON wire form.

Checks:
- `go run ./scripts/contracts` passes with no catalog line removed.
- A replay answers `replayed: true` with the first `application_id` (OR-J05-S03).
- Each migration route has one generated `Client` method (`client_gen.go`).

### 6. Data lifecycle

`products`, `product_entitlements`, `prices`, `catalog_applications` and `price_migrations` are permanent, the rest state; none is partitioned. Products and prices soft-delete.

`merchant_config_changes`, the history of every catalog and configuration change, is permanent and append-only (`immutable_merchant_config_changes`): no update or delete, a merchant purge keeps it, and the merchant archive moves it. A restore does not require it empty (`merchantarchive.freshTables`): a destination records its own configuration's history as soon as that configuration loads, and a restore adds the archive's entries to it, once per merchant (the restore receipt makes a replay a no-op).

Checks:
- `internal/retention/tables.go` lists every catalog table (`TestTablesMatchSchema`).
- `no_product_delete`, `immutable_price_terms` and
  `immutable_catalog_application_receipt` triggers exist.

### 7. Work scales with activity

No catalog job is periodic (`internal/river/periodic.go`); the background work is a `ProviderObjectObserveWorker` job per Stripe product or price an event names, unique per object and debounced, so a burst is one read, and a `price_migration_push` operation per Stripe or NMI move, woken at its `next_attempt_at`; engine moves ride the renewal; an `openrails.price_migration` job per further page of 100 subscribers. But each command reads the merchant's whole catalog up to four times under the merchant's lock.

Checks:
- `EnqueueProviderObjectObserve` is called only from
  `internal/modules/webhooks/stripe_catalog.go`.
- `catalogLocked` reads `readCatalogState` before, after, and again for
  `recordCatalogEdit`.
- `reach` queues the push at the period end when `effective_at` lies beyond it (`deferredPushRequired`).
- A migration reads its cohort a page of `migrationBatch` at a time, and a preview classifies at most `previewLimit`.

### 8. Abuse protection

Catalog routes are staff routes, outside the customer limits ([limits](../standalone.md#abuse-limits)). Bodies are capped at 1 MiB (`middleware.DefaultMaxBodyBytes`), documents at 2000 items.

Checks:
- `Application.Validate` and `GuardJSON` enforce the document bounds.

### 9. Destructive-action safeguards

Changing, archiving or removing an existing product, price, meter or limit
spends a unit per object (`substantiveCatalogTargets`); creating one, or editing
a display name or description, spends none. A CLI file spends the merchant's
autonomous budget (`AdmitAutonomous`, `operator_catalog`). A held command never
starts; a document is admitted after preparation, so a refused one can leave an
unlinked Solana plan, never a catalog change. Deletes are soft and refused for
anything referenced. The change log records the actor.

A migration is one `destructive.CatalogChange` whose units are its counted subscribers and the sources it archives, admitted before any is read and reserved until its last scheduled move resolves; its archives are catalog edits under it, spending no unit of their own (`catalogAdmission.outer`); canceling spends nothing, and `cancel_at_period_end` cancels nothing.

Checks:
- `catalogLocked` fails a changed object with no admission.
- `ApplyOperatorCatalog` passes an origin, so `catalogCommandOnce` calls
  `AdmitAutonomous`.
- `pruneCatalogObjects` deletes only through `deleteProduct` and
  `deletePriceKey`, which check references first.
- `admitMigration` admits a unit per counted subscriber and archived source; `SettlePriceMigration` finishes the command only when preparation ended and no move is `scheduled` (OR-J19-S05).

## Tests

Journeys:
- OR-J05-S01 to OR-J05-S05 (`TestPublicCatalog`): exact amounts, refused terms,
  replay with ownership and revision conflicts, archive keeps history, accepted
  terms survive edits.
- OR-J08-S01, OR-J08-S03: carts price from the catalog, refuse an archived price.
- OR-J38-S01, S02, S04, S05, S33, S34, S42: provider-price mapping, retired
  Stripe prices, read-only pulls, Map needing catalog manage, NMI currencies.
- OR-J15-S08, OR-J15-S12, OR-J29-S05, OR-J01-S05, OR-J01-S07, OR-J04-S02.
- OR-J19-S01 to OR-J19-S08 (`TestPriceMigrationContracts`): only eligible subscribers move, at the paid boundary; a failed NMI push retries; cancel leaves applied and ineligible ones; an admitted renewal keeps its terms; a move that no longer applies is skipped and settles; notice follows cost per unit of time and a one-time target is refused; a Stripe push keeps seats and replays a lost create; a push NMI can never take blocks with a finding.
- OR-J19-S09 to OR-J19-S14 (`TestPriceMigrationScale`): the source archive is an edit a document does not undo; 101 CCBill subscribers are admitted before any is read, blocked a page at a time, `cancel_at_period_end` cancels none, and a cohort past the ceiling is refused whole; a Solana subscriber is blocked and nothing is sent; by-key and cross-product moves send their notices and apply at renewal; canceling a pushed Stripe move lists it in `rail_release_required`; an interrupted creation records nothing and its retry moves everyone once. OR-J19-S15 to S19: staff one unit short of the archive is refused whole and at exactly the limit succeeds as one command; a cancel ends a walk whose next page never ran; concurrent identical creates answer one migration; a create whose caller leaves after its archive is recorded under one command; an identical create while the first records is refused at once and stalls no admission.
- OR-J14-S07: a calendar subscription previews as blocked. OR-J01-S02 covers the migration routes.
- OR-J43-S01, S02, S05, S06, S07 (`TestConfigurationHistory`): an edit and its entry commit and roll back together; a document records each changed object once; the list filters by object and time; a product's revision moves with its keys, not its prices, and its entries carry it; a stale `expected_revision` is refused.

Other tests: `TestBillingIntervalUnits`; metered pricing in
`internal/modules/money/rating_test.go`, OR-J24-S09, OR-J24-S10; Solana plans
are published only as setup (`CreatePrice` in `TestSolanaPlanChanges`).

Gaps:
- No scenario shows a catalog edit spending a unit or held by an incident.
- No scenario crashes between a Solana plan publish and the commit, or asserts
  the re-publish guard or the `limited`/`readonly` attach.
