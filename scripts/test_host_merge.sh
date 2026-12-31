#!/usr/bin/env bash
# Run the fork regression suite against a trusted Git snapshot.
set -euo pipefail
umask 077

usage() {
    echo "Usage: PYTHON=/path/to/venv/bin/python $0 [--commit COMMIT]"
    echo "Default: test the index (git write-tree). Unstaged and untracked files are excluded."
    echo "PYTHON defaults to python3.12. Install test and wheel build dependencies beforehand."
}

if [[ $# == 1 && $1 == --help ]]; then
    usage
    exit 0
elif (( $# )) && [[ $# != 2 || $1 != --commit || -z $2 ]]; then
    usage >&2
    exit 2
fi

# Preserve the selected virtualenv's interpreter symlink when changing directory.
python=$(type -P -- "${PYTHON:-python3.12}") || {
    echo "Set PYTHON to an existing Python executable." >&2
    exit 2
}
[[ $python == /* ]] || python="$PWD/$python"
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
export GIT_NO_REPLACE_OBJECTS=1
unmerged=$(git ls-files --unmerged)
if [[ -n $unmerged ]]; then
    echo "Resolve all index conflicts before testing." >&2
    exit 1
fi
if (( $# )); then
    snapshot=$(git rev-parse --verify --end-of-options "$2^{commit}")
    echo "Testing commit $snapshot"
else
    snapshot=$(git write-tree)
    echo "Testing index tree $snapshot (unstaged and untracked files excluded)"
fi

work=$(mktemp -d -- "${TMPDIR:-/tmp}/mnemosyne-host-tests.XXXXXXXX")
work=$(cd "$work" && pwd -P)
trap 'rm -r -- "$work"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir "$work/src"
git archive --format=tar "$snapshot" | tar -x -C "$work/src"
cd "$work/src"
shopt -s failglob

run_group() {
    local home="$work/$1"
    echo "Running $1"
    shift
    mkdir -p "$home/data/shared"
    env -i HOME="$home" TMPDIR="$home" PATH="${python%/*}:/usr/bin:/bin" \
        PYTHONPATH="$PWD:$PWD/integrations/hermes/src" PYTHONDONTWRITEBYTECODE=1 \
        HERMES_HOME="$home" MNEMOSYNE_HOME="$home" MNEMOSYNE_DATA_DIR="$home/data" \
        MNEMOSYNE_DB_PATH="$home/data/mnemosyne.db" MNEMOSYNE_BACKUP_DIR="$home/backups" \
        MNEMOSYNE_SHARED_DB_PATH="$home/data/shared/mnemosyne.db" \
        MNEMOSYNE_NO_EMBEDDINGS=1 MNEMOSYNE_LLM_ENABLED=false \
        PIP_DISABLE_PIP_VERSION_CHECK=1 PIP_NO_INDEX=1 PIP_NO_BUILD_ISOLATION=0 \
        "$python" -B -m pytest -p no:cacheprovider -q -rs --tb=short --disable-warnings "$@"
}

run_group host \
    tests/test_{host*,kg_extraction_transactions,trim*,hygiene_delete_cascade,forget_gist_cascade}.py \
    tests/test_{issue_1556_forget_memory_validations,wm_age_retention,embeddings_fk_migration}.py \
    tests/test_{standalone_paths,fleet_conflict_census,embedding_api_numpy,embedding_local_caps}.py \
    tests/test_{embedding_prefixes,embedding_max_chars,embeddings_lazy_import,embedding_api_retry}.py

run_group core \
    tests/test_{mcp_server,instance_connections_1584,instance_release,vec_insert_type_from_ddl}.py \
    tests/test_{embeddings_concurrency,japanese_wm_recall,vec_knn_limit,polyphonic_duplicate_refill}.py \
    tests/test_{hermes_provider_parity,config_unreadable_write,fleet_exclusions,federation_drain}.py \
    tests/test_{enhanced_recall_cache,fts_rank_pass,optional_dependency_metadata,config_atomic_write_acl}.py \
    tests/test_{diagnostic_dry_run_default_bank,beam_wm_vec_dialog_exclusion,recall_explain}.py

run_group integrations \
    tests/test_{hermes_memory_provider_private_connection_1582,hermes_memory_provider_validation}.py \
    tests/test_{hermes_core_release_contract,hermes_cron_read_only,hermes_no_capture_contexts}.py \
    tests/test_{e8c_federation_handshake,issue_1527_question_extraction,memoria_extraction_context}.py \
    tests/test_{memoria_qualified_preferences,preference_reversal,remember_commit_count}.py \
    tests/test_{thread_local_connection_gc,direct_wrapper_atomicity_726,recovery_paths}.py \
    tests/test_consolidation_trust_provenance.py
