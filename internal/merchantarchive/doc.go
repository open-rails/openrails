// Package merchantarchive moves a retained billing book between deployments
// (Client.ExportBillingArchive and ImportBillingArchive,
// GET and POST /v1/merchant/billing-archive, `openrails billing export` and
// `billing import`). It never resolves provider clients or invokes lifecycle
// services; a restore queues only the wakes of the operations it moves.
//
// Export streams a repeatable-read snapshot via PostgreSQL COPY TO STDOUT;
// Restore verifies the whole bounded JSONL stream (internal/archivewire: format
// archivewire.Version, a header with schema_digest, topologically ordered COPY
// tables and event-store rows, and a footer with the row count and a SHA-256
// digest; 1 GiB total, 8 MiB per line) and loads it via COPY FROM STDIN in one
// transaction. Merchant UUID, record IDs, customer subjects, money, balance
// history, catalog identities, subscription state and provider references are
// kept; nothing is charged, refunded, rebilled or notified. Not moved: AuthKit
// identities and authority, credentials and secret storage, River and
// infrastructure state, and the provider's or custodian's ownership of stored
// cards (arrange that separately). Merchant configuration is not in the
// archive: copy its Vault documents or manifest entry after the restore, naming
// the same accounts. Application metadata is copied verbatim and is not
// screened for secrets, so protect archives as billing data. The digest detects
// corruption and binds a retry; it is not a signature.
//
// Table discovery, column selection, topological restore order and
// schema_digest are derived live from PostgreSQL pg_catalog (schema.go): every
// merchant-scoped table reachable by foreign key to billing.merchants is
// archived automatically unless listed in excludedTables, and every non-dropped
// non-generated column is carried unless listed in omittedColumns or set by
// the restore (derivedColumns). Every value is screened in both directions
// before PostgreSQL reads it (screen.go): it must be its type as PostgreSQL
// writes it, and a card number or a secret in any text refuses the export,
// and the restore as invalid_artifact, with exemptions only at their own
// column and JSON path (shapes.go). A card capture moves only once it ended,
// a custody or evidence operation's payload and evidence only with its
// writers' keys, and terminal operations as their engine reads them
// (retained_checks.go). Unsettled state refuses export and restore: unresolved
// payments, attempts, admissions, provider intents, unfinished webhook
// receipts, undelivered host events, running maintenance and platform-vault
// cards (billing_archive_platform_cards). Host, AuthKit and River tables are
// outside the boundary. Open recovery cases keep their saved dunning policy.
//
// Cutover is offline: stop every source writer (--source-stopped and
// --target-stopped are attestations, not checks; a readonly write posture is
// not a substitute), prepare the destination identity with
// `openrails billing prepare-target`, and import into an empty book
// (not_empty otherwise). A successful export leaves the source readonly and an
// import lands the destination readonly and disarmed until
// `openrails merchant writes full`; never restore both. A restore writes one
// billing_restore receipt per merchant under its merchant-row lock, once every
// discovered merchant table but freshTables is empty, and loads archived rows
// directly via COPY, calling no writer; an identical retry returns
// already_imported, whatever the schema has become since, and a different
// archive is refused. An archive whose schema_digest is not the destination's
// is invalid_artifact. `go -C tools run ./contracts` checks schema.go's
// decisions against api/schema.txt.
package merchantarchive
