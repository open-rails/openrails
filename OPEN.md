# Open release candidate

`rc/0.289.0` is the next release: customer notices to one publisher with contacts in the built-in notifier (#1571), the rail and custodian registries (#1573), the merchant archive on COPY (#1574), and what follows them. It was cut from `rc/0.288.0` while 0.288.0 is finalized; until 0.288.0 is tagged, every fix that lands on `rc/0.288.0` is merged forward into this branch.

Work lands on the one open release candidate named here, never on `master`: push to it after a local build, and its push check runs the light tier. Pull requests into it are optional. An RC is named for the version it becomes (`rc/0.280.0`). When one is cut from master, this file names it and what it is for; when it merges to master the branch is deleted and this file says none again. See [`.claude/CLAUDE.md`](.claude/CLAUDE.md) "Branches".
