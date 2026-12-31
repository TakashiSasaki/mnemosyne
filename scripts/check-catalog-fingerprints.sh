#!/bin/bash -p
# Compare a trusted build-host-release.sh bundle with this checkout's Go pins.
# Linux, Bash 4.3+, iproute2, util-linux, GNU coreutils, awk, curl and jq.
# Exit 0 for matching pins, 1 for drift and 2 for an unsuccessful check.
set -Eeuo pipefail
trap 'exit 2' ERR
umask 077
export PATH=/usr/bin:/bin

fail() {
    printf 'Catalog check: %s\n' "$*" >&2
    exit 2
}

[[ $# == 1 ]] || fail "usage: $0 RELEASE_DIRECTORY"
for cmd in awk curl jq ss setpriv setsid timeout; do
    command -v "$cmd" >/dev/null || fail "missing $cmd"
done
release=$(realpath -e -- "$1") || fail "release directory not found"
for exe in core/bin/python bin/mnemosyne-run-upstream bin/mnemosyne-mcp-bridge; do
    [[ -x $release/$exe && -f $release/$exe ]] || fail "missing executable $exe"
done
pins=$(realpath -e -- "$(dirname -- "${BASH_SOURCE[0]}")/../internal/bridge/catalog.go")
read_pin() {
    local value
    value=$(awk -F'"' -v name="$1" '$1 == "const " name " = " {print $2}' "$pins")
    [[ $value =~ ^[a-f0-9]{64}$ ]] || fail "missing, invalid or duplicate $1"
    printf '%s' "$value"
}
separate_pin=$(read_pin expectedCatalogFingerprint)
unified_pin=$(read_pin expectedCoreKeysFingerprint)

# Give each server its own process group. Bound shutdown even on a hung backend.
core_pid=
bridge_pid=
stop_servers() {
    local pid end
    for pid in "$bridge_pid" "$core_pid"; do
        [[ $pid ]] || continue
        kill -TERM -- "-$pid" 2>/dev/null || kill -TERM "$pid" 2>/dev/null || :
        end=$((SECONDS + 5))
        while kill -0 -- "-$pid" 2>/dev/null; do
            if (( SECONDS >= end )); then
                kill -KILL -- "-$pid" 2>/dev/null || :
                break
            fi
            sleep 0.1
        done
        wait "$pid" 2>/dev/null || :
    done
    bridge_pid=
    core_pid=
}
cleanup() {
    trap '' HUP INT TERM
    stop_servers
    cd /
    rm -r -- "$scratch"
}
scratch=$(mktemp -d /tmp/mnemosyne-catalog.XXXXXXXXXX)
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# Both programs bind port 0. Accept only one IPv4 loopback listener belonging
# to the child itself. Never guess a free port or probe a configured endpoint.
listener() {
    ss -H -4 -ltnp src 127.0.0.1 |
        awk -v pid="$1" 'index($0, ",pid=" pid ",fd=") {print $4}'
}
wait_listener() {
    # Keep the polling loop in this shell so signals interrupt startup promptly.
    local -n result=$3
    local pid=$1 end=$((SECONDS + 45)) address
    while kill -0 "$pid" 2>/dev/null && (( SECONDS < end )); do
        address=$(listener "$pid") || fail "cannot inspect listening sockets"
        if [[ $address =~ ^127\.0\.0\.1:[1-9][0-9]{0,4}$ ]]; then
            result=$address
            return
        fi
        sleep 0.1
    done
    fail "$2 failed to start on its own loopback socket"
}

drift=0
measure() {
    local mode=$1 expected=$2 unified=false key_flag=0 core bridge actual status=match
    local -a sandbox session=(setpriv --pdeathsig KILL setsid)
    local home="$scratch/$mode" data="$scratch/$mode/data"
    mkdir -p "$data/shared" "$home/tmp"
    cd "$home"
    if [[ $mode == unified ]]; then
        unified=true
        key_flag=1
    fi
    # Never source a host env file. Keep all writable paths and caches private.
    sandbox=(env -i PATH="$PATH" HOME="$home" TMPDIR="$home/tmp" LC_ALL=C.UTF-8
        MNEMOSYNE_STANDALONE=1 MNEMOSYNE_HOME="$home" MNEMOSYNE_DATA_DIR="$data"
        MNEMOSYNE_DB_PATH="$data/mnemosyne.db" MNEMOSYNE_SHARED_DB_PATH="$data/shared/mnemosyne.db"
        MNEMOSYNE_UPSTREAM_PYTHON="$release/core/bin/python" MNEMOSYNE_CORE_SHARED_KEYS="$key_flag"
        MNEMOSYNE_RECALL_CONTENT_CAP=100000 MNEMOSYNE_NO_EMBEDDINGS=true MNEMOSYNE_LLM_ENABLED=false)
    if [[ $mode == unified ]]; then
        "${sandbox[@]}" "${session[@]}" timeout --foreground -k 5s 45s setpriv --pdeathsig KILL \
            "$release/core/bin/python" -I -B -m mnemosyne.host_migrate_keys \
            --init-empty "$data" </dev/null >init.log 2>&1 &
        core_pid=$!
        wait "$core_pid" || fail "empty key store initialization failed"
        core_pid=
    fi

    "${sandbox[@]}" "${session[@]}" "$release/bin/mnemosyne-run-upstream" \
        --transport streamable-http --host 127.0.0.1 --port 0 </dev/null >core.log 2>&1 &
    core_pid=$!
    wait_listener "$core_pid" "$mode Core" core
    "${sandbox[@]}" "${session[@]}" "$release/bin/mnemosyne-mcp-bridge" \
        --listen 127.0.0.1:0 --backend-url "http://$core/mcp" --unify-shared-to-default="$unified" \
        --shared-db-path "$data/shared/mnemosyne.db" --shared-keys-db-path "$data/shared/bridge_shared_keys.db" \
        </dev/null >bridge.log 2>&1 &
    bridge_pid=$!
    wait_listener "$bridge_pid" "$mode bridge" bridge

    actual=$("${sandbox[@]}" curl -qfsS --noproxy '*' --max-time 5 "http://$bridge/healthz" |
        "${sandbox[@]}" jq -er --argjson unified "$unified" \
            'select(.ready == true and .core_shared_keys == $unified) | .catalog_fingerprint') ||
        fail "$mode bridge failed its readiness or mode check"
    [[ $actual =~ ^[a-f0-9]{64}$ ]] || fail "$mode returned an invalid fingerprint"
    [[ $(listener "$core_pid") == "$core" && $(listener "$bridge_pid") == "$bridge" ]] ||
        fail "$mode listener ownership changed"
    stop_servers
    if [[ $actual != "$expected" ]]; then
        drift=1
        status=mismatch
    fi
    printf '%s %s expected=%s observed=%s\n' "$mode" "$status" "$expected" "$actual"
}

measure separate "$separate_pin"
measure unified "$unified_pin"
exit "$drift"
