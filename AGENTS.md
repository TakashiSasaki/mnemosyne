# Mnemosyne 4.2.5 fork

The deployment branch is `fix/v4.0.0-kg-extraction-transactions` in `TakashiSasaki/mnemosyne`. The historical branch name identifies the original fork point. The integrated upstream is `mnemosyne-oss/mnemosyne` commit `35e8c484d5f9413adee66cfac93897e6cab59ca9` (package version 4.2.5). Keep fork work on the selected branch. Pushes to `upstream` and changes to the fork's `main` are outside this branch's workflow.

The fork contains knowledge-graph write and extraction transaction fixes, a NumPy packaging dependency, and a working-memory trim fix that cascades to gists and other children once their last parent is removed. The trim fix applies to future eviction during writes. Existing orphan records can still be counted with diagnostic tools.

A single extraction shares its result between the prose and graph accessors. All admitted triples, including superseded values, share a transaction or savepoint. If one insert fails, discard the entire set of relationships and preserve the enclosing memory write when possible. If SQLite also rolls back the enclosing transaction, propagate `_TriplesTransactionLost`. The retry budget covers acquiring the write lock up to three times. Never replay the body on a busy error.

## Use with the Go bridge

Start from [the deployment guide](https://github.com/TakashiSasaki/mnemosyne/blob/mcp-bridge/docs/deployment.md) on this repository's `mcp-bridge` branch. The `mcp-bridge-openai-compat-proxy` branch contains the OpenAI Chat Completions proxy and its runbook. The bridge can serve the published backend or this fork through the same MCP endpoint. Review the source revision, SQLite state, and release identity when changing backends.

- The backend runs `python -m mnemosyne.cli mcp --transport streamable-http --host 127.0.0.1 --port 8797`. The Go bridge listens at `127.0.0.1:8787` and is the client-facing MCP endpoint.
- With GPT-6 Luna, start the compatibility proxy on `127.0.0.1:8798` before the backend. Set `MNEMOSYNE_LLM_BASE_URL=http://127.0.0.1:8798/v1`, `MNEMOSYNE_LLM_MODEL=gpt-6-luna`, and the explicit `MNEMOSYNE_LLM_API_KEY`. Leave `llm_base_url` empty in `config.yaml` when selecting this URL through the environment. A nonempty YAML value takes precedence in 4.2.5. The proxy translates the Chat Completions request. Embeddings still use their configured provider directly. For `text-embedding-3-small`, define dimension 1536 and configure `MNEMOSYNE_EMBEDDING_MAX_BYTES=8191` and `MNEMOSYNE_EMBEDDING_CHUNK_DOCUMENTS=true` for long inputs.
- Start the bridge after the backend. A managed Secure MCP Tunnel client starts after the bridge and waits for HTTP 200 from the bridge's `/healthz`. The bridge runbook covers enabling the units and user linger for reboot persistence.

## Build a separate fork environment

For a staged install, export the selected Git commit, give the package its source revision, and install it into a fresh environment. Run from the fork checkout with Python 3.12, `uv`, and Git installed.

```bash
mnemo_revision=$(git rev-parse --verify HEAD)
mnemo_short_revision=$(git rev-parse --short=12 "$mnemo_revision")
mnemo_stage=$(mktemp -d)
mnemo_fork_venv="$HOME/.local/share/mnemosyne/venv-$mnemo_short_revision"

git archive "$mnemo_revision" | tar -x -C "$mnemo_stage"
sed -i "s/^__version__ = \"4\.2\.5\"$/__version__ = \"4.2.5+local.$mnemo_short_revision\"/" \
  "$mnemo_stage/mnemosyne/__init__.py"
uv venv --python python3.12 "$mnemo_fork_venv"
uv pip install --python "$mnemo_fork_venv/bin/python" \
  "${mnemo_stage}[mcp,test]" 'mcp==2.3.0' 'sqlite-vec==0.1.9'

"$mnemo_fork_venv/bin/python" -I -c 'from importlib.metadata import version; print(version("mnemosyne-memory"))'
```

The displayed package version should be `4.2.5+local.<short revision>`. The Go bridge reports its own Git identity. Set `MNEMOSYNE_UPSTREAM_PYTHON` to the absolute fork interpreter path in the backend's environment file when selecting the tested fork. Verify this version in the running MCP service as well.

## Test before switching a backend

Follow the [upstream integration guide](docs/host-upstream.md) for a merge preview, staged regression suite and full-store comparison.

Exercise the KG write and trim regressions from the fork checkout with isolated stores. This subset uses deterministic test inputs.

```bash
mnemo_test_dir=$(mktemp -d)
HERMES_HOME="$mnemo_test_dir" \
  MNEMOSYNE_HOME="$mnemo_test_dir" \
  MNEMOSYNE_DATA_DIR="$mnemo_test_dir/data" \
  MNEMOSYNE_DB_PATH="$mnemo_test_dir/data/mnemosyne.db" \
  MNEMOSYNE_SHARED_DB_PATH="$mnemo_test_dir/data/shared/mnemosyne.db" \
  MNEMOSYNE_BACKUP_DIR="$mnemo_test_dir/backups" \
  MNEMOSYNE_NO_EMBEDDINGS=1 MNEMOSYNE_LLM_ENABLED=false \
  "$mnemo_fork_venv/bin/python" -m pytest -q \
    tests/test_kg_extraction_transactions.py tests/test_trim_working_vectors.py \
    tests/test_forget_gist_cascade.py tests/test_embeddings_fk_migration.py
```

For an existing installation, pause writes and take a consistent backup of the default store (including shared_revisions), named banks, shared store, and a separate key database only for legacy installations before switching. Use a disposable copy for a candidate launch, then verify MCP discovery, synthetic writes and recall, and both configured API routes. Confirm the current embedding model and dimension before opening an existing store. The upstream guidance covers dimension mismatches and reindexing. [v4.0 migration](docs/migration-4.0.md)

Opening a 4.0 database with 4.2.5 migrates CJK full-text triggers. Every direct writer must register `cjk_bigram`. Update all writers and maintenance tools together, reopen every bank, then restart the Go bridge after the backend because the tool catalog changed. Verify `initialize`, `tools/list`, search, shared-key reads and a snapshot restore before admitting writes. A downgrade would require a matching pre-migration data set and reconciliation of any later writes. See [upstream migration guidance](UPDATING.md).
