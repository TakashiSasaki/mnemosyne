#!/usr/bin/env bash
set -euo pipefail
umask 077

if [[ $# -ne 1 || $1 != /* ]]; then
    printf 'Usage: %s NEW_ABSOLUTE_RELEASE_DIRECTORY\n' "$0" >&2
    exit 2
fi
release=$1
for program in git go uv tar sha256sum; do
    command -v "$program" >/dev/null || { printf 'Missing command: %s\n' "$program" >&2; exit 1; }
done
repo=$(git -C "$(dirname -- "${BASH_SOURCE[0]}")" rev-parse --show-toplevel)
bridge_revision=$(git -C "$repo" rev-parse --verify HEAD)
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
mkdir "$stage/bridge"
git -C "$repo" archive "$bridge_revision" | tar -x -C "$stage/bridge"
# Load the source pins belonging to the same bridge commit as the unit templates.
source "$stage/bridge/deploy/revisions.env"

export_source() {
    local url=$1 revision=$2 path=$3
    [[ $revision =~ ^[0-9a-f]{40}$ ]] || { echo "Expected a full source commit ID" >&2; return 1; }
    mkdir "$path"
    # Shared clones already hold the independent component histories. This
    # also permits testing a pinned merge before publishing the two branches.
    if git --no-replace-objects -C "$repo" cat-file -e "$revision^{commit}" 2>/dev/null; then
        test "$(git --no-replace-objects -C "$repo" rev-parse "$revision^{commit}")" = "$revision"
        git --no-replace-objects -C "$repo" archive "$revision" | tar -x -C "$path"
        return
    fi
    git -C "$path" init -q
    git -C "$path" fetch -q --no-tags --depth=1 "$url" "$revision"
    test "$(git -C "$path" rev-parse FETCH_HEAD)" = "$revision"
    git -C "$path" archive "$revision" | tar -x -C "$path"
}

# A staged venv contains absolute paths, so build in its final directory.
mkdir -p "$(dirname -- "$release")"
mkdir -- "$release"
mkdir "$release/bin" "$release/units" "$release/wheels"
export_source "$proxy_url" "$proxy_revision" "$stage/proxy"
export_source "$core_url" "$core_revision" "$stage/core"

build_go() {
    local component=$1 revision=$2 command=$3
    (
        cd "$stage/$component"
        CGO_ENABLED=0 go build -trimpath -buildvcs=false \
            -ldflags "-X main.sourceRevision=$revision -X main.sourceModified=false" \
            -o "$release/bin/$command" "./cmd/$command"
    )
    "$release/bin/$command" --version
}
build_go bridge "$bridge_revision" mnemosyne-mcp-bridge
build_go proxy "$proxy_revision" openai-compat-proxy

[[ $core_base =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "Invalid core base version" >&2; exit 1; }
core_init="$stage/core/mnemosyne/__init__.py"
grep -Fxq "__version__ = \"$core_base\"" "$core_init" || {
    printf 'Core %s does not declare the pinned version %s\n' "$core_revision" "$core_base" >&2
    exit 1
}
core_version="$core_base+local.${core_revision:0:12}"
sed -i "s/^__version__ = \"[0-9.]*\"$/__version__ = \"$core_version\"/" "$core_init"
grep -Fxq "__version__ = \"$core_version\"" "$core_init"
uv build --quiet --python python3.12 --wheel --out-dir "$release/wheels" "$stage/core"
uv venv --python python3.12 "$release/core"
uv pip install --python "$release/core/bin/python" -r "$stage/bridge/deploy/requirements-fork.txt" "$release"/wheels/*.whl
uv pip check --python "$release/core/bin/python"
"$release/core/bin/python" -I -m mnemosyne.cli --version | grep -Fx "Mnemosyne $core_version"
uv pip freeze --python "$release/core/bin/python" > "$release/python-installed.txt"

deploy="$stage/bridge/deploy"
install -m 755 "$stage/bridge/scripts/run-upstream.sh" "$release/bin/mnemosyne-run-upstream"
install -m 755 "$stage/bridge/scripts/check-host.sh" "$release/bin/mnemosyne-check-host"
install -m 644 "$deploy/mnemosyne-mcp-bridge.service" "$release/units/mnemosyne-mcp.service"
install -m 644 "$deploy/mnemosyne-mcp-upstream.service" "$deploy/mnemosyne-snapshot.service" \
    "$deploy/mnemosyne-snapshot.timer" "$deploy/mnemosyne-backfill.service" \
    "$deploy/mnemosyne-backfill.timer" "$release/units/"
# Keep the standalone proxy template on its own branch, with the same release
# pointer as the other units when building this bundle.
sed 's|%h/.local/bin/openai-compat-proxy |%h/.local/opt/mnemosyne-runtime/current/bin/openai-compat-proxy |' \
    "$stage/proxy/deploy/openai-compat-proxy.service" > "$release/units/openai-compat-proxy.service"
grep -Fq 'ExecStart=%h/.local/opt/mnemosyne-runtime/current/bin/openai-compat-proxy ' \
    "$release/units/openai-compat-proxy.service"
install -m 644 "$deploy/host.env.example" "$deploy/Caddyfile.example" "$release/"
printf 'bridge %s\nproxy %s\ncore %s\n' "$bridge_revision" "$proxy_revision" "$core_revision" > "$release/source-revisions"
(
    cd "$release"
    sha256sum bin/* wheels/*.whl units/* source-revisions python-installed.txt > SHA256SUMS
    sha256sum --quiet --check SHA256SUMS
)
printf 'Release ready: %s\n' "$release"
