# Open release candidate

`rc/0.299.0`, becoming `v0.299.0`: manually triggered access renewal transitions (`POST /v1/entitlement-grants/request-renewal`), `access_renewal_required` & automatic 48h `access_renewal_reminder` customer notices, `skipped_staff` protection, and `DeclaredAdminGrant.Note` (`openrails#1816`).

Work lands on the one open release candidate named here, never on `master`: push to it after a local build, and its push check runs the light tier. Pull requests into it are optional. An RC is named for the version it becomes (`rc/0.280.0`). When one is cut from master, this file names it and what it is for; when it merges to master the branch is deleted and this file says none again. See [`.claude/CLAUDE.md`](.claude/CLAUDE.md) "Branches".
