# Open release candidate

`rc/0.295.0` is the next release: pre-start NMI history and Day-0 checkout sale attribution, immediate local subscription convergence decoupled from PSP write gates, the 3-status (`active`, `past_due`, `ended`) + `sub_status` + `sync_status` subscription model, cross-object `sync_status` verification on provider-backed records, and storage/wire alignment.

Work lands on the one open release candidate named here, never on `master`: push to it after a local build, and its push check runs the light tier. Pull requests into it are optional. An RC is named for the version it becomes (`rc/0.280.0`). When one is cut from master, this file names it and what it is for; when it merges to master the branch is deleted and this file says none again. See [`.claude/CLAUDE.md`](.claude/CLAUDE.md) "Branches".
