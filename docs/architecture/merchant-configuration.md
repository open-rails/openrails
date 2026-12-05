# Merchant configuration

This system registers merchants and runs their lifecycle; serves each merchant's
configuration (display name, settings, notices, PSPs and custodians with
credentials) from a file or Vault, never PostgreSQL; records the identities history
points at; routes callbacks to their PSP; and moves a book between deployments. Guides:
[merchant configuration](../client.md#merchant-configuration-and-psps), [Vault](../standalone.md#vault),
[portability](../client.md#imports-and-archives), [issuers and tenants](../embedded.md#merchants).

## Concepts

- **Merchant**: a `billing.merchants` row: `id` (the identity), `slug` (a renamable
  name), `status` (`active`, `deleted`) and optional `permission_group_id` (its AuthKit
  group, equal to `id`). Global by design.
- **Declaration**: `billing.MerchantDeclaration`, an entry of `Config.Merchants` or of the standalone manifest.
- **Documents**: `merchantdocs.Merchant`, `merchantdocs.PSP`, `merchantdocs.Custodian`;
  a `merchantdocs.Set` is one merchant's, with revisions and those it does not serve
  (`Rejected`).
- **Source**: `merchantdocs.FileSource` (read-only) or `merchantdocs.VaultSource`
  (KV v2, check-and-set).
- **PSP and custodian identities**: `billing.psps` and `billing.custodians` rows;
  their settings and credentials are their documents.
- **Controls**: columns of the merchant's `billing.merchants` row, its operator controls (`internal/controls`): `writes` (`full`, `limited`, `readonly`), `rebills_held` and `destructive_armed`, a new merchant's readonly, rebills held and disarmed. Each change is a `controls` entry of `merchant_config_changes`, which is where its actor and reason live; reads show the latest.

## How it works

### Registration and lifecycle

- **Embedded.** `openrails.New` provisions each declaration (`upsertMerchantConfig`
  → `merchantbootstrap.ProvisionMerchant`): found by slug, else registered without a
  group (`db.RegisterUnboundMerchant`); one a control plane's group owns is
  refused. `config.ValidateIssuers` first refuses declared issuers that do not
  pick one merchant each (`Issuer`, with `Tenants` where merchants share it).
- **Standalone.** The control plane creates the row and its AuthKit group in one
  transaction (`merchants.Service.Provision`): [standalone server](standalone-server.md).
- **Names.** `Service.Rename` applies `config.NamingPolicy` and changes the slug;
  `GetBySlug` resolves only a live merchant's current name, so a former name is
  free to claim.
- **Soft delete.** `Service.SoftDelete` and `Service.Restore` keep every record; route
  gates refuse a merchant that is not live (`merchant_unresolved`). A deleted
  group-bound merchant's permission group deletion is pending until
  `Service.CompletePendingGroupDeletions` deletes the group and records
  `permission_group_deleted_at`, in one transaction under the row lock; `Restore`
  refuses it after that and keeps the group before.
  A deleted merchant's customers could no longer cancel, pay or use what they paid
  for, so `SoftDelete` refuses (`billing.ErrConflict`) while its billing still runs:
  a live or pending subscription, subscription access still paid for, an open
  invoice or an unfinished provider operation (`MerchantLiveBilling`, checked and
  deleted in one transaction under the merchant's row lock). Wind it down first; to
  stop its charges at once, hold its rebills, which leaves its customers able to
  cancel. There is no bulk wind-down yet: each subscription is canceled.
- **Unused merchants.** `Service.ListUnused` lists live merchants that never used
  OpenRails (`ListUnusedMerchants`); `Service.DeleteUnused` refuses one that is used,
  another group or a reserved name, deletes it and then its group;
  `CompletePendingGroupDeletions` retries a failed group deletion.
- **Purge.** `Service.TakePurgeInventory` records counts and document names in
  `maintenance_runs`. `Service.Purge` deletes `merchantOwnedTables`, tombstones the
  row and records a `merchant_purge` run in one transaction, and queues
  `openrails.merchant_secret_cleanup` (`SecretCleanupArgs`), retried by River until
  the merchant's Vault subtree is empty.

### Configuration

- **Source.** `wireMerchantConfig` (`internal/app/merchants_wiring.go`) uses
  `VaultSource` when `vault.kv_mount` is set, else `FileSource`, behind one
  `merchantdocs.Cache` that every database handle reads settings through
  (`merchantconfig.Store`). With a file, `PutDeclaration` fills the `FileSource` and
  edit routes are not mounted (`FeatureMerchantConfigManages`).
- **Vault.** One document per object under `VaultSource.MerchantPath`: `merchant`, `psps/<key>`, `custodians/<key>`. Keys match `merchantdocs.KeyShape`. A field a document does not take is dropped before decoding (`configdocument.Walker`) and named in `Set.Ignored`, a retired key with what replaced it; a field that nearly spells a key at its level (`configdocument.NearMiss`) or empties a guarded object (`config.GuardedTypes`, a routing rule's `match`) refuses the document (`configdocument.Refusal`) instead (`config.RetiredMerchantKeys`); `recordRefusedDocuments` logs each and keeps a `config.invalid` incident open while the document names it. The manifest is read the same way (`stripManifest`), a misplaced key naming where it belongs (`misplacedManifestKeys`, an entry's own `slug`), each such field refusing its document (`RefusedDocuments`); `apply-merchant-config`'s file (`billing.ParseMerchantConfigurationYAML`) and catalog files refuse any field they do not take, naming the one it nearly spells; the HTTP API still refuses unknown fields. A declaration naming configuration beside Vault is refused (`config.RefuseDeclarationBesideVault`).
- **Cache.** A merchant loads on first use (`Cache.Get`); a Vault set reloads when an access finds it older than `merchantdocs.Recheck` (30 s) or a replica announces an edit (`merchantdocs.Announcer`, `Cache.Listen`). A failed reload keeps serving; with Vault down at start the cache is held (`Cache.Hold`, `ServeMerchantsService`). Work of a merchant loads it before holding anything: a new merchant scope (`DB.WithMerchantConn`: a request, a service call, a job) or a host transaction's binding (`DB.BindMerchantTx`). A load writes in transactions of its own, the merchant's row among them (its trust rules), so one first asked for inside a transaction holding that row would wait on itself.
- **Reconciliation.** Each load runs `merchants.Service.SyncConfig` in one merchant
  transaction: validate each document, refuse another merchant's account
  (`AssertPSPUnowned`, `AssertCustodianUnowned`), register identities, refuse a changed
  one, and fingerprint credentials (`CredentialFingerprinter`) to catch one gateway
  account declared twice. A refused document keeps its previous version serving
  (`keepServed`) and opens `consistency.merchant_config.not_served`; a load that
  changes no served revision skips the work but still reports what the source
  refused, and drops a refusal of a document the source no longer holds
  (`stillRefused`).
- **Currencies.** `merchantconfig.NormalizeCurrencies` checks `settings.currencies` (`currency.Unit`) into the merchant's `currency.Registry` (`merchantconfig.Settings.Currencies`): OpenRails' registry and the merchant's own units. `Registry.Money` refuses a unit where money is taken; `refuseUnits` refuses one in a money setting with `merchant_unit_unsupported`. Balances, grants, usage syncs, prices and wallet grants take the merchant's units ([credits](credits.md)); a unit the merchant does not declare is `currency_unsupported` there (`balanceCurrency`, `ownUnit`, `checkCatalogUnits`). A unit's first wallet grant records the scale its document in the file or Vault declares then (`wallet_grants.unit_scale`), under the lock every catalog write and settings edit takes, taken before any customer lock (`ledger.UnitsLock`); its later grants are written at that scale. An edit that removes or rescales a unit something counts (`UnitsInUse`: a balance, a price, a product's credit or a rate card) is refused; a document loaded from a file or Vault that does so, at start-up too, keeps serving the unit at its grants' scale (`CountedScales`), or else its previous declaration, with an incident (`KeepCountedUnits`). A unit only prices name, with no grant yet, takes the document's new scale. Configuration is authored in a file or Vault, never Postgres, but a unit's scale is what its stored amounts mean: its grants supply it, and a unit the document dropped keeps serving at it, named by its code.
- **Follow-ups.** `syncMerchantConfig` normalizes settings (`merchantconfig.Normalize`);
  `followPSPPosture`,
  `followStripeWebhooks` and others react to the change.
- **Edits** (Vault only). `Cache.PutMerchant`, `PutPSP` and `PutCustodian` write with
  check-and-set (`expected_revision`, `409 revision_mismatch`). A change to a billable,
  access, routing or security field is a destructive `configuration_change`
  (`destructive.ConfigurationChange`), compared by keyed HMAC fingerprints, never
  values. A write of unknown outcome must be reconciled first (`ErrWriteUncertain`).
  Check-and-set is against the source's newest revision, a refused one included
  (`Set.RefusedRevisions`): an edit merging into the served revision, as OpenRails'
  own writes do, cannot replace a refused document. While the merchant document's
  newest revision is refused, `GET /v1/merchant/configuration` names it
  (`refused_revision`), and every other edit of it is `409 revision_mismatch`
  (`merchants.MerchantDocumentRefused`) until an update names it as
  `expected_revision`, replacing it with the served document and that update.

### History

Every change to a merchant, messages, PSP or custodian document is appended to `merchant_config_changes` ([history](history.md), `internal/merchants/config_history.go`), one entry per document, with each changed field before and after and the document's revision (its Vault version; 0 from a file). A credential (`secrets.<name>`) is never recorded: its field reads `"changed"`, and the document's `secrets` field lists the names it holds.

- **Through OpenRails.** `Cache.PutMerchant`, `PutPSP` and `PutCustodian` write through `RecordConfigWrite`, which takes the merchant's history lock (`LockConfigurationHistory`), writes the document and records it as the route gate's invoker (`staff:<id>`, source `console` or `api`), or `system` and `job` for OpenRails' own writes. A one-off process (the `openrails` CLI, a host's tools) records source `cli` and announces the edit, so running engines serve it at once. A load waits for the lock, so it never records that write first. If recording fails, the write stands and a later load records it.
- **Outside OpenRails.** Each load (`RecordConfigLoad`, after reconciliation) compares what it serves with what the history last recorded of each document, folded from `merchant_config_changes` and compared as JSON values, and records the difference with source `reload` and actor `vault` or `file`. A Vault document is recorded once per new version; a version older than the recorded one is a load that started first and is skipped; a missing document is read from Vault again under the lock before it is recorded deleted. A file's document is recorded when its fields differ. Several replicas loading one change record it once. A credential changed outside OpenRails is marked `"changed"` only when the replica held the version the history last recorded; one changed in a file while no process ran is not seen, since nothing outside the file keeps its value.

### PSPs, custodians and card vaults

- `POST /v1/merchant/psps` probes credentials with the provider before storing anything
  (`probePaymentProviderCredentials`, bounded by `providerCredentialProbeTimeout`).
  `PATCH /v1/merchant/psps/{id}` changes settings, rotates or archives against `expected_revision`;
  archiving a rail's last active PSP is `409 psp_last_active` unless `allow_last`.
- A card PSP's `custodian` is where it stores the cards it takes: its own vault (absent), a declared custodian of its environment, or `platform`, the deployment's hosted vault (`PlatformCustodyRefusal`: none for the posture or an identity naming another tenant is `platform_vault_unavailable`, live and test PSPs in it `platform_vault_mixed_class`). `billing.PSP.CardStorageOptions` lists what each PSP may name. Custody: [payment methods](payment-methods.md).
- A PSP's `takes_new_payments` (absent: on) decides whether routing sends new checkouts to it; off, its subscriptions still renew, and refunds and webhooks still work. `POST /v1/merchant/psps` writes it off, so a PSP added at runtime takes nothing until `PATCH /v1/merchant/psps/{id}` turns it on.

### Webhook routing

Callbacks land on `POST /v1/webhooks/{rail}/{account_id}`; for NMI and CCBill the
payload's account must equal the path's. `Service.ResolvePSPsByAccount` finds every
PSP declaring the account, across merchants, and `routeSignedWebhook` checks each
one's secret (CCBill signs nothing; its source-IP check stands in). Exactly one must
verify: of a live and a non-live PSP of one account, Stripe keeps the one matching
the event's `livemode`; any other tie, or none, is refused. The winner's merchant
connection is pinned (`pinWebhookMerchantConn`); configuration that cannot load
answers `503`, so the provider retries.

### Archive and restore

- **Export** (`merchantarchive.Export`). `fenceExport` first makes the source
  `readonly`. One `REPEATABLE READ, READ ONLY` transaction introspects the schema
  (`introspectSchema`), refuses unresolved work (`preflight`), checks the ledger
  (`CheckBillingRestoreBalances`) and streams each discovered table via PostgreSQL `COPY TO STDOUT`.
  The header carries `schema_digest` and the footer holds the row count and SHA-256 (`internal/archivewire`). A failed export
  puts back the writes it found unless the controls changed since.
- **Restore** (`merchantarchive.Restore`). The header's merchant must be
  the target's. In one merchant transaction: `destructiveArchiveBarrier`, a
  `billing_restore` receipt (`beginRestore`; a landed one replays), the archive's
  `schema_digest` checked against the target's, each table streamed via PostgreSQL
  `COPY FROM STDIN` with every row screened, `validateRestoredState`, `validateReferences`,
  due work rebuilt for this merchant (credit expiry and running-charge deadlines,
  `RebuildUsageDue`), live operations queued for their due time (`queueWakes`), the
  merchant left `readonly` and disarmed (`landReadonly`), the receipt finished. The guard refuses a destination already armed or pulled. The same archive
  again is a no-op (`AlreadyImported`); another is `billing_archive_not_empty`.
- **Screen** (`internal/merchantarchive/screen.go`), both directions, before PostgreSQL reads a row: every value must be its column's type as PostgreSQL writes it (a JSON number without an exponent), so a refusal never quotes a value into the server log; a card number (`cardguard.ContainsPAN`) or a secret (a PEM block, `sk_`/`rk_` live and test keys, `whsec_`, `hvs.`) in any text column, `text[]` item, or JSON key, string or number refuses the export (`billing_archive_unsupported_state`) and the restore (`billing_archive_invalid_artifact`). Exempt only at their own column and JSON path, in their own form and never as a list: Solana plan ids, a CCBill FlexForm link's one SHA-256 `signature` (cut out as written), an engine key's digest where the key is the row's own, SHA-256 fields, amounts, an E.164 billing phone, and the 18-digit vault and billing ids an NMI server card entry derives (`shapes.go`). A card capture moves only once it ended, its keys spelled exactly; the custody and evidence of collections, sales, memberships, rebills, refunds, removals and Solana pulls hold only their writers' keys, while other operations' instructions are screened only; terminal operations, subscription terms and price public ids are read as the engine reads them.
- **Not screened**: `payments.metadata` and the usage events' JSON, application data copied verbatim; `bytea` columns such as `checkout_sessions.request_digest`, which hold digests; and integer columns, which hold numbers. Protect archives as billing data.
- **Source deployment data** stays with the source: configuration and credentials,
  and kept directory contacts (`internal/merchantarchive/schema.go`). The
  destination identity is prepared first (`ProvisionForRestore`, `RegisterForRestore`,
  `openrails billing prepare-target`); `openrails merchant writes full` restores writes.

## Interfaces

- Go: `Merchant.Get`, `Merchant.Update`, `Merchant.Import`; HTTP: the PSP and custodian routes, `GET /v1/merchant/billing-archive`, `POST /v1/merchant/billing-archive`; Go types `billing.MerchantDeclaration`, `billing.PSPConfig`.
- HTTP (`RouteGroups.MerchantConfig`): `/v1/merchant/configuration`,
  `/v1/merchant/psps`, `/v1/merchant/custodians`,
  `/v1/merchant/billing-archive`. No route creates or deletes a merchant.
- CLI: `openrails merchants`, `merchant controls|writes|rebills|destructive|purge`, `book`, `billing
  export|import|prepare-target`, `get-merchant-config`, `apply-merchant-config`,
  `push-merchant-config`, `dump-merchant-config`.
- Configuration: `vault.kv_mount`, `vault.scope_prefix`, `card_vault.kv_mount`, `naming`.

## Guarantees

### 1. Exactly-once provider calls
Configuration and archives change no provider state: credential probes are reads, and
the endpoint registration a PSP change triggers is [provider](payment-providers.md) due
work. Export fences the source and refuses an unresolved operation; restore lands
`readonly` and queues retained operations instead of running them.

Checks:
- `internal/merchantarchive` imports no `internal/integrations` package; `Restore`
  only inserts rows and queues wakes (`queueWakes`).
- `fenceExport` commits before the snapshot opens; its `undo` runs only on failure.
- OR-J31-S03 (no charge before arming) and OR-J31-S04 (unresolved operation refuses).

### 2. Agreement with providers
A PSP's identity is declared, then held: reconciliation refuses a change, an
undeclared account that still holds billing stays named
(`consistency.merchant_config.undeclared_account`), a callback is attributed only by a
verified signature, and archives keep the identities restored references name.

Checks:
- `undeclaredBilling` (`internal/merchants/sync.go`) keeps accounts that hold billing
  but no document declares.
- `routeSignedWebhook` dispatches nothing unless exactly one candidate verifies; a
  refusal is only counted (`webhook.rejected`, `webhooks.Liveness.Rejected`).
- OR-J06-S02 and OR-J06-S08: wrong-environment or unarmed credentials make no
  write.

### 3. Exact money
Money settings are `int64` micros internally and exact major-unit decimal strings (`catalog.Decimal`) on the wire (`billing.UsageBillingCurrency`), with validated currencies. The archive moves every SQL scalar as a string and checks ledger totals at export and at commit.

Checks:
- `internal/modules/merchantconfig/usage_billing.go` refuses negative amounts and a
  minimum invoice above the credit limit.
- OR-J31-S01 (totals kept) and OR-J31-S24 (a restore whose ledger disagrees is refused at commit).

### 4. Access control and tenant isolation
`MerchantConfig` routes need `merchant:config:read` or `merchant:config:manage` (or the
`root:` twins) at the credential's merchant; archives need manage. Credentials are
write-only. Vault paths come from the merchant id, webhooks act
for the verifying PSP's merchant, and restore refuses another merchant's archive.

Checks:
- `merchantRoutes` and `pspsRoutes` declare `Group: MerchantConfig`; both
  `/v1/merchant/billing-archive` routes are `LevelUpdate`.
- `VaultSource.MerchantPath` is the only builder of a merchant's Vault path.
- `Restore` compares `header.MerchantID` with the target.
- OR-J06-S04 (secrets redacted), OR-J06-S06 (custody ownership), OR-J31-S02.
- OR-J01-S68: merchants sharing an issuer each admit only the users of the tenants they name; another tenant is `merchant_unresolved`. OR-J01-S69: an issuer that does not pick one merchant per tenant refuses `New`.

### 5. Contracts match the code
The client methods are in `api/go.txt`. Declarations and documents parse strictly.
Import reads only `archivewire.Version`. The CLI calls the same `GET /v1/merchant/billing-archive`
and `POST /v1/merchant/billing-archive` in process and over HTTP.

Checks:
- `go -C tools run ./contracts` covers these methods and routes.
- `archivewire` refuses a header whose `Version` is not `Version`.

### 6. Data lifecycle
The directory, book, PSP and custodian tables are `State`;
`maintenance_runs` (inventories, purges, restore receipts) is `Permanent`. The
archive carries every merchant table and column it does not exclude or omit, and
refuses a card number or a secret in any text it carries.

`merchant_config_changes` is `Permanent` and append-only: a purge keeps it, the archive moves it, and a restore adds the archive's entries to the destination's own, once per merchant (the restore receipt makes a replay a no-op). A restore does not require it empty (`merchantarchive.freshTables`): the destination records history as soon as its configuration loads.

Checks:
- `internal/retention/tables.go` classifies `merchants`, `book_identity`, `psps`,
  `custodians`.
- `excludedTables`, `omittedColumns` and `derivedColumns` in `internal/merchantarchive/schema.go`
  are checked against `api/schema.txt` by `CheckSchemaSnapshot`.
- OR-J31-S26 refuses a card number or a secret in an export and a restore, an exempt name off its path, and a value of the wrong type.

### 7. Work scales with activity
Nothing sweeps every merchant: configuration loads on use and reloads on access or
announcement, an unchanged revision skips reconciliation, a purge queues one job, and
a restore rebuilds due work for its own merchant.

Checks:
- `Cache` has no ticker; `refresh` runs from `Get` or `Invalidate`.
- `SyncConfig` returns early when the loaded revisions equal `previous.Revisions()`.
- `CompletePendingGroupDeletions` takes 1 to 500 over `merchants_pending_group_deletion_idx`.

### 8. Abuse protection
The only unauthenticated entry is the webhook route: the `webhook` bucket
([limits](../standalone.md#abuse-limits)), per-rail body caps and the CCBill source check. Staff inputs
are bounded, and outbound URLs cannot reach private peers.

Checks:
- `processPSPWebhook` reads through `readLimitedWebhookBody` and checks
  `ccbillWebhookIPAllowed`.
- Documents are capped at `MaxMerchantConfigurationBytes` (1 MiB), archives at
  `archivewire.MaxBytes` and `MaxRecordBytes` per line.
- OR-J06-S05: merchant URLs and provider redirects cannot reach a private peer.

### 9. Destructive-action safeguards
Configuration edits are admitted destructive actions with an actor. A purge needs its
phrase, row count, inventory, the destructive gate and an actor; an unused
merchant's deletion refuses any activity; archives fence provider writes until an operator arms (`set_by`). Gaps:
`SoftDelete`, `Restore` and `Rename` record no actor, and purge clears the customer contact fields.

Checks:
- `Cache.admittedWrite` admits `destructive.ConfigurationChange`, one unit per changed
  target.
- `Service.Purge` checks `PurgeConfirmPhrase`, `ExpectRows`, `AllowDestructive` and
  `CountMatchingPurgeInventories` before deleting.
- `DestructiveArchiveBarrier` refuses an export or a restore beside a destructive action still `reserved`, `started` or `uncertain` (an ordinary catalog or configuration edit aside) or an uncleared hold. A maintenance run is the deployment's receipt and blocks neither, even one a crash left running (OR-J34-S41, S42, S43; OR-J31-S18).

## Tests

- **J32**: OR-J32-S01 provision, find, list and rename keep identity; S02 concurrent
  claims, and no interval between renames; S03 a used merchant's unused deletion
  refused, deletion closes authority; S04 an unused deletion's retry keeps a
  reclaimed name's owner; S10 a renamed merchant answers only at its new name; S11
  deleting a merchant deletes its permission group (S01 to S04, S10, S11 on the
  standalone fixture); S05 the CLI purge queues its Vault cleanup.
- **J31** (archives): OR-J31-S01 identities and totals; S02 bad archive or occupied
  target refused atomically; S03 no charge before arming; S04 unresolved work refuses
  export; S06, S09 NMI and Stripe state verbatim; S10 restored
  Solana pull; S12, S13 baseline adoption; S14 limit windows.
- **J05** (merchant units): OR-J05-S06 units served with their scale; S07 invalid or colliding units refused at load and on edit, and a counted unit neither removed nor rescaled; S08 never owed, never a pack's price, and unknown when undeclared; S09 invisible to another merchant; S10 a restart on a file that rescales a counted unit keeps its recorded scale; S11 a catalog that names a unit counts it; S12 a first count reads the declaration where it is stored. J48 buys and spends them ([credits](credits.md)).
- **J43** (configuration history): OR-J43-S03 an API change is recorded with its actor and a credential only as "changed"; S04 a Vault document written outside OpenRails is recorded once with several replicas loading, and a file change once on restart.
- **J06** (PSP configuration): OR-J06-S01 to S06 and S08; S07 is in
  [imports](imports.md); S30, S31 and S60 to S65 are in
  [payment providers](payment-providers.md).
- **J06** (configuration edits, `critical/merchant_config_edits_test.go`): OR-J06-S143 day settings past 3650 days refused; S144 a local CLI write recorded as the CLI's and served at once; S145 edits answer 503 with `Retry-After` within `sourceWait` while Vault is out of reach; S146 a new document that does not decode reported until fixed or deleted; S147 a refused merchant document keeps its served revision and is replaced only by an update naming `refused_revision`.
- Gaps: nothing covers a declaration beside Vault, the cross-replica reload, Vault down at start,
  the `configuration_change` admission or `ErrWriteUncertain`. These packages have no
  tests of their own.
