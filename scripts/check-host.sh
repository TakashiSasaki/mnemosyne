#!/usr/bin/env bash
set -euo pipefail

write_probe=false
if [[ ${1:-} == --write-probe ]]; then
    write_probe=true
    shift
fi
if [[ $# -gt 1 || ${1:-} == --* ]]; then
    printf 'Usage: %s [--write-probe] [MCP_URL]\n' "$0" >&2
    exit 2
fi
url=${1:-http://127.0.0.1:8787/mcp}

rpc() {
    local method=$1 params=$2 tool=${3:-}
    local -a headers=(-H "Mcp-Method: $method")
    if [[ -n $tool ]]; then
        headers+=(-H "Mcp-Name: $tool")
    fi
    jq -nc --arg method "$method" --argjson params "$params" \
        '{jsonrpc:"2.0",id:1,method:$method,params:($params + {_meta:{
          "io.modelcontextprotocol/protocolVersion":"2026-07-28",
          "io.modelcontextprotocol/clientInfo":{name:"mnemosyne-host-check",version:"1"},
          "io.modelcontextprotocol/clientCapabilities":{} }})}' |
        curl --fail --silent --show-error --max-time 100 \
            -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" \
            -H "MCP-Protocol-Version: 2026-07-28" "${headers[@]}" --data-binary @- "$url" |
        jq -ce 'if .error then error(.error.message) else .result end'
}

call() {
    local tool=$1 args=${2:-'{}'} params
    params=$(jq -nc --arg tool "$tool" --argjson args "$args" '{name:$tool,arguments:$args}')
    rpc tools/call "$params" "$tool" |
        jq -ce --arg tool "$tool" '
            if .isError then error($tool + " returned an error")
            else .structuredContent // ([.content[] | select(.type=="text") | .text][0] | fromjson) end'
}

rpc server/discover '{}' | jq -e '{server: ._meta["io.modelcontextprotocol/serverInfo"]} | select(.server.version)'
rpc tools/list '{}' | jq -e '
    [.tools[].name] as $names
    | select((["mnemosyne_stats", "mnemosyne_shared_stats", "mnemosyne_recall", "mnemosyne_get"] - $names) == [])
    | {tools: ($names | length)}'
call mnemosyne_stats | jq -e '
    .stats | {working: .beam.working_memory.total, episodic: .beam.episodic_memory.total}
    | select(.working != null and .episodic != null)'
call mnemosyne_shared_stats | jq -e 'if .error then error("shared statistics failed") else {shared_stats: true} end'

if "$write_probe"; then
    marker="mnemosynebootstrap$(date +%s)$RANDOM"
    body="$marker verifies that this new Mnemosyne store can save and retrieve a maintenance note."
    id=$(call mnemosyne_remember "$(jq -nc --arg content "$body" '{content:$content,source:"host-check"}')" |
        jq -er 'select(.status=="stored") | .memory_id')
    call mnemosyne_recall "$(jq -nc --arg query "$marker" '{query:$query}')" |
        jq -e --arg id "$id" 'any(.results[]; .id==$id)' >/dev/null
    call mnemosyne_get "$(jq -nc --arg id "$id" '{memory_id:$id}')" |
        jq -e --arg text "$body" '.memory.content==$text' >/dev/null
    printf 'Synthetic write, search and exact retrieval passed. Memory ID %s\n' "$id"
fi
