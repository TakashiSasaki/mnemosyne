package bridge

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	coreSharedGet      = "mnemosyne_host_shared_get"
	coreSharedRemember = "mnemosyne_host_shared_remember"
)

// callCoreShared invokes one private operation. A missing capability, transport
// error or ambiguous result must never cause a retry through another store.
func (b *Bridge) callCoreShared(ctx context.Context, tool string, args map[string]any, meta mcp.Meta,
	formatWrite func(map[string]any, string, string) map[string]any,
) (*mcp.CallToolResult, string, error) {
	write := formatWrite != nil
	target := coreSharedGet
	if write {
		target = coreSharedRemember
	}
	key := args["key"].(string)
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, "rpc_error", err
	}
	outcome := "rpc_error"
	var size int
	res, early, err := b.invokeBackendToolRaw(ctx, target, raw, meta, &outcome, &size)
	if tracker := callTrackerFromContext(ctx); tracker != nil {
		tracker.setPrimaryBytes(size)
	}
	if err != nil || early != nil {
		return early, outcome, err
	}

	unknown := func() (*mcp.CallToolResult, string, error) {
		return structuredRejectionResult(tool, "error", "BACKEND_OUTCOME_UNKNOWN", "",
			"backend returned an ambiguous or malformed shared key response", write, nil), "tool_error", nil
	}
	payload, structured, ok := decodeVerifiedToolPayloadWithStruct(res)
	if !ok || (structured != nil && !jsonValuesEqual(payload, structured)) {
		return unknown()
	}
	if bank, present := payload["bank"]; present && bank != "default" {
		return unknown()
	}
	if returnedKey, present := payload["key"]; present && returnedKey != key {
		return unknown()
	}
	if _, failed := payload["error_code"]; failed {
		if rejection := coreSharedRejection(tool, key, payload, write); rejection != nil {
			return rejection, "tool_error", nil
		}
		return unknown()
	}

	if write {
		v := validateSharedWriteResult(res, true)
		if rejection := sharedWriteRejectionResult(tool, v); rejection != nil {
			return rejection, "tool_error", nil
		}
		revision, _ := payload["revision_status"].(string)
		version, present, valid := strictJSONInt(payload, "version")
		if payload["key"] != key || payload["bank"] != "default" || !present || !valid || version < 1 ||
			(revision != "created" && revision != "updated" && revision != "unchanged") {
			return unknown()
		}
		out := map[string]any{"key": key, "version": version, "get_by_key_arguments": map[string]any{"key": key}}
		if revision == "updated" {
			previous, hasPrevious, valid := strictJSONInt(payload, "previous_version")
			id, hasID, idOK := strictJSONString(payload, "previous_memory_id")
			if version < 2 || !valid || !idOK || hasPrevious != hasID ||
				(hasID && (id == "" || previous < 1 || previous >= version)) {
				return unknown()
			}
			if hasID {
				out["previous_version"], out["previous_memory_id"] = previous, id
			}
		}
		return jsonToolResult(formatWrite(out, v.memoryID, revision), false), "ok", nil
	}

	if _, hasError := payload["error"]; res.IsError || hasError ||
		payload["key"] != key || payload["bank"] != "default" || payload["ok"] != true ||
		!validateCoreSharedRead(payload, args["include_history"].(bool), args["include_content"].(bool)) {
		return unknown()
	}
	return jsonToolResult(payload, false), "ok", nil
}

// Conflicts carry public revision details. Do not propagate exception text,
// cached content from diverged rows, or arbitrary backend diagnostics.
func coreSharedRejection(tool, key string, p map[string]any, write bool) *mcp.CallToolResult {
	if ok, exists := p["ok"]; exists && ok != false {
		return nil
	}
	if stored, exists := p["stored"]; exists && stored != false {
		return nil
	}
	code, _ := p["error_code"].(string)
	if p["status"] == "error" && code == "INVALID_ARGUMENT" {
		return structuredRejectionResult(tool, "error", code, "", "invalid shared key arguments", write, nil)
	}
	if p["status"] == "error" && ((write && code == "SHARED_STORE_ERROR") || (!write && code == "SHARED_READ_FAILED")) {
		return structuredRejectionResult(tool, "error", code, "", "shared key operation failed", write, nil)
	}
	if p["status"] != "conflict" || p["key"] != key ||
		(code != "STALE_SLOT_CONFLICT" && !(write && code == "VERSION_CONFLICT")) {
		return nil
	}
	version, present, valid := strictJSONInt(p, "current_version")
	if !present || !valid || version < 0 {
		return nil
	}
	extra := map[string]any{"key": key, "current_version": version, "current_memory_id": p["current_memory_id"]}
	if version > 0 {
		if id, _ := p["current_memory_id"].(string); id == "" {
			return nil
		}
	}
	field, _ := p["field"].(string)
	if field != "expected_version" && field != "expected_memory_id" {
		field = ""
	}
	for _, k := range []string{"expected_version", "expected_memory_id", "reason", "found", "bank", "store", "unified_to_default"} {
		if value, exists := p[k]; exists {
			extra[k] = value
		}
	}
	if code == "VERSION_CONFLICT" && p["reason"] == nil && p["found"] != false {
		for _, k := range []string{"current_kind", "current_body", "current_content", "current_updated_by"} {
			if value, ok := p[k].(string); ok {
				extra[k] = value
			}
		}
	}
	return structuredRejectionResult(tool, "conflict", code, field, "shared key revision conflict", write, extra)
}

func validateCoreSharedRead(p map[string]any, history, content bool) bool {
	if p["status"] == "not_found" {
		if p["found"] != false || p["memory"] != nil || p["history"] != nil ||
			p["content"] != nil || p["body"] != nil || p["metadata"] != nil {
			return false
		}
		if p["reason"] == "upstream_not_found" {
			version, _, _ := strictJSONInt(p, "current_version")
			id, _ := p["current_memory_id"].(string)
			return version > 0 && id != ""
		}
		return p["reason"] == "key_not_registered"
	}
	mem, ok := p["memory"].(map[string]any)
	id, _, idOK := strictJSONString(p, "memory_id")
	version, _, versionOK := strictJSONInt(p, "version")
	if p["status"] != "ok" || p["found"] != true || !ok || !idOK || id == "" ||
		!versionOK || version < 1 || mem["id"] != id || mem["key"] != p["key"] ||
		!jsonValuesEqual(mem["version"], p["version"]) || !validCoreBody(mem, content) {
		return false
	}
	if !history {
		_, hasHistory := p["history"]
		return !hasHistory
	}
	entries, ok := p["history"].([]any)
	if !ok {
		return false
	}
	for _, raw := range entries {
		entry, ok := raw.(map[string]any)
		if !ok || entry["key"] != p["key"] {
			return false
		}
		if entry["forgotten"] == true {
			if entry["body"] != nil || entry["content"] != nil || entry["metadata"] != nil {
				return false
			}
		} else if !validCoreBody(entry, content) {
			return false
		}
	}
	return true
}

func validCoreBody(m map[string]any, content bool) bool {
	prefix, hasPrefix := m["prefix"].(string)
	body, hasBody := m["body"].(string)
	raw, hasContent := m["content"]
	return hasPrefix && hasBody && hasContent == content && (!content || raw == prefix+body)
}
