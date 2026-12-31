# Updating the Mnemosyne host fork

The production Core branch is `fix/v4.0.0-kg-extraction-transactions`. The independent
`mcp-bridge` branch pins its full Core and proxy commits in `deploy/revisions.env`.
An upstream release number alone does not identify this build.

## 1. Assess the upstream range

Run from the Core worktree with Git 2.43 or later. Fetch only the upstream branch
you are evaluating. This does not update either mirror branch.

```bash
git fetch --no-tags --no-recurse-submodules upstream refs/heads/main:refs/remotes/upstream/main
upstream_commit=$(git rev-parse --verify refs/remotes/upstream/main)
python3 scripts/inspect_host_merge.py --upstream "$upstream_commit"
```

The inspector uses committed revisions and temporary Git objects. It leaves the
index and worktree alone. Exit codes are 0 for a clean merge, 1 for conflicts
and 2 for a failed assessment. Use `--json` for automation. The second list
includes paths edited by both sides that Git can merge automatically. Review
their behavior too. Renames count as removal and addition for the overlap list.
If a common ancestor is missing or ambiguous, inspect the histories first.

To reproduce the December 2026 merge, use the merge commit’s two parents.

```bash
python3 scripts/inspect_host_merge.py --fork 817411357692^1 --upstream 817411357692^2
```

This range has 54 incoming commits, 10 conflicting paths and 15 more paths
changed on both sides. A later commit on a branch can change the outcome of
a fresh trial. Keep the evaluated SHA for the actual merge.

## 2. Preserve the small integration points

Start with a clean Core worktree. For an approved update, use
`git merge --no-ff --no-commit "$upstream_commit"`. Resolve conflicts explicitly
and stage only reviewed changes. Keep both parents.

| Upstream change | Fork behavior to check |
| --- | --- |
| Fleet discovery | `fleet_census.root_db_path` supplies the root bank to both census and handshake. Respect the standalone data directory and explicit fleet override. |
| Document embeddings | `host_embedding_chunks.py` splits API documents and combines their vectors. Preserve the caps snapshot, API validation, single-query behavior and local model lock. |
| Working-memory trim | Apply `host_shared.unkeyed_working_memory_sql` under the writer lock to both age eviction and the newest-N budget. Test opt-in expiry separately from capacity. |
| Transactions and deletion | Keep one connection inside each wrapper, version checks after embedding, and key retirement on the last parent in the same transaction. Check validation cleanup, redaction, rollback and both Hermes packages. |
| MCP, Python dependency or schema changes | Recheck both tool catalogs, package metadata, the lockfile and all backup formats. |

## 3. Test the exact staged tree

Use a disposable Python 3.12 environment with the bridge's
`deploy/requirements-fork.txt`, pytest, pytest-asyncio, pytest-timeout, pip,
setuptools and wheel. Run the helper from Core. Set `PYTHON` to the absolute
interpreter path. It accepts `--commit REV` to replay a committed tree.

```bash
uv lock --check
PYTHON="$test_venv/bin/python" scripts/test_host_merge.sh
```

The default is the staged tree. The helper rejects unresolved entries, prints
the tree ID and exports that tree to a private temporary directory. It uses clean
environments and synthetic databases, disables model calls and runs wheel builds
offline. Run it only on trusted code. The helper isolates test data but executes code with your user permissions.
Compare `git write-tree` to the tested ID before committing. After the merge,
verify the second parent and the committed tree. Keep the Core branch's upstream
pointer in AGENTS.md current.

## 4. Pin, build and rehearse

Update the bridge pin to the tested Core commit, verify the version, then run
Go vet, the race tests and a build. Use committed inputs for
`scripts/build-host-release.sh`. Run the bridge’s
[schema comparison](https://github.com/TakashiSasaki/mnemosyne/blob/mcp-bridge/docs/deployment.md#check-both-catalogs)
against the resulting release. Investigate any differences before updating
pins. Rebuild and repeat after a pin change.

Take a coordinated v2 snapshot with `mnemosyne.host_snapshot`. Restore it to a
new directory. Open that copy with the candidate using an isolated home, no
service credentials and disabled external providers. With all writers paused,
run the following from the Core worktree.

```bash
"$release/core/bin/python" -IB scripts/verify_host_upgrade.py "$snapshot" "$restored_data"
```

The verifier requires the installed fork and SQLite 3.37+. It opens trusted
stores read-only, checks file hashes, integrity, every physical row (including
vector and search backing tables), the revision digest and current key targets.
A previously absent nullable `source_mentions_json` column must be empty.
Review any other schema or row difference. Index additions alone do not change
the data. The check assumes a physical snapshot and a quiescent candidate.
Logical exports can rebuild physical tables and require their own round-trip
checks. Verify config and external blob storage separately.

## 5. Switch under maintenance

Pause scheduled writers and drain tool calls. Take a fresh snapshot, verify
its restore and keep the previous release and service configuration. Update
all service and maintenance interpreters together. Restart the backend and
bridge, then compare the snapshot with the active store before resuming writes.
Check the catalog, a read-only key lookup and history over each configured
transport. Restore timers and verify the next backup. If a comparison fails,
keep writes paused for diagnosis. Preserve newer writes before any rollback.

## Further reductions in fork changes

At the next upstream change to deletion, compare the sync, validation,
hygiene and explicit forget paths with a two-tier fixture. Move only behavior
shared by all four into a single hook. Retain separate tests for parent lifetime
and failures inside savepoints. Review upstream equivalents before carrying
forward local code. Track the number of files edited on both sides as well as
the conflicts Git reports.
