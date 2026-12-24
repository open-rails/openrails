# Catalog

What a merchant sells: products, fixed and metered prices, meters and allowances, and how recurring subscribers move to other prices and products ([price migrations](#moving-subscribers-to-other-prices-and-products)). It changes by documents (`catalog.Application`) an operator applies and by edits from the console, the catalog routes and `Client` methods; starting OpenRails never applies one (`internal/engine/engine.go`). Guides: [catalog](../client.md#catalog), [billing export](../standalone.md#backup-and-restore).

## Concepts

- **Product**: a merchant-set `key` (unique in the merchant), display fields, entitlements, tier group and rank, ownership rule, credit grant. Products are edited in place. The product revision advances on changes to the product and its entitlement keys. Prices and allowances have their own revisions.
- **Allowance**: under a merchant-wide key, what spends it (a meter's count, the built-in `rated-spend` meter in a real currency, or credit in a currency or a declared unit), the `amount` every customer gets per `usage_period`, written in major units, and `levels` that raise it by held key ([entitlements and allowances](entitlements.md)). No entitlement list or product grants one.
- **Grants**: keys granted without a product to every customer (`default_entitlements`), in `catalog_grants`: a `grant` catalog object keyed by the merchant.
- **Merchant units**: a credit grant may count a registry currency or one of the merchant's own units, and a metered price may charge usage in one. A fixed price in one is a one-off the customer's balance pays, never recurring, `customer_amount`, per seat, sold via a method, or the price of a credit product. A document writes a unit's amounts as it writes money's (`amount: 50 GOLD`), to `catalog.UnitScale` places; OpenRails rescales them to the unit's declared scale as it applies a document, refusing more places than the unit counts, and back as it writes one (`documentUnits`). A unit the merchant does not declare is `currency_unsupported` (`checkCatalogUnits`).
- **Price**: an immutable financial version of a price key, id `product:key:vN` (`billing.PriceID`). The key is merchant-set and unique within its product; changing a price's terms writes the next version (`v2`, `v3`, …) and archives the current one, whose subscribers stay on it until a price migration moves them. `Price.Revision` is the key's concurrency counter, read from its rows: its versions plus their in-place edits (`prices.edits`: `archived`, `sell_via`, a delete or revive, a change to its PSP links). An edit names the revision it read and is refused (`409 revision_mismatch`) once the key has a newer version or an edit since; the check and the write share the merchant's catalog lock.
- A **fixed Price** holds the amount and terms of a checkout or renewal. A **metered Price** names a meter and holds the rules for charging its usage: on a product in a tier group (a plan), its holders' usage; on a product outside any, as the meter's default, every other customer's ([usage billing](usage-billing.md)). OpenRails writes the accepted metered price ID, currency and terms into an immutable usage print. Archiving a metered version ends its use for new events. Previously accepted usage posts from its print.
- **Version and revision**: a *version* is a new immutable row (only prices have versions); a *revision* counts edits to something mutable (products, and price keys through their versions).
- **Provider price**: mirrors an NMI plan, Stripe price or CCBill FlexForm; read,
  never written. Its **binding** (`price_psp_bindings`) names the object.
- **PSP link**: a `price_psp_bindings` row states its PSP's `rail` (foreign key `(merchant_id, psp_id, rail)` to `psps`) and only that rail's ids: NMI `plan_id`; Stripe `price_ref`; CCBill `recurring_billing_option_id`, `flex_id` or both; Solana `plan_pda`, with its on-chain `plan_id`.
- **Catalog revision**: the merchant-wide revision advances when a transaction changes its catalog; an application compares it to know its prepared snapshot still holds. Each independently editable object has its own revision.
- **Price migration** (`price_migrations`, id `pmig_`): a rule moving a price's subscribers to another recurring price, possibly of another product, each at its renewal; a subscriber's **move** is computed from it, never stored.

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

**History.** The commit compares the catalog before and after (`readCatalogState`) and appends one `merchant_config_changes` entry per changed object ([history](history.md)) (`catalogHistory`, `internal/service/catalog_history.go`) through `history.Record`, in the same transaction, so an entry commits and rolls back with its change. A product, price key, meter or allowance gets `create`, `update`, `archive`, `unarchive` or `delete` with each changed field before and after; a product's keys get `key_add`, `key_remove` and `key_rename` entries of their own (a rename is what `replaceEntitlements` reported); a price key records a move (`priceMove`) when it comes to name another of its versions, or none because the price, its product or both were archived or the price deleted; its object's entry adds `move: {price_id, archived}` to the fields payload, carrying the public id of the version it names or stopped naming. A move without another price change keeps its standalone `move` entry, and `GET /v1/prices/{id}/history` reads both. Every entry but a delete carries the object's revision after the change: a product's, which a price change never moves, or a price key's. The actor is the route gate's invoker (`staff:<id>`) or `system`; the source is `console` for a signed-in person, `api`, `catalog_apply` for a document (with its `application_id`) or `cli` for the operator's apply.

Every writer of the catalog tables calls `internal/modules/catalog` in its transaction: `catalog.Authored` advances `merchants.catalog_revision` once per transaction for the first row written (`openrails.catalog_revision_merchant_ids` remembers it), unless `openrails.catalog_batch_merchant_id` names the merchant (a document or a restore, which set it themselves; a document with `AdvanceCatalogRevision`). A write that changes nothing advances nothing; one that finds the merchant row held by another transaction is refused as a serialization failure (`40001`) to retry. A product, meter or allowance write advances the object's `revision` when its content changed; a price version's revision and public id (`catalog.PriceIdentity`) are set by the writer, and each in-place change counts one of its `edits`. A product's moved tier group is refused while a live subscription of it has a plan change in flight, else its subscriptions take it (`catalog.TierGroupMoved`, through `subscriptionlog`). A PSP link is checked against its price (`checkBinding`): our prices link only published Solana plans, a provider's price its one provider's object.

**Prices are versions.** `writeCatalogPrice` archives the key's current row and creates or revives the row whose id derives from the terms (`RevivePrice`); the key's move is folded into its change's payload in `merchant_config_changes`, while a product's archive makes a standalone `move` entry; a price migration archives its sources with the catalog command, as an edit. `immutable_price_terms` lets only `archived`, `updated_at`, `deleted_at`, `sell_via` and `edits` change, so an invoice keeps its terms. A product's keys are a list on its row (`products.entitlements`) with no history of their own; a change emits `product.entitlements_changed`. `DELETE /v1/products/{id}` soft-deletes only what nothing refers to (`ProductHoldsReferences`, `PricesHoldReferences`), else `409 product_in_use`.

**One writer.** A merchant's `catalog_source` (`billing.merchants`, a control) names its catalog's writer. `LockCatalogRevision` reads it under the catalog lock, and every catalog command refuses the other writer while planning and again at commit (`refuseOtherWriter`): from a `file`, the catalog routes are refused with `catalog_managed_by_file`; from the `dashboard`, applying a document with `catalog_managed_by_dashboard`. A switch (`controls.Set`) updates the same row, so no write straddles it.

**Applying a document.** Validate the input: every declaration is whole (a product names its display name, a fixed price its amount, an allowance its amount), and every amount is written in major units with its currency (`catalog.ParseAmount`: exact, at most the currency's scale, a merchant's unit's `catalog.UnitScale`), the currency its price's or credit grant's, the integer form refused with the written amount it means; an allowance's amount is a plain decimal of its meter's units or names its currency. Durations (`billing_interval`, `access_duration`, `usage_period.interval`) accept both words (`30 days`, `1 month`) and strict ISO 8601 durations (`P30D`, `P1M`, `PT1H`, `PT15M`). Metered prices also accept flattened fields (`meter`, `filter`, `pricing`, `model`, `per_unit`, `tiered`, `package`) alongside the canonical `metered` block, and `provider_prices` also accept per-rail reference blocks (`nmi`, `stripe`, `ccbill`) alongside top-level reference fields; both normalize identically to the canonical declaration. The parsed document holds exact major-unit `catalog.Decimal` values; `GET /v1/catalog/document` writes them back with their currency the same way, and the service boundary converts to `int64` native units for storage. Its canonical hash is the `application_id` its receipt and history entries carry. Under the catalog lock, plan (`planCatalogApplication`) each declaration that differs from its live object, field by field over every field (`documentProductFields` and its siblings), and, from the catalog's own state, each live product and price key the document does not declare, which the commit archives (`archiveUndeclared`) before it writes the declarations, prices declared archived first, so a price taking a product's one live price on a meter or a key's one active slot finds it free; a grant it leaves out is emptied. Meters and allowances have no archived state and stay; archiving a metered price stops rating usage on its meter. No step reads the catalog back through the document parser, so a catalog grown past a document's caps, archived objects included, still applies a file within them. `GET /v1/catalog/document` (`catalogDocument`) writes the live catalog only, decoded without a submitted document's caps, so it reads a catalog of any size; one apply would refuse as one file (`CatalogDocumentRefusal`: past the caps, or declaring a metered price without the event store) carries the reason in `OpenRails-Catalog-Not-Applicable`. Without the event store it keeps meters and allowances and leaves out metered prices, which apply then leaves as they are. Prepare provider references only for planned declarations, outside the database transaction. Commit if the merchant catalog revision still matches the prepared snapshot, or prepare again. Each object writes in a savepoint (`applyCatalogObject`): a refusal, or a new recurring benefit overlap, rolls back that object alone and lists it in `Failed`; preparation fails a price no method can sell, a provider price whose provider does not answer and a Solana-only price with no plan. A receipt with failures answers `catalog_apply_failed` carrying it. Two checks still refuse the whole apply: a meter and its active metered price left in conflict (`409 meter_price_conflict`), since rolling either back alone would leave the price unfit for its meter, and a new metered price overlap in the catalog it leaves (`409 metered_price_overlap`: two prices a customer could hold on one meter, from two products outside any tier group, plans of two tier groups or two plans at one rank), checked once over that final state before commit, so renaming a tier group or shifting its ranks passes (OR-J05-S36); a single edit is checked alone. Applying the document again changes nothing. Over HTTP, a retry under the first request's `Idempotency-Key` answers its receipt (`idempotency_keys`).

Entitlement replacements run before product declarations, as one object; a product declaring the replaced keys is then unchanged. A document in which a product still grants a key it replaces is refused (`validateReplacements`): each apply would move the key and grant it back.

**Provider prices.** NMI and Stripe terms are read from the provider by id when a provider price is created or applied (`readProviderPriceTerms`, `observedTerms`, through `providercatalog.Reader`); CCBill declares its recurring terms. A price has no first phase: a billing option's first charge that differs is no term, and CCBill's signups and rebills name a price by their recurring terms (`CCBillTerms`). OpenRails keeps no copy of a provider's catalog. The row is `provider_owned` with a `provider_snapshot`, its id salted with the provider object (`providerPriceID`). A provider that does not answer refuses a new provider price and leaves an existing one on cached terms, with a warning. An NMI plan may declare its amount and billing interval: while NMI does not answer, a new price takes them with a warning and stays unconfirmed (`GET /v1/prices/{id}/verification` reads `unknown`) until NMI does; when NMI answers, its own terms win and a declaration that differs is a warning. A plan or price gone at its provider keeps the provider price's current terms, else takes those its subscriptions state (a staged import record, or an open record of its unmapped cause), else declared ones. `price_psp_bindings.provider_retired_at` is whether the provider still sells the bound plan or price, set by the newest read that saw it (`provider_seen_at`): mapping, `GET /v1/prices/{id}/verification`, an import's pull (each bound ref by id) and Stripe product and price events (`ProviderObjectObserveWorker`, which also raises an unmapped price made since the PSP's last roster read and clears its record once retired). NMI answers `E_NOT_FOUND` for a plan another account's key never held, so only a pull whose roster is plausible takes it as gone. `GET /v1/provider-catalog` reads a PSP's prices from the provider on each call.

**Solana plans.** Recurring USD prices of ours that sell on Solana do not publish on-chain plans during catalog writes. Instead, on-chain Plan PDAs are lazily resolved, minted, and cached in `billing.solana_plans` at subscribe or tier-change time keyed by `(merchant_id, psp_id, mint, amount_base_units, period_hours, treasury, slot)` (`PlanService.ResolvePlan`), so tax-exclusive recurring totals match buyer jurisdictions exactly and catalog edits require no live Solana RPC.

`internal/catalogrules` validates charge models and rates usage in integer micros ([usage billing](usage-billing.md)); `StripeCatalogService` (webhook endpoints) is [payment providers](payment-providers.md).

Tables: `products` (its entitlement keys in `products.entitlements`), `prices`, `price_psp_bindings`, `catalog_meters`, `catalog_allowances`, `catalog_grants`.

### Moving subscribers to other prices and products

A price migration (`PriceMigrationService`, `internal/modules/subscriptions/price_migration.go`) is one rule, a `price_migrations` row: the subscribers of one price (`from_price_id`), or of every version of a price key but the target that existed when it was made (`product_key` and `price_key`, stored as `from_product_id` and `from_price_key`), move to `to_price_id`. The target must be recurring (`400 invalid_param`) and both it and its product must be live (`422 price_change_target_archived`). It may belong to another product, and a `from_price_id` in another currency is refused (`422 price_change_currency_mismatch`). Its cohort includes eligible `active` and `past_due` subscriptions on a source created by the rule's `created_at`: a later buyer bought knowingly and was told nothing. Nothing is prorated, charged early or re-anchored: a subscription moves at its first renewal on or after `effective_at` (now when omitted) and `notice_ends_at`, once its notice is recorded. No move is stored: each is computed from the rule when read, priced or pushed.

**Create.** `Catalog.Migrate` (`Service.CreatePriceMigration`) records the rule under its sources' product row lock (`LockMigrationProduct`), with the `openrails.price_migration_notices` job that tells its subscribers in the same transaction. The same request again answers the live migration it recorded; one whose sources a live migration already moves is refused (`409 price_migration_in_progress`): cancel that one first. A price is therefore the source of at most one live rule, which renewals find by the subscription's price through `price_migrations`' source indexes. Creation admits nothing to the destructive breaker. Outliving its caller, it then archives the sources as ordinary catalog edits when `archive_source` (default true), and an archive the catalog refuses, such as a file merchant's, is a `warnings` entry the file then archives (OR-J19-S09, S20). The notice worker then queues provider pushes that are due.

**Notice.** When a source's renewal would bill more per unit of time than the target (`priceRises`: amount × seats over the cadence, exactly, a month at its least favourable length; per-seat on both sides the same seats, else a per-seat side's minimum), or the credit the target's product grants it now is less than a subscriber the move takes accepted (`models.CreditCut`: none where there was some, another currency, a smaller amount or a shorter `expires_after_days`, against each one's latest invoice line, read under the product lock), and `acknowledge_short_notice` is not set, `notice_ends_at` is creation plus `reprice_notice_window_days` (default 30, `DefaultPriceIncreaseNoticeDays`; 0 disables it): a subscription whose renewal falls inside the window moves at a later one, never skipped (OR-J19-S06, OR-J22-S309). While a live migration still has an engine subscriber to move, a product edit that would cut its target's credit is refused under the same lock (`409 resource_conflict`, `RefuseMigrationCreditCut`): cancel the migration, edit, and migrate again. The notice job (`Notify`) tells each cohort subscriber but CCBill's and Solana's: `subscription_reprice_scheduled`, or `subscription_plan_change_scheduled` naming `to_product_id` when the product changes, with old and new amounts and the move's instant, a page of 100 per transaction, once per migration and subscription, so a retried or continued job sends only what is missing (OR-J19-S25). The notice fact and its per-subscription record in `price_migration_notices` commit together. The event log prunes the fact after 90 days, so the record stays available for a later renewal (OR-J19-S34). A renewal without a recorded notice keeps its accepted price. If the cohort scan missed a subscriber who becomes eligible later, the renewal or provider push scan queues their notice. Acknowledging short notice waives the waiting window and still requires the notice record.

**Who moves.** `moveOf` decides from the prices and the subscription, reading nothing: CCBill and Solana are blocked (`rail_requires_user_action`), as are a source in another currency, a target price or product archived since (OR-J19-S05, OR-J19-S31), a Stripe subscription without both prices on that subscription’s Stripe account (`target_price_missing_rail_config`), an NMI schedule with another billing cycle (`nmi_interval_mismatch`) or a target finer than cents (`nmi_amount_not_cent_representable`), and any subscription whose push its provider refused. A pending change of the subscription's own (`billing.subscriptions.pending_price_id`) comes first: the move waits until none is pending, and never refuses one.

**Applying a move.** Each subscriber moves at a renewal, by what bills it:

- Engine: `PrepareRenewalTerms`, under the subscription lock, bills the target from the first renewal whose boundary is at or after the move's instant and names the migration in the terms (`price_migration_id`); settlement applies accepted terms even if the migration was canceled since (OR-J19-S01, OR-J19-S04).
- Stripe and NMI: in the subscription's last period before the move (its period ends at or after the instant) a `price_migration_push` operation, keyed `price_migration_push:<migration>:<subscription>`, is queued by the notice worker or the billing pass's `openrails.price_migration_pushes` scan after the notice commits (`ListMigrationPushesDue`, over `subscriptions_price_id_period_end_idx`). `PushMove` checks again, then plants a Stripe subscription schedule that switches at period end with the same seats (`ScheduleSubscriptionPriceChange`), which converge adopts (`AdoptProviderPrice`), or sets the NMI schedule's amount with `update_subscription`, keeping `plan_payments`, reads it back (`PushPriceMigration`) and moves the subscription at once (OR-J19-S24). An NMI schedule has one writer at a time, decided under the subscription's lock: a push waits (parked) while a tier change, an accepted renewal or an earlier push of the subscription is live, and while a push is claimed or unread a tier change or renewal is refused admission (`SubscriptionSchedulePushInFlight`); an NMI upgrade reads the schedule before charging its proration and charges nothing for one it could not move (OR-J18-S201). A failed push retries on the backoff (OR-J19-S02). One the provider can never take is terminal and raises a `config.invalid` item, one per migration and reason: an NMI schedule on a named plan (`nmi_named_plan`), stating no `plan_payments` (`nmi_plan_payments_unknown`) or gone (`nmi_schedule_missing`), or no declared account reaching it (`rail_requires_user_action`) (OR-J19-S08).
- A move to another product grants that product's access from the next renewal; a Stripe move swaps it as it is adopted.
- An applied move is the subscription's price change in `subscription_changes` (kind `price`, `price_migration_id`), written by `subscriptionlog` and shown in its history (OR-J19-S12).

**Outcomes.** Every subscriber a migration targets ends with its outcome in its history (`GET /v1/subscriptions/{id}/history`, OR-J19-S26). An applied move is its price change. A push is its `price_migration_push` operation, with its status and reason. A move that cannot be made is one `subscription_changes` row of kind `price_migration_blocked` naming the migration, the price it stays on (`from_price_id`) and why (`decision`, a `moveOf` or push reason), once per migration and subscription (`subscription_changes_price_migration_blocked_key`). It is recorded when its outcome is known: a CCBill or Solana subscriber with the rule (`RecordRailBlockedMigrationMoves`, in its transaction), a push its provider refuses or `moveOf` blocks (`block`), and an engine renewal at or after the move's instant that keeps its price because the move is blocked, with no change of its own pending (`blockedRenewalMove`, as the renewal applies). A subscriber that leaves its source first (its own change, or its end) has no move; its history says why. Counts stay computed: `applied` counts price changes only.

**Cancel and read.** `POST /v1/price-migrations/{id}/cancel` sets `canceled_at`: moves not yet applied or pushed never happen, and waiting pushes find it canceled (OR-J19-S03). An accepted renewal at the target stands; an NMI push already moved its subscription. A push records that it is sending (`push_sent_at`, and on Stripe `schedule_tagged`) under a share lock on its live migration (`LockLivePriceMigration`), so a cancel either waits for that record and sees it, or the push finds the migration canceled and sends nothing. A Stripe push tags the schedule it plants with its move's key (`metadata[openrails_price_migration]`); for each pushed Stripe subscription still on a source price whose push tagged it, the cancel's transaction queues a `price_migration_release` operation (keyed `price_migration_release:<migration>:<subscription>`), which releases that schedule only if it still carries the key (`POST /v1/subscription_schedules/{id}/release`, OR-J19-S13). Any other pushed Stripe subscription is listed in `rail_release_required`: release its schedule in Stripe, or the price still changes. `canceled` answers the moves the call stopped. Counts are computed on read (`view`, OR-J19-S22): the cohort still on a source, grouped by source, rail, collection policy, rail reference and push (`CountMigrationCohort`) and classified by `moveOf`, gives `scheduled`, `pushed` (a planted Stripe schedule) and `blocked`, or `canceled` once the migration is; `applied` counts its price changes; `matched` is their sum. `Catalog.PreviewMigration` classifies every current subscriber the same way (`CountPriceCohort`; by key with no `to_price_id`, only the count). A subscription's `scheduled_change` is its own change, else its move (`source` `migration`). `GET /v1/price-migrations` pages newest first, by `ids` or by `product_key` and `price_key`.

**Retiring prices and products.** Archiving stops sales and keeps subscribers; a migration moves them. A price or product a migration, a scheduled change or a PSP import's price pick refers to is never deleted (`PricesHoldReferences`, `ProductHoldsReferences`; OR-J38-S77): `DELETE /v1/products/{id}` answers `409 product_in_use` so archive it explicitly.

Tables: `price_migrations`; applied and blocked moves in `subscription_changes`, pushes in `provider_intents` ([subscriptions](subscriptions.md)).

## Interfaces

- Go: `Catalog.Apply`, `Catalog.ListProducts`, `Catalog.ListPrices`, `Catalog.PreviewMigration`, `Catalog.Migrate`; `CatalogApplicationReceipt.String`, `catalog.ReadFile`, `billing.BuyerPrices`. Reads are cached per handle (`ReadCatalog`).
- HTTP: `POST /v1/catalog/apply`, `GET /v1/catalog/document`, `/v1/products`, `/v1/prices`, `POST /v1/provider-prices`, `/v1/meters`, `/v1/allowances`; reads need `merchant:catalog:read`, writes `merchant:catalog:manage` (or `root:` twins). No public route reads the catalog.
- Price migrations: `Catalog.PreviewMigration` and `Catalog.Migrate` in Go; `POST /v1/price-migrations/preview`, `POST /v1/price-migrations`, `GET /v1/price-migrations`, `GET /v1/price-migrations/{id}`, `POST /v1/price-migrations/{id}/cancel`, with the catalog permissions (preview is a read); events `subscription_reprice_scheduled`, `subscription_plan_change_scheduled` ([events](../client.md#events)); configuration `reprice_notice_window_days`.
- CLI: `openrails catalog apply FILE --merchant NAME`;
  `openrails billing export|import` preserves the catalog in the billing archive.

## Guarantees

### 1. Exactly-once provider calls

Catalog edits and documents write nothing to NMI, Stripe, CCBill, or Solana. On-chain Solana Plan PDAs are lazily minted and cached at subscribe or tier-change time keyed by `(merchant_id, psp_id, mint, amount_base_units, period_hours, treasury, slot)` (`PlanService.ResolvePlan`), so identical recurring totals reuse one on-chain Plan PDA across subscribers and a single wallet holding multiple subscriptions at identical terms allocates the next slot.

A price migration writes to Stripe and NMI only through its `price_migration_push` and `price_migration_release` operations, one `provider_intents` row per migration and subscriber. Stripe push and release writes carry deterministic idempotency keys, so a retry after a lost answer replays them and `Verify` reads back `GetScheduleState`; the tagged phases write has its own key (`:tagged-phases`), since Stripe may hold `:phases` for an untagged one. The NMI amount push is idempotent and read back.

Checks:
- `internal/service/catalog_*.go` and `providercatalog` only read NMI and Stripe (`providercatalog.Reader`: a read-only NMI client, a write-blocked Stripe client).
- `PublishPlan`'s re-publish guard returns a matching plan and refuses others; `PlanService.ResolvePlan` reuses cached `billing.solana_plans` PDAs across subscribers with the same recurring total and allocates the next slot when a subscriber wallet already holds a subscription on a slot.
- `QueuePush` enqueues with key `price_migration_push:<migration>:<subscription>`; `QueueRelease` enqueues with key `price_migration_release:<migration>:<subscription>` inside the cancel transaction; `ListMigrationPushesDue` skips a subscriber with any push.
- OR-J19-S02: a failed NMI push retries without a second migration or push; OR-J19-S07: a lost Stripe schedule create replays its key.

### 2. Agreement with providers

A provider price keeps the terms its provider stated when it was applied; whether the provider still sells the bound object is its binding's `provider_retired_at`, kept by each read that sees it. New terms become a new version only at the next apply. A lost Stripe event is caught by the next event or a pull ([imports](imports.md)); `GET /v1/prices/{id}/verification` re-reads the provider (`VerifyPublicPriceSync`).

A migration's NMI move applies only after the schedule reads back the target amount (`PushPriceMigration`); a Stripe move waits for Stripe to bill the target.

Checks:
- A plan or price gone at its provider keeps the provider price's terms, else takes those its subscriptions state (a staged import record, an open orphan record), else declared ones; `observedTerms` refuses one with no fixed amount.
- `provider_retired_at` takes only the newest read (`provider_seen_at`); NMI's lone `E_NOT_FOUND` flags nothing, a plausible pull's does.
- OR-J38-S131 to S134, OR-J15-S08 and OR-J15-S130 to S132 cover the live reads and the retired flag.
- OR-J19-S07: after the push, the Stripe move reads `pushed` until Stripe switches.

### 3. Exact money

`parseAmount` reads `9.99 USD` into the registry's integer scale, refusing extra
decimals and int64 overflow; `currency.ForPrice` refuses a stablecoin price. NMI
and Stripe decimals convert through `moneyutil.DecimalToRailMinor` and
`RailMinorToNative`; a Solana plan amount uses the mint's on-chain decimals, and
`PublishPlan` refuses any other scale. No catalog path converts FX.

A migration never changes a subscriber's currency, pushes an NMI amount only when it is whole cents (`NativeToRailMinorExact`), and compares costs for the notice in `big.Int` (`priceRises`).

Checks:
- OR-J05-S01 and OR-J05-S02 pin exact amounts and refuse bad ones.
- `immutable_price_terms` refuses an update to `amount` or `currency`.
- OR-J19-S02 pins the pushed NMI amount `"20.00"`; OR-J19-S06 the notice per unit of time and seats; OR-J22-S309 the notice for a credit cut.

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
- Every query in `price_migrations.sql` but the push scan's walk of live rules names `merchant_id`; OR-J01-S02 sends each migration route without a credential.

### 5. Contracts match the code

The `catalog` package, `billing` catalog types and `Client` methods are in
`api/go.txt`, the routes in `api/openapi.json`, the tables in `api/schema.txt`;
documents carry `schema_version` (`catalog.ApplicationSchemaVersion`). The
in-process `Client` reaches the same handlers (`internal/http/inprocess`), and
`ApplyOperatorCatalog` normalizes its document through the JSON wire form.

Checks:
- `go -C tools run ./contracts` passes with no catalog line removed.
- Re-applying an unchanged document reports no change, and after a product's delete creates it again (OR-J05-S22); a retry under one `Idempotency-Key` answers the first receipt and applies nothing (OR-J05-S23).
- `Catalog.PreviewMigration` and `Catalog.Migrate` run their routes' checks and service calls in both modes; the other migration routes are HTTP-only.

### 6. Data lifecycle

`products`, `prices` and `price_migrations` are permanent, the rest state; none is partitioned. Products and prices soft-delete.

`merchant_config_changes`, the history of every catalog and configuration change, is permanent and append-only (`immutable_merchant_config_changes`): no update or delete, a merchant purge keeps it, and the merchant archive moves it. A restore does not require it empty (`merchantarchive.freshTables`): a destination records its own configuration's history as soon as that configuration loads, and a restore adds the archive's entries to it, once per merchant (the restore receipt makes a replay a no-op).

Checks:
- `internal/retention/tables.go` lists every catalog table (`TestTablesMatchSchema`).
- `no_product_delete` and `immutable_price_terms` triggers exist.

### 7. Work scales with activity

No catalog job is periodic (`internal/river/periodic.go`); the background work is a `ProviderObjectObserveWorker` job per Stripe product or price an event names, unique per object and debounced, so a burst is one read (a product's reads its bound prices), and a `price_migration_push` operation per Stripe or NMI subscriber entering its last period before its move, found by the billing pass over the subscriptions' period ends; engine moves ride the renewal. But each command reads the merchant's whole catalog up to four times under the merchant's lock.

Checks:
- `EnqueueProviderObjectObserve` is called only from
  `internal/rails/stripe/webhook_catalog.go`.
- `catalogLocked` reads `readCatalogState` before, after, and again for
  `recordCatalogEdit`.
- `ListMigrationPushesDue` reads a rule's provider-run subscribers whose period ends at or after its move, a page of 100 at a time.
- Counts and previews group the cohort in one statement; notices go a page of 100 per transaction, 50 pages a job.

### 8. Abuse protection

Catalog routes are staff routes, outside the customer limits ([limits](../standalone.md#abuse-limits)). Bodies are capped at 1 MiB (`middleware.DefaultMaxBodyBytes`), documents at 2000 items.

Checks:
- `Application.Validate` and `GuardJSON` enforce the document bounds.

### 9. Destructive-action safeguards

Changing, archiving or removing an existing product, price, meter or allowance
spends a unit per object (`substantiveCatalogTargets`); creating one, or editing
a display name or description, spends none. A CLI file spends the merchant's
autonomous budget (`AdmitAutonomous`, `operator_catalog`). A held command never
starts; a document is admitted after preparation, so a refused one can leave an
unlinked Solana plan, never a catalog change. Deletes are soft and refused for
anything referenced. The change log records the actor.

A price migration is not a destructive command: nothing irreversible happens at creation, every move is cancelable until its renewal or push, and each provider push is gated as it runs. Archiving its sources is an ordinary catalog edit, admitted as one (OR-J19-S20).

Checks:
- `catalogLocked` fails a changed object with no admission.
- `ApplyOperatorCatalog` passes an origin, so `catalogCommandOnce` calls
  `AdmitAutonomous`.

## Tests

Journeys:
- OR-J05-S01 to OR-J05-S05 (`TestPublicCatalog`): exact amounts, refused terms,
  the last document applied is the catalog, archive keeps history, accepted
  terms survive edits.
- OR-J05-S24 to S32 (`TestCatalogSource`): a re-applied file changes nothing,
  a dropped object is archived, a failing object errors the apply while the
  rest apply, each source refuses the other writer, a stale dashboard edit
  gets 409, switching works both ways, a catalog grown past a document's caps
  still applies its file, and a document granting a key it replaces is
  refused.
- OR-J05-S35 and S36 (`TestPlanMeteredPrices`): an edit or document letting a customer hold two metered prices on one meter is refused, and a document renaming a tier group and swapping its ranks applies.
- OR-J08-S01, OR-J08-S03, OR-J08-S108: drafts and previews price from the catalog and refuse an archived price; a frozen checkout keeps its price.
- OR-J38-S01, S02, S04, S05, S33, S34, S42: provider-price mapping, retired
  Stripe prices, read-only pulls, Map needing catalog manage, NMI currencies.
- OR-J15-S08, OR-J15-S12, OR-J29-S05, OR-J01-S05, OR-J01-S07, OR-J04-S02.
- OR-J19-S01 to OR-J19-S08 and S24 (`TestPriceMigrationContracts`): an engine renewal moves on or after the date and an own change comes first; a failed NMI push retries; a cancel before renewal leaves everyone on the old price; an admitted renewal keeps its terms; a target archived since moves no one; a short-notice increase moves a renewal later unless acknowledged and a one-time target is refused; a Stripe push keeps seats and replays a lost create; a push NMI can never take blocks with an incident; an NMI amount is pushed in the last period and the subscription moves.
- OR-J19-S09, S11 to S13, S20 to S23, S25 (`TestPriceMigrationScale`): a file merchant's migration leaves archiving its source to the file; a Solana subscriber is blocked and nothing is sent; by-key and cross-product moves send their notices, apply at renewal and show in the history; canceling a pushed Stripe move queues `price_migration_release` and releases the schedule its push tagged; a cohort larger than the breaker quota is created with the quota spent and applies; a CCBill subscriber reads blocked; counts read correctly; the same create answers the live migration and an overlapping one is refused; notices are a job committed with the migration, not the request's.
- OR-J14-S07: a calendar engine subscription previews as scheduled for a migration. OR-J01-S02 covers the migration routes.
- OR-J43-S01, S02, S05, S06, S07 (`TestConfigurationHistory`): an edit and its entry commit and roll back together; a document records each changed object once; the list filters by object and time; a product's revision moves with its keys, not its prices, and its entries carry it; a stale `expected_revision` is refused.

Other tests: `TestBillingIntervalUnits`; metered pricing in
`internal/modules/ledger/rating_test.go`, OR-J24-S09, OR-J24-S10; Solana plans
are published only as setup (`POST /v1/prices` in `TestSolanaPlanChanges`).

Gaps:
- No scenario shows a catalog edit spending a unit or held by an incident.
- No scenario crashes between a Solana plan publish and the commit, or asserts
  the re-publish guard or the `limited`/`readonly` attach.
