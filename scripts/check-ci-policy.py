#!/usr/bin/env python3
"""Exercise the critical shards and the source-branch rule through their CLIs."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
scripts = Path(__file__).resolve().parent
root = scripts.parent
results = scripts / "critical-results.py"
# ci.yaml's CRITICAL_SHARDS.
CRITICAL_SHARDS = 8
shards = [f"{shard}/{CRITICAL_SHARDS}" for shard in range(1, CRITICAL_SHARDS + 1)]

# Critical shards: the -run sets and the last shard's -skip complement cover the
# package's top-level tests exactly once, and only the N reports together pass.
listed = subprocess.check_output(["go", "list", "-find", "-tags", "integration", "-f",
                                  "{{range .XTestGoFiles}}{{$.Dir}}/{{.}}\n{{end}}{{range .TestGoFiles}}{{$.Dir}}/{{.}}\n{{end}}", "./critical"],
                                 cwd=root, text=True, env=os.environ | {"GOWORK": "off"})
tests = {line.split("(")[0][len("func "):] for path in listed.split() for line in Path(path).read_text().splitlines()
         if line.startswith("func Test") and "*testing.T)" in line}
bindings = json.loads((root / "critical/executables.json").read_text())["scenarios"]


def selection(shard):
    flag, pattern = subprocess.check_output(["python3", str(results), "critical/coverage.json", "--test-args", "--shard", shard], cwd=root, text=True).splitlines()
    return flag, set(filter(None, pattern[2:-2].split("|")))


for count in (1, CRITICAL_SHARDS):
    picked = [selection(f"{shard}/{count}") for shard in range(1, count + 1)]
    assert [flag for flag, _ in picked] == ["-run"] * (count - 1) + ["-skip"], picked
    ran = [names for _, names in picked[:-1]]
    ran.append(tests - set().union(*ran))
    assert picked[-1][1] == set().union(*ran[:-1]) and sum(map(len, ran)) == len(tests) == len(set().union(*ran)), count


def report(directory, names):
    directory.mkdir(parents=True)
    with (directory / "events.jsonl").open("w") as events:
        # A registered parent is a binding of its own; a slash may sit inside one t.Run name.
        for name in sorted(names | {name.split("/")[0] for name in names}):
            for action in ("run", "pass"):
                events.write(json.dumps({"Action": action, "Package": "github.com/open-rails/openrails/critical", "Test": name, "Elapsed": 1}) + "\n")
        events.write(json.dumps({"Action": "pass", "Package": "github.com/open-rails/openrails/critical", "Elapsed": 1}) + "\n")
    return directory / "events.jsonl"


def check(*args):
    return subprocess.run(["python3", str(results), "critical/coverage.json", *map(str, args)], cwd=root, capture_output=True, text=True).returncode == 0


with tempfile.TemporaryDirectory(prefix="openrails-shards-") as temporary:
    names = {name for paths in bindings.values() for name in paths}
    ran = [names_ for _, names_ in (selection(shard) for shard in shards[:-1])]
    owned = [{name for name in names if name.split("/")[0] in tops} for tops in ran]
    owned.append(names - set().union(*owned))
    reports = [report(Path(temporary) / f"critical-results-{index}", part) for index, part in enumerate(owned)]
    assert all(check(path, "--shard", shard) for path, shard in zip(reports, shards))
    assert check(*reports)
    assert not check(*reports[:-1]), "a missing shard passed"
    duplicate = next(iter(owned[0]))
    assert not check(*reports, report(Path(temporary) / "again", {duplicate})), "a test that ran twice passed"

check_source = scripts / "ci-source-branch.sh"
repo = "open-rails/openrails"
for head_repo, ref, admitted in [
    (repo, "rc/1.2.0", True), (repo, "rc/0.280.0", True), (repo, "chore/release-v1.2.3", True),
    (repo, "chore/release-v1.2.3-rc.1", True), ("fork/openrails", "rc/1.2.0", False),
    (repo, "feat/thing", False), (repo, "release/v1.2.3", False), (repo, "chore/release-notes", False),
    (repo, "rc/", False), (repo, "rc/a/b", False), (repo, "xrc/1.2.0", False),
    (repo, "rc/audit-2026-11", False), (repo, "rc/v1.2.0", False), (repo, "rc/1.2", False),
]:
    ran = subprocess.run(["bash", str(check_source), repo, head_repo, ref], capture_output=True, text=True)
    assert (ran.returncode == 0) == admitted, (head_repo, ref, ran.stderr)
    assert admitted or "::error::master refuses" in ran.stderr, (ref, ran.stderr)
print(f"{CRITICAL_SHARDS} critical shards partition {len(tests)} tests and prove coverage only together.")
