package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	AllowedSharedKinds    = []string{"meta", "preference", "correction", "identity"}
	AllowedVeracityValues = []string{"stated", "inferred", "tool", "imported", "unknown"}
	AllowedStoreValues    = []string{"private", "surface"}
)

func isAllowedString(val string, allowed []string) bool {
	for _, a := range allowed {
		if val == a {
			return true
		}
	}
	return false
}

func jsonToolResult(payload map[string]any, isError bool) *mcp.CallToolResult {
	encoded, _ := json.Marshal(payload)
	return &mcp.CallToolResult{
		IsError: isError,
		Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
	}
}

func structuredRejectionResult(toolName, status, errorCode, field, message string, isWrite bool, extra map[string]any) *mcp.CallToolResult {
	payload := map[string]any{}
	for k, v := range extra {
		payload[k] = v
	}
	payload["ok"] = false
	payload["status"] = status
	payload["error_code"] = errorCode
	payload["error"] = message
	payload["tool"] = toolName
	if isWrite {
		payload["stored"] = false
	}
	if field != "" {
		payload["field"] = field
	}
	return jsonToolResult(payload, true)
}

func buildSharedGetTool(lim behaviorLimits) *mcp.Tool {
	memIDDesc := "Shared surface memory ID (e.g. 'sf_...') returned by mnemosyne_shared_remember or mnemosyne_shared_recall."
	desc := "Retrieve a single cross-agent shared surface memory in one call by its memory_id (e.g. 'sf_...') or by its logical key. " +
		"Pure read with no side effects. Strictly isolated to the shared surface DB (never reads private tenant banks)."
	title := "Get Shared Surface Memory"
	if lim.UnifySharedToDefault {
		memIDDesc = "Memory ID in the unified 'default' bank (or legacy 'sf_...' ID)."
		desc = "Retrieve a single memory in one call by its logical 'key' (from mnemosyne_shared_remember) or by its memory_id from the unified 'default' bank. Pure read with no side effects."
		title = "Get Memory by Key or ID"
	}
	desc += ` Entry-point keys: "guide:mnemosyne:usage" (host memory guide) and "policy:canonical:registry" (CanonicalStore category registry and schemas). ` +
		`By default, keyed/shared responses return memory.body and memory.prefix while omitting memory.content (and history content) to avoid duplication; pass include_content=true if raw prefixed content is needed.`
	schema := json.RawMessage(fmt.Sprintf(`{
  "type": "object",
  "properties": {
    "memory_id": {
      "type": "string",
      "description": %q
    },
    "key": {
      "type": "string",
      "description": "Logical rule/skill key passed to mnemosyne_shared_remember(key=...) to fetch its current active revision in one call."
    },
    "include_history": {
      "type": "boolean",
      "default": false,
      "description": "If true, include superseded revisions when looking up a keyed memory."
    },
    "include_content": {
      "type": "boolean",
      "default": false,
      "description": "If true, include the raw prefixed content field in memory (and non-forgotten history entries). Defaults to false to avoid duplicating body."
    }
  }
}`, memIDDesc))
	readOnly := true
	openWorld := false
	return &mcp.Tool{
		Name:        "mnemosyne_shared_get",
		Description: desc,
		InputSchema: schema,
		Annotations: &mcp.ToolAnnotations{
			Title:         title,
			ReadOnlyHint:  readOnly,
			OpenWorldHint: &openWorld,
		},
	}
}

func adjustSharedRememberSchema(rawSchema *any) {
	raw, ok := (*rawSchema).(json.RawMessage)
	if !ok || len(raw) == 0 {
		return
	}
	var schema map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&schema); err != nil {
		return
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		props = map[string]any{}
		schema["properties"] = props
	}
	props["kind"] = map[string]any{
		"type":        "string",
		"enum":        AllowedSharedKinds,
		"default":     "meta",
		"description": "Shared surface category. Allowed values: 'meta' | 'preference' | 'correction' | 'identity'. Default 'meta'. (Note: 'tool' is a veracity value, not a kind.)",
	}
	props["veracity"] = map[string]any{
		"type":        "string",
		"enum":        AllowedVeracityValues,
		"default":     "unknown",
		"description": "Provenance confidence label. Allowed values: 'stated' | 'inferred' | 'tool' | 'imported' | 'unknown'. Default 'unknown'.",
	}
	if impProp, ok := props["importance"].(map[string]any); ok {
		impProp["minimum"] = 0.0
		impProp["maximum"] = 1.0
	} else {
		props["importance"] = map[string]any{
			"type":        "number",
			"minimum":     0.0,
			"maximum":     1.0,
			"default":     0.8,
			"description": "Importance 0.0-1.0. Default 0.8.",
		}
	}
	props["key"] = map[string]any{
		"type": "string",
		"description": "Optional stable logical key (e.g. 'skill:mnemosyne:workflow') for idempotent shared rule revisions. " +
			"Re-sending the same key + body is a no-op (revision_status='unchanged'); changing the body supersedes the prior entry in place (revision_status='updated') without leaving duplicates.",
	}
	props["expected_version"] = map[string]any{
		"type":        "integer",
		"minimum":     0,
		"description": "Optional optimistic concurrency guard (requires key). Pass 0 to require key creation, or N (>=1) to require updating from version N; returns error_code='VERSION_CONFLICT' if another agent already revised the key.",
	}
	props["expected_memory_id"] = map[string]any{
		"type":        "string",
		"description": "Optional optimistic concurrency guard (requires key). Require current active memory_id for key to match before updating; returns error_code='VERSION_CONFLICT' on mismatch.",
	}
	if updated, err := json.Marshal(schema); err == nil {
		*rawSchema = json.RawMessage(updated)
	}
}

func adjustRememberVeracitySchema(rawSchema *any) {
	raw, ok := (*rawSchema).(json.RawMessage)
	if !ok || len(raw) == 0 {
		return
	}
	var schema map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&schema); err != nil {
		return
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		if verProp, ok := props["veracity"].(map[string]any); ok {
			verProp["enum"] = AllowedVeracityValues
			verProp["description"] = "Confidence label. Allowed values: 'stated' | 'inferred' | 'tool' | 'imported' | 'unknown'. Default 'unknown'."
		}
	}
	if updated, err := json.Marshal(schema); err == nil {
		*rawSchema = json.RawMessage(updated)
	}
}

func adjustBatchSchema(rawSchema *any) {
	raw, ok := (*rawSchema).(json.RawMessage)
	if !ok || len(raw) == 0 {
		return
	}
	var schema map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&schema); err != nil {
		return
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		if opsProp, ok := props["operations"].(map[string]any); ok {
			if items, ok := opsProp["items"].(map[string]any); ok {
				if itemProps, ok := items["properties"].(map[string]any); ok {
					if verProp, ok := itemProps["veracity"].(map[string]any); ok {
						verProp["enum"] = AllowedVeracityValues
					}
					if metaProp, ok := itemProps["metadata"].(map[string]any); ok {
						metaProp["type"] = []string{"object", "array"}
						desc, _ := metaProp["description"].(string)
						if !strings.Contains(desc, "NOT embedded, FTS-indexed") {
							metaProp["description"] = strings.TrimSpace(desc + " " + metadataPayloadOnlyNote)
						}
					}
				}
			}
		}
	}
	if updated, err := json.Marshal(schema); err == nil {
		*rawSchema = json.RawMessage(updated)
	}
}

func adjustGetSchema(rawSchema *any, lim behaviorLimits) {
	raw, ok := (*rawSchema).(json.RawMessage)
	if !ok || len(raw) == 0 {
		return
	}
	var schema map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&schema); err != nil {
		return
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		props = map[string]any{}
		schema["properties"] = props
	}
	if lim.UnifySharedToDefault {
		props["store"] = map[string]any{
			"type":        "string",
			"enum":        AllowedStoreValues,
			"description": "Optional legacy store selector ('private' or 'surface'); on this server both route to the unified 'default' bank.",
		}
		props["key"] = map[string]any{
			"type":        "string",
			"description": "Logical key (from mnemosyne_shared_remember) to look up the active keyed revision.",
		}
		props["include_history"] = map[string]any{
			"type":        "boolean",
			"default":     false,
			"description": "Include superseded history when reading a keyed memory.",
		}
	} else {
		props["store"] = map[string]any{
			"type":        "string",
			"enum":        AllowedStoreValues,
			"description": "Target store: 'private' (tenant bank selectable via 'bank') or 'surface' (shared cross-agent surface DB). When omitted with no 'bank', 'sf_...' shared IDs automatically resolve against the shared surface store without exposing private memories.",
		}
		props["key"] = map[string]any{
			"type":        "string",
			"description": "Logical shared rule key (when reading from store='surface').",
		}
		props["include_history"] = map[string]any{
			"type":        "boolean",
			"default":     false,
			"description": "Include superseded history when reading a keyed shared surface memory.",
		}
		if bankProp, ok := props["bank"].(map[string]any); ok {
			desc, _ := bankProp["description"].(string)
			if !strings.Contains(desc, "'surface'") {
				bankProp["description"] = strings.TrimSpace(desc) + " Passing bank='surface' or bank='shared' also routes strictly to the shared surface store."
			}
		}
	}
	// Allow either memory_id or key when store='surface'.
	delete(schema, "required")
	if updated, err := json.Marshal(schema); err == nil {
		*rawSchema = json.RawMessage(updated)
	}
}

func parseStrictStringArg(args map[string]any, field string) (val string, present bool, validType bool) {
	raw, exists := args[field]
	if !exists || raw == nil {
		return "", false, true
	}
	s, ok := raw.(string)
	if !ok {
		return fmt.Sprintf("%v", raw), true, false
	}
	return s, true, true
}

func parseStrictBoolArg(args map[string]any, field string, def bool) (val bool, present bool, validType bool) {
	raw, exists := args[field]
	if !exists || raw == nil {
		return def, false, true
	}
	b, ok := raw.(bool)
	if !ok {
		return false, true, false
	}
	return b, true, true
}

func parseImportanceArg(args map[string]any, def float64) (float64, *mcp.CallToolResult, string) {
	raw, exists := args["importance"]
	if !exists || raw == nil {
		return def, nil, ""
	}
	var val float64
	switch n := raw.(type) {
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, nil, fmt.Sprintf("%v", raw)
		}
		val = f
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, nil, fmt.Sprintf("%v", raw)
		}
		val = n
	case int:
		val = float64(n)
	default:
		return 0, nil, fmt.Sprintf("%v", raw)
	}
	if val < 0.0 || val > 1.0 {
		return 0, nil, fmt.Sprintf("%v", raw)
	}
	return val, nil, ""
}

func parseExpectedVersionArg(args map[string]any) (*int, bool) {
	raw, exists := args["expected_version"]
	if !exists || raw == nil {
		return nil, true
	}
	switch n := raw.(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil || i < 0 {
			return nil, false
		}
		v := int(i)
		return &v, true
	case float64:
		if math.Trunc(n) != n || n < 0 {
			return nil, false
		}
		v := int(n)
		return &v, true
	case int:
		if n < 0 {
			return nil, false
		}
		v := n
		return &v, true
	default:
		return nil, false
	}
}

func validateSharedKey(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "key must not be empty or whitespace-only"
	}
	if utf8.RuneCountInString(trimmed) > 200 {
		return "", "key must be <= 200 characters"
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", "key must not contain control characters"
		}
	}
	return trimmed, ""
}

func decodeArgsObject(raw json.RawMessage) (map[string]any, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, true
	}
	var args map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&args); err != nil {
		return nil, false
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, true
}

// callSharedGet handles mnemosyne_shared_get (Priority 1 & Priority 3).
func (b *Bridge) callSharedGet(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	tracker, ctx, finish := b.beginToolCall(ctx, "mnemosyne_shared_get")
	defer finish()
	if err := rejectContinuations(req); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()

	args, ok := decodeArgsObject(req.Params.Arguments)
	if !ok {
		tracker.outcome = "rejected_precheck"
		return structuredRejectionResult("mnemosyne_shared_get", "error", "INVALID_JSON", "", "arguments must be a valid JSON object", false, nil), nil
	}

	memID, _, memIDOK := parseStrictStringArg(args, "memory_id")
	keyVal, _, keyOK := parseStrictStringArg(args, "key")
	if !memIDOK || !keyOK {
		tracker.outcome = "rejected_precheck"
		return structuredRejectionResult("mnemosyne_shared_get", "error", "INVALID_ARGUMENT", "memory_id", "memory_id and key must be strings", false, nil), nil
	}
	memID = strings.TrimSpace(memID)
	keyVal = strings.TrimSpace(keyVal)
	includeHistory, _ := args["include_history"].(bool)
	includeContent, _, includeContentOK := parseStrictBoolArg(args, "include_content", false)
	if !includeContentOK {
		tracker.outcome = "rejected_precheck"
		return structuredRejectionResult("mnemosyne_shared_get", "error", "INVALID_ARGUMENT", "include_content",
			"include_content must be a boolean", false, nil), nil
	}

	if memID == "" && keyVal == "" {
		tracker.outcome = "rejected_precheck"
		return structuredRejectionResult("mnemosyne_shared_get", "error", "INVALID_ARGUMENT", "memory_id",
			"either memory_id (e.g. 'sf_...') or key is required", false, nil), nil
	}

	if b.unifySharedToDefault && keyVal == "" {
		getArgs, _ := json.Marshal(map[string]any{"memory_id": memID, "bank": "default"})
		rawResp, callErr := b.backend.call(ctx, "tools/call", "mnemosyne_get", &mcp.CallToolParams{
			Name:      "mnemosyne_get",
			Arguments: json.RawMessage(getArgs),
			Meta:      legacyMeta(req.Params.Meta),
		})
		tracker.setPrimaryBytes(len(rawResp))
		if callErr != nil {
			oc := "rpc_error"
			res, hErr := b.handleBackendCallError(ctx, callErr, &oc)
			tracker.outcome = oc
			return res, hErr
		}
		res, decErr := b.decodeToolResult("mnemosyne_get", rawResp)
		if decErr != nil {
			tracker.outcome = "rpc_error"
			return nil, decErr
		}
		if res.IsError {
			tracker.outcome = "tool_error"
		} else {
			tracker.outcome = "ok"
		}
		return res, nil
	}

	if b.unifySharedToDefault && keyVal != "" {
		res, oc, err := b.callUnifiedGetByKey(ctx, "mnemosyne_shared_get", keyVal, includeHistory, includeContent, req.Params.Meta)
		if oc != "" {
			tracker.outcome = oc
		}
		return res, err
	}

	if b.sharedStore == nil {
		tracker.outcome = "tool_error"
		return structuredRejectionResult("mnemosyne_shared_get", "error", "SHARED_STORE_UNAVAILABLE", "",
			"shared surface store is not configured", false, nil), nil
	}

	if !b.unifySharedToDefault {
		b.ensureSharedDBDiscovered(ctx)
	}

	var (
		payload map[string]any
		err     error
	)
	if keyVal != "" {
		payload, err = b.sharedStore.getByKey(ctx, keyVal, includeHistory, includeContent)
	} else {
		payload, err = b.sharedStore.getByID(ctx, memID, includeHistory, includeContent)
	}
	if err != nil {
		tracker.outcome = "tool_error"
		return structuredRejectionResult("mnemosyne_shared_get", "error", "SHARED_READ_FAILED", "",
			"failed to read shared surface store", false, nil), nil
	}
	tracker.outcome = "ok"
	return jsonToolResult(payload, false), nil
}

// interceptGetIfShared handles shared-surface routing and argument validation for mnemosyne_get.
// Returns (nil, "", false, nil) when the call should proceed to the private tenant bank on the backend.
func (b *Bridge) interceptGetIfShared(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, string, bool, error) {
	args, ok := decodeArgsObject(req.Params.Arguments)
	if !ok {
		return structuredRejectionResult("mnemosyne_get", "error", "INVALID_JSON", "", "arguments must be a valid JSON object", false, nil), "rejected_precheck", true, nil
	}

	memID, _, memIDOK := parseStrictStringArg(args, "memory_id")
	keyVal, _, keyOK := parseStrictStringArg(args, "key")
	storeVal, storePresent, storeOK := parseStrictStringArg(args, "store")
	bankVal, _, bankOK := parseStrictStringArg(args, "bank")
	if !memIDOK || !keyOK || !storeOK || !bankOK {
		return structuredRejectionResult("mnemosyne_get", "error", "INVALID_ARGUMENT", "", "memory_id, key, store, and bank must be strings", false, nil), "rejected_precheck", true, nil
	}

	memID = strings.TrimSpace(memID)
	keyVal = strings.TrimSpace(keyVal)
	storeNorm := strings.ToLower(strings.TrimSpace(storeVal))
	bankTrim := strings.TrimSpace(bankVal)
	bankLower := strings.ToLower(bankTrim)
	includeHistory, _ := args["include_history"].(bool)

	if storePresent && storeNorm != "" && !isAllowedString(storeNorm, AllowedStoreValues) {
		return structuredRejectionResult("mnemosyne_get", "error", "INVALID_STORE", "store",
			fmt.Sprintf("invalid store %q: store must be one of: private, surface", storeVal), false, map[string]any{
				"received":       storeVal,
				"allowed_values": AllowedStoreValues,
			}), "rejected_precheck", true, nil
	}

	if memID == "" && keyVal == "" {
		return structuredRejectionResult("mnemosyne_get", "error", "INVALID_ARGUMENT", "memory_id",
			"memory_id is required (or pass key with store='surface')", false, nil), "rejected_precheck", true, nil
	}

	if keyVal != "" && storeNorm == "private" {
		return structuredRejectionResult("mnemosyne_get", "error", "INVALID_ARGUMENT", "key",
			"key lookup on mnemosyne_get is only supported for shared surface (store='surface'); for private canonical slots use mnemosyne_recall_canonical", false, nil), "rejected_precheck", true, nil
	}

	routeToSurface := false
	deprecatedBankAlias := false
	switch {
	case storeNorm == "surface":
		routeToSurface = true
	case storeNorm == "private":
		routeToSurface = false
	case bankLower == "surface" || bankLower == "shared":
		routeToSurface = true
		deprecatedBankAlias = true
	case b.unifySharedToDefault && bankLower == "default" && keyVal != "":
		routeToSurface = true
	case bankTrim == "" && keyVal != "":
		routeToSurface = true
	case bankTrim == "" && strings.HasPrefix(memID, "sf_"):
		routeToSurface = true
	}

	if !routeToSurface {
		return nil, "", false, nil
	}

	if b.unifySharedToDefault && keyVal == "" {
		getArgs, _ := json.Marshal(map[string]any{"memory_id": memID, "bank": "default"})
		rawResp, callErr := b.backend.call(ctx, "tools/call", "mnemosyne_get", &mcp.CallToolParams{
			Name:      "mnemosyne_get",
			Arguments: json.RawMessage(getArgs),
			Meta:      legacyMeta(req.Params.Meta),
		})
		if tracker := callTrackerFromContext(ctx); tracker != nil {
			tracker.setPrimaryBytes(len(rawResp))
		}
		if callErr != nil {
			oc := "rpc_error"
			res, hErr := b.handleBackendCallError(ctx, callErr, &oc)
			return res, oc, true, hErr
		}
		res, decErr := b.decodeToolResult("mnemosyne_get", rawResp)
		if decErr != nil {
			return nil, "rpc_error", true, decErr
		}
		oc := "ok"
		if res.IsError {
			oc = "tool_error"
		}
		return res, oc, true, nil
	}

	if b.unifySharedToDefault && keyVal != "" {
		res, oc, err := b.callUnifiedGetByKey(ctx, "mnemosyne_get", keyVal, includeHistory, true, req.Params.Meta)
		if err == nil && res != nil && !res.IsError && deprecatedBankAlias && len(res.Content) == 1 {
			if tc, ok := res.Content[0].(*mcp.TextContent); ok {
				if payload, ok := decodeSingleJSONObjectBytes([]byte(tc.Text)); ok {
					payload["deprecated_alias"] = fmt.Sprintf("bank=%q was routed to the unified default bank; prefer mnemosyne_shared_get or store='surface'.", bankTrim)
					res = jsonToolResult(payload, false)
				}
			}
		}
		return res, oc, true, err
	}

	if b.sharedStore == nil {
		return structuredRejectionResult("mnemosyne_get", "error", "SHARED_STORE_UNAVAILABLE", "",
			"shared surface store is not configured", false, nil), "tool_error", true, nil
	}

	if !b.unifySharedToDefault {
		b.ensureSharedDBDiscovered(ctx)
	}

	var (
		payload map[string]any
		err     error
	)
	if keyVal != "" {
		payload, err = b.sharedStore.getByKey(ctx, keyVal, includeHistory, true)
	} else {
		payload, err = b.sharedStore.getByID(ctx, memID, includeHistory, true)
	}
	if err != nil {
		return structuredRejectionResult("mnemosyne_get", "error", "SHARED_READ_FAILED", "",
			"failed to read shared surface store", false, nil), "tool_error", true, nil
	}
	if deprecatedBankAlias {
		payload["deprecated_alias"] = fmt.Sprintf("bank=%q was routed to the shared surface store; prefer mnemosyne_shared_get or store='surface'.", bankTrim)
	}
	return jsonToolResult(payload, false), "ok", true, nil
}

func (b *Bridge) ensureSharedDBDiscovered(ctx context.Context) {
	if b == nil || b.unifySharedToDefault || b.sharedStore == nil || b.sharedStore.getSharedDBPath() != "" || !b.hasSharedStatsTool || b.backend == nil {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := b.backend.call(probeCtx, "tools/call", "mnemosyne_shared_stats", &mcp.CallToolParams{
		Name:      "mnemosyne_shared_stats",
		Arguments: json.RawMessage(`{}`),
	})
	if err != nil {
		return
	}
	res, err := b.decodeToolResult("mnemosyne_shared_stats", raw)
	if err != nil || res.IsError || len(res.Content) != 1 {
		return
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return
	}
	var payload map[string]any
	if json.Unmarshal([]byte(tc.Text), &payload) == nil {
		if dbPath, _ := payload["shared_db"].(string); dbPath != "" {
			b.sharedStore.setSharedDBPathIfEmpty(dbPath)
		}
	}
}

func (b *Bridge) callUpstreamSharedForget(ctx context.Context, memoryID string) {
	if b == nil || b.backend == nil || strings.TrimSpace(memoryID) == "" {
		return
	}
	if b.unifySharedToDefault {
		forgetArgs, _ := json.Marshal(map[string]any{"memory_id": memoryID, "bank": "default"})
		_, _ = b.backend.call(ctx, "tools/call", "mnemosyne_forget", &mcp.CallToolParams{
			Name:      "mnemosyne_forget",
			Arguments: json.RawMessage(forgetArgs),
		})
		return
	}
	if !b.hasSharedForgetTool {
		return
	}
	forgetArgs, _ := json.Marshal(map[string]any{"memory_id": memoryID})
	_, _ = b.backend.call(ctx, "tools/call", "mnemosyne_shared_forget", &mcp.CallToolParams{
		Name:      "mnemosyne_shared_forget",
		Arguments: json.RawMessage(forgetArgs),
	})
}

func (b *Bridge) invokeBackendToolRaw(ctx context.Context, targetTool string, processedArgs json.RawMessage, meta mcp.Meta, outcome *string, responseBytes *int) (*mcp.CallToolResult, *mcp.CallToolResult, error) {
	raw, err := b.backend.call(ctx, "tools/call", targetTool, &mcp.CallToolParams{
		Name: targetTool, Arguments: processedArgs, Meta: legacyMeta(meta),
	})
	*responseBytes = len(raw)
	if err != nil {
		res, hErr := b.handleBackendCallError(ctx, err, outcome)
		return nil, res, hErr
	}
	result, err := b.decodeToolResult(targetTool, raw)
	if err != nil {
		return nil, nil, err
	}
	return result, nil, nil
}

func (b *Bridge) callBackendToolRaw(ctx context.Context, targetTool string, rawArgs json.RawMessage, callerAgent string, meta mcp.Meta, outcome *string, responseBytes *int) (*mcp.CallToolResult, json.RawMessage, preprocessState, *mcp.CallToolResult, error) {
	processedArgs, preState, shortCircuitResult := preprocessToolCall(targetTool, rawArgs, callerAgent, b.limits())
	if shortCircuitResult != nil {
		*outcome = "rejected_precheck"
		return nil, processedArgs, preState, shortCircuitResult, nil
	}
	result, earlyRes, err := b.invokeBackendToolRaw(ctx, targetTool, processedArgs, meta, outcome, responseBytes)
	return result, processedArgs, preState, earlyRes, err
}

func (b *Bridge) finalizeBackendToolResult(ctx context.Context, targetTool string, processedArgs json.RawMessage, preState preprocessState, result *mcp.CallToolResult, outcome *string) *mcp.CallToolResult {
	postprocessToolCall(ctx, b, targetTool, processedArgs, preState, result)
	*outcome = "ok"
	if result.IsError {
		*outcome = "tool_error"
	}
	return result
}

func (b *Bridge) callUnifiedSharedForward(ctx context.Context, req *mcp.CallToolRequest, targetTool, callerAgent string, outcome *string, responseBytes *int) (*mcp.CallToolResult, error) {
	args, ok := decodeArgsObject(req.Params.Arguments)
	if !ok {
		*outcome = "rejected_precheck"
		return structuredRejectionResult(req.Params.Name, "error", "INVALID_JSON", "", "arguments must be a valid JSON object", false, nil), nil
	}
	args["bank"] = "default"
	rawArgs, _ := json.Marshal(args)

	result, processedArgs, preState, earlyRes, err := b.callBackendToolRaw(ctx, targetTool, rawArgs, callerAgent, req.Params.Meta, outcome, responseBytes)
	if earlyRes != nil || err != nil {
		return earlyRes, err
	}
	return b.finalizeBackendToolResult(ctx, targetTool, processedArgs, preState, result, outcome), nil
}

// executeSharedRemember handles mnemosyne_shared_remember with full Priority 2 validation
// and Priority 3 idempotent keyed revisions + optimistic concurrency detection.
func (b *Bridge) executeSharedRemember(ctx context.Context, req *mcp.CallToolRequest, callerAgent string, responseBytes *int) (*mcp.CallToolResult, string, error) {
	const toolName = "mnemosyne_shared_remember"
	lim := b.limits()

	args, ok := decodeArgsObject(req.Params.Arguments)
	if !ok {
		return structuredRejectionResult(toolName, "error", "INVALID_JSON", "", "arguments must be a valid JSON object", true, nil), "rejected_precheck", nil
	}

	// 1. Validate content
	rawContent, contentPresent, contentOK := parseStrictStringArg(args, "content")
	if !contentOK {
		return structuredRejectionResult(toolName, "error", "INVALID_CONTENT", "content", "content must be a string", true, nil), "rejected_precheck", nil
	}
	trimmed := strings.TrimSpace(rawContent)
	if !contentPresent || trimmed == "" {
		return structuredRejectionResult(toolName, "error", "CONTENT_REQUIRED", "content", "content is required and must not be empty", true, nil), "rejected_precheck", nil
	}
	if strings.HasPrefix(trimmed, "[USER]") || strings.HasPrefix(trimmed, "[ASSISTANT]") {
		return structuredRejectionResult(toolName, "error", "RAW_CONVERSATION_NOT_ALLOWED", "content",
			"raw conversation content ([USER]/[ASSISTANT]) is not allowed in shared memory", true, nil), "rejected_precheck", nil
	}

	// 2. Validate kind
	rawKind, kindPresent, kindOK := parseStrictStringArg(args, "kind")
	if !kindOK {
		return structuredRejectionResult(toolName, "error", "INVALID_KIND", "kind",
			fmt.Sprintf("invalid kind %q: kind must be one of: %s", rawKind, strings.Join(AllowedSharedKinds, ", ")),
			true, map[string]any{"received": rawKind, "allowed_values": AllowedSharedKinds}), "rejected_precheck", nil
	}
	kind := strings.ToLower(strings.TrimSpace(rawKind))
	if !kindPresent || kind == "" {
		kind = "meta"
	} else if !isAllowedString(kind, AllowedSharedKinds) {
		extra := map[string]any{
			"received":       rawKind,
			"allowed_values": AllowedSharedKinds,
		}
		if isAllowedString(kind, AllowedVeracityValues) {
			extra["hint"] = fmt.Sprintf("%q is a valid value for 'veracity', not 'kind'. Pass kind='meta' (or 'preference'|'correction'|'identity') and veracity=%q.", rawKind, kind)
		}
		return structuredRejectionResult(toolName, "error", "INVALID_KIND", "kind",
			fmt.Sprintf("invalid kind %q: kind must be one of: %s", rawKind, strings.Join(AllowedSharedKinds, ", ")),
			true, extra), "rejected_precheck", nil
	}

	// 3. Validate veracity
	rawVeracity, verPresent, verOK := parseStrictStringArg(args, "veracity")
	if !verOK {
		return structuredRejectionResult(toolName, "error", "INVALID_VERACITY", "veracity",
			fmt.Sprintf("invalid veracity %q: veracity must be one of: %s", rawVeracity, strings.Join(AllowedVeracityValues, ", ")),
			true, map[string]any{"received": rawVeracity, "allowed_values": AllowedVeracityValues}), "rejected_precheck", nil
	}
	veracity := strings.ToLower(strings.TrimSpace(rawVeracity))
	if !verPresent || veracity == "" {
		veracity = "unknown"
	} else if !isAllowedString(veracity, AllowedVeracityValues) {
		return structuredRejectionResult(toolName, "error", "INVALID_VERACITY", "veracity",
			fmt.Sprintf("invalid veracity %q: veracity must be one of: %s", rawVeracity, strings.Join(AllowedVeracityValues, ", ")),
			true, map[string]any{"received": rawVeracity, "allowed_values": AllowedVeracityValues}), "rejected_precheck", nil
	}

	// 4. Validate importance
	importance, _, badImp := parseImportanceArg(args, 0.8)
	if badImp != "" {
		return structuredRejectionResult(toolName, "error", "INVALID_IMPORTANCE", "importance",
			fmt.Sprintf("invalid importance %q: importance must be a number between 0.0 and 1.0", badImp),
			true, map[string]any{"received": badImp, "minimum": 0.0, "maximum": 1.0}), "rejected_precheck", nil
	}

	// 5. Validate key & concurrency guards
	rawKey, keyPresent, keyOK := parseStrictStringArg(args, "key")
	if !keyOK {
		return structuredRejectionResult(toolName, "error", "INVALID_KEY", "key", "key must be a string", true, nil), "rejected_precheck", nil
	}
	var key string
	if keyPresent && rawKey != "" {
		var keyErr string
		key, keyErr = validateSharedKey(rawKey)
		if keyErr != "" {
			return structuredRejectionResult(toolName, "error", "INVALID_KEY", "key", keyErr, true, map[string]any{"received": rawKey}), "rejected_precheck", nil
		}
	} else if keyPresent && rawKey == "" {
		// Explicit empty string key="" is rejected if concurrency guards are present, otherwise treated as omitted?
		// Rejecting explicit whitespace-only is handled above; treat explicit "" with concurrency guards below.
	}

	expectedVer, verArgOK := parseExpectedVersionArg(args)
	if !verArgOK {
		return structuredRejectionResult(toolName, "error", "INVALID_EXPECTED_VERSION", "expected_version",
			"expected_version must be an integer >= 0", true, map[string]any{"received": args["expected_version"]}), "rejected_precheck", nil
	}
	expectedMemID, _, expMemOK := parseStrictStringArg(args, "expected_memory_id")
	if !expMemOK {
		return structuredRejectionResult(toolName, "error", "INVALID_ARGUMENT", "expected_memory_id",
			"expected_memory_id must be a string", true, nil), "rejected_precheck", nil
	}
	expectedMemID = strings.TrimSpace(expectedMemID)

	if key == "" && (expectedVer != nil || expectedMemID != "") {
		return structuredRejectionResult(toolName, "error", "KEY_REQUIRED_FOR_CONCURRENCY", "key",
			"key is required when expected_version or expected_memory_id is specified", true, nil), "rejected_precheck", nil
	}

	// 6. Validate write length limit
	surfaceContent := computeSurfaceContent(trimmed, kind)
	inputLen := utf8.RuneCountInString(trimmed)
	effectiveLen := utf8.RuneCountInString(surfaceContent)
	prefixOverhead := effectiveLen - inputLen
	if prefixOverhead < 0 {
		prefixOverhead = 0
	}
	if lim.MaxSharedWriteChars > 0 && effectiveLen > lim.MaxSharedWriteChars {
		maxBodyLen := lim.MaxSharedWriteChars - prefixOverhead
		if maxBodyLen < 0 {
			maxBodyLen = 0
		}
		res := rejectTooLongResult(
			toolName, "content", inputLen, effectiveLen, lim.MaxSharedWriteChars, maxBodyLen,
			fmt.Sprintf("content exceeds the %d-character shared_remember write limit (input_length=%d, effective_length=%d including 'Surface %s: ' prefix, max_body_length=%d). Please split this note into compact shared memories of <= %d effective characters each.",
				lim.MaxSharedWriteChars, inputLen, effectiveLen, kind, maxBodyLen, lim.MaxSharedWriteChars),
		)
		return res, "rejected_precheck", nil
	}

	// 7. Normalize metadata & author attribution
	var footerAuthor string
	hasWrittenByFooter := false
	if m := writtenByRe.FindStringSubmatch(rawContent); len(m) > 1 {
		hasWrittenByFooter = true
		footerAuthor = normalizeAgentName(m[1])
	}
	var updatedByFooter string
	if m := updatedByRe.FindStringSubmatch(rawContent); len(m) > 1 {
		updatedByFooter = normalizeAgentName(m[1])
	}

	metaObj, metaNormalized := normalizeMetadataValue(args["metadata"])
	author := resolveAuthor(args, metaObj, footerAuthor, callerAgent)
	if author != "" {
		if _, exists := metaObj["written_by"]; !exists {
			metaObj["written_by"] = author
		}
	}
	if veracity != "unknown" {
		metaObj["surface_veracity"] = veracity
	}

	if !b.unifySharedToDefault {
		b.ensureSharedDBDiscovered(ctx)
	}

	// Helper to format standard success payload fields
	buildSuccessPayload := func(base map[string]any, memID, revStatus string) map[string]any {
		preview, _ := base["content_preview"].(string)
		if preview == "" {
			runes := []rune(surfaceContent)
			if len(runes) > sharedRememberPreviewCap {
				preview = string(runes[:sharedRememberPreviewCap])
			} else {
				preview = surfaceContent
			}
			base["content_preview"] = preview
		}
		base["ok"] = true
		base["stored"] = true
		base["status"] = "stored_shared"
		base["revision_status"] = revStatus
		base["memory_id"] = memID
		base["kind"] = kind
		base["veracity"] = veracity
		if b.unifySharedToDefault {
			base["store"] = "default"
			base["bank"] = "default"
			base["unified_to_default"] = true
			base["get_arguments"] = map[string]any{"memory_id": memID, "bank": "default"}
		} else {
			base["store"] = "surface"
			base["get_arguments"] = map[string]any{"memory_id": memID}
		}
		base["get_tool"] = "mnemosyne_shared_get"
		base["input_length"] = inputLen
		base["stored_length"] = effectiveLen
		base["preview_length"] = utf8.RuneCountInString(preview)
		base["recall_cap"] = lim.RecallCap
		if lim.MaxSharedWriteChars > 0 {
			base["max_write_chars"] = lim.MaxSharedWriteChars
		}
		base["truncated"] = effectiveLen > lim.RecallCap
		base["preview_truncated"] = effectiveLen > sharedRememberPreviewCap
		base["stored_content"] = surfaceContent
		base["content_has_written_by_footer"] = hasWrittenByFooter
		if author != "" {
			base["attributed_to"] = author
		}
		if metaNormalized {
			base["metadata_normalized"] = true
		}
		if b.sharedStore != nil {
			if sharedDB := b.sharedStore.getSharedDBPath(); sharedDB != "" && base["shared_db"] == nil {
				base["shared_db"] = sharedDB
			}
		}
		return base
	}

	// 8A. Keyless path (legacy / ad-hoc shared notes)
	if key == "" {
		existedBefore := false
		if !b.unifySharedToDefault && b.sharedStore != nil {
			if ex, hasDB := b.sharedStore.hasActiveSurfaceContent(ctx, surfaceContent); hasDB && ex {
				existedBefore = true
			}
		}
		upstreamTool := toolName
		upstreamArgs := map[string]any{
			"content":    rawContent,
			"kind":       kind,
			"importance": importance,
			"veracity":   veracity,
			"metadata":   metaObj,
		}
		if b.unifySharedToDefault {
			upstreamTool = "mnemosyne_remember"
			upstreamArgs = map[string]any{
				"bank":       "default",
				"content":    surfaceContent,
				"source":     "surface_manual",
				"importance": importance,
				"veracity":   veracity,
				"scope":      "global",
				"metadata":   metaObj,
			}
		}
		encodedArgs, _ := json.Marshal(upstreamArgs)
		rawResp, err := b.backend.call(ctx, "tools/call", upstreamTool, &mcp.CallToolParams{
			Name: upstreamTool, Arguments: json.RawMessage(encodedArgs), Meta: legacyMeta(req.Params.Meta),
		})
		*responseBytes = len(rawResp)
		if err != nil {
			outcome := "rpc_error"
			res, hErr := b.handleBackendCallError(ctx, err, &outcome)
			return res, outcome, hErr
		}
		res, err := b.decodeToolResult(upstreamTool, rawResp)
		if err != nil {
			return nil, "rpc_error", err
		}
		v := validateSharedWriteResult(res, b.unifySharedToDefault)
		if rejection := sharedWriteRejectionResult(toolName, v); rejection != nil {
			return rejection, "tool_error", nil
		}
		if !b.unifySharedToDefault && v.sharedDB != "" && b.sharedStore != nil {
			b.sharedStore.setSharedDBPathIfEmpty(v.sharedDB)
		}
		revStatus := "created"
		if existedBefore {
			revStatus = "unchanged"
		}
		buildSuccessPayload(v.payload, v.memoryID, revStatus)
		return jsonToolResult(v.payload, false), "ok", nil
	}

	// 8B. The unified Core owns the version, CAS checks and retirement. One
	// call covers the complete mutation, including an idempotent no-op.
	updatedBy := author
	if updatedByFooter != "" {
		updatedBy = updatedByFooter
	}
	if b.coreSharedKeys {
		delete(metaObj, "shared_key")
		delete(metaObj, "shared_version")
		coreArgs := map[string]any{
			"key": key, "content": surfaceContent, "body": trimmed, "kind": kind,
			"importance": importance, "veracity": veracity, "metadata": metaObj,
			"author": author, "updated_by": updatedBy,
		}
		if expectedVer != nil {
			coreArgs["expected_version"] = *expectedVer
		}
		if expectedMemID != "" {
			coreArgs["expected_memory_id"] = expectedMemID
		}
		return b.callCoreShared(ctx, toolName, coreArgs, req.Params.Meta, buildSuccessPayload)
	}

	// 8C. Legacy keyed path with a bridge-managed key store.
	if b.sharedStore == nil {
		return structuredRejectionResult(toolName, "error", "SHARED_STORE_UNAVAILABLE", "",
			"shared surface store is not configured", true, nil), "tool_error", nil
	}

	b.sharedStore.mu.Lock()
	defer b.sharedStore.mu.Unlock()

	slot, err := b.sharedStore.getSlotByKey(ctx, key)
	if err != nil {
		return structuredRejectionResult(toolName, "error", "SHARED_STORE_ERROR", "",
			"failed to read shared key state", true, nil), "tool_error", nil
	}
	var verifyRes unifiedSlotVerification
	if b.unifySharedToDefault && slot != nil {
		verifyRes = b.verifyUnifiedDefaultSlot(ctx, toolName, key, slot, true, req.Params.Meta)
		switch verifyRes.status {
		case unifiedSlotRPCError:
			return nil, "rpc_error", verifyRes.rpcErr
		case unifiedSlotBackendError:
			return verifyRes.errResult, verifyRes.errOutcome, nil
		}
	} else if !b.unifySharedToDefault && slot != nil {
		if active, hasDB, dbErr := b.sharedStore.hasActiveMemoryID(ctx, slot.CurrentMemoryID); dbErr == nil && hasDB && !active {
			b.sharedStore.retireByMemoryID(ctx, slot.CurrentMemoryID)
			slot = nil
		}
	}

	currentVer := 0
	currentMemID := ""
	if slot != nil {
		currentVer = slot.Version
		currentMemID = slot.CurrentMemoryID
	}
	verifiedLive := slot != nil && (!b.unifySharedToDefault || verifyRes.status == unifiedSlotVerified)

	// Optimistic concurrency check: expected_version
	if expectedVer != nil && *expectedVer != currentVer {
		extra := buildConflictSlotExtra(key, slot, verifiedLive, verifyRes.reason)
		extra["expected_version"] = *expectedVer
		extra["current_version"] = currentVer
		msg := fmt.Sprintf("version conflict for shared key %q: expected_version=%d, but current_version=%d", key, *expectedVer, currentVer)
		return structuredRejectionResult(toolName, "conflict", "VERSION_CONFLICT", "expected_version", msg, true, extra), "rejected_precheck", nil
	}

	// Optimistic concurrency check: expected_memory_id
	if expectedMemID != "" && expectedMemID != currentMemID {
		extra := buildConflictSlotExtra(key, slot, verifiedLive, verifyRes.reason)
		extra["expected_memory_id"] = expectedMemID
		extra["current_version"] = currentVer
		msg := fmt.Sprintf("conflict for shared key %q: expected_memory_id=%q, but current_memory_id=%q (version=%d)", key, expectedMemID, currentMemID, currentVer)
		return structuredRejectionResult(toolName, "conflict", "VERSION_CONFLICT", "expected_memory_id", msg, true, extra), "rejected_precheck", nil
	}

	// In unified mode, refuse unsafe replacement, revival, or false unchanged when the backing row is missing or diverged.
	if b.unifySharedToDefault && slot != nil && (verifyRes.status == unifiedSlotMismatched || verifyRes.status == unifiedSlotMissing) {
		extra := buildConflictSlotExtra(key, slot, false, verifyRes.reason)
		extra["found"] = false
		extra["current_version"] = currentVer
		msg := fmt.Sprintf("conflict for shared key %q: existing default-bank record %q diverged (%s) from slot version %d", key, currentMemID, verifyRes.reason, currentVer)
		if verifyRes.status == unifiedSlotMissing {
			msg = fmt.Sprintf("conflict for shared key %q: existing default-bank record %q was not found upstream (%s) at slot version %d", key, currentMemID, verifyRes.reason, currentVer)
		}
		return structuredRejectionResult(toolName, "conflict", "STALE_SLOT_CONFLICT", "", msg, true, extra), "rejected_precheck", nil
	}

	// Idempotent no-op when active slot already holds identical effective content and kind.
	if verifiedLive && slot.Content == surfaceContent && slot.Kind == kind {
		payload := map[string]any{
			"key":                  key,
			"version":              slot.Version,
			"get_by_key_arguments": map[string]any{"key": key},
		}
		buildSuccessPayload(payload, slot.CurrentMemoryID, "unchanged")
		return jsonToolResult(payload, false), "ok", nil
	}

	// Determine next version & attribution
	var nextVer int
	revStatus := "created"
	writtenBy := author
	nowStr := time.Now().UTC().Format(time.RFC3339)
	createdAt := nowStr

	if slot != nil {
		nextVer = slot.Version + 1
		revStatus = "updated"
		if slot.WrittenBy != "" {
			writtenBy = slot.WrittenBy
		}
		createdAt = slot.CreatedAt
	} else {
		maxHist, err := b.sharedStore.maxHistoryVersion(ctx, key)
		if err != nil {
			return structuredRejectionResult(toolName, "error", "SHARED_STORE_ERROR", "",
				"failed to read shared key history", true, nil), "tool_error", nil
		}
		nextVer = maxHist + 1
	}

	metaObj["shared_key"] = key
	metaObj["shared_version"] = nextVer
	if writtenBy != "" {
		metaObj["written_by"] = writtenBy
	}
	if revStatus == "updated" && updatedBy != "" {
		metaObj["updated_by"] = updatedBy
	}

	var candidateID string
	candidateOwnershipSafe := true
	if !b.unifySharedToDefault {
		candidateID = computeUpstreamSurfaceID(trimmed)
		// In non-unified mode, upstream's deterministic sf_<sha256> PK collides if an active
		// owned row already holds the identical normalized hash (e.g. changing kind or casing/whitespace).
		// Reject non-destructively rather than pre-forgetting before replacement is guaranteed.
		if slot != nil && slot.CurrentMemoryID == candidateID {
			return structuredRejectionResult(toolName, "error", "SAME_ID_REPLACEMENT_UNSUPPORTED", "content",
				"cannot safely replace an existing non-unified shared entry in place when only kind or casing/whitespace changes (same content-addressed memory_id); update with distinct text or delete and recreate explicitly",
				true, map[string]any{"key": key, "current_memory_id": slot.CurrentMemoryID, "current_version": slot.Version}), "rejected_precheck", nil
		}
		exists, hasDB, err := b.sharedStore.hasActiveMemoryID(ctx, candidateID)
		if err != nil || !hasDB || (exists && (slot == nil || slot.CurrentMemoryID != candidateID)) {
			candidateOwnershipSafe = false
		}
	}

	upstreamTool := toolName
	upstreamArgs := map[string]any{
		"content":    rawContent,
		"kind":       kind,
		"importance": importance,
		"veracity":   veracity,
		"metadata":   metaObj,
	}
	if b.unifySharedToDefault {
		upstreamTool = "mnemosyne_remember"
		upstreamArgs = map[string]any{
			"bank":       "default",
			"content":    surfaceContent,
			"source":     "surface_manual",
			"importance": importance,
			"veracity":   veracity,
			"scope":      "global",
			"metadata":   metaObj,
		}
	}
	encodedArgs, _ := json.Marshal(upstreamArgs)
	rawResp, callErr := b.backend.call(ctx, "tools/call", upstreamTool, &mcp.CallToolParams{
		Name: upstreamTool, Arguments: json.RawMessage(encodedArgs), Meta: legacyMeta(req.Params.Meta),
	})
	*responseBytes = len(rawResp)
	if callErr != nil {
		outcome := "rpc_error"
		res, hErr := b.handleBackendCallError(ctx, callErr, &outcome)
		return res, outcome, hErr
	}

	res, decErr := b.decodeToolResult(upstreamTool, rawResp)
	if decErr != nil {
		return nil, "rpc_error", decErr
	}
	v := validateSharedWriteResult(res, b.unifySharedToDefault)
	if rejection := sharedWriteRejectionResult(toolName, v); rejection != nil {
		return rejection, "tool_error", nil
	}

	if !b.unifySharedToDefault && v.sharedDB != "" {
		b.sharedStore.setSharedDBPathIfEmpty(v.sharedDB)
	}

	newMemID := v.memoryID
	ownedNewID := true
	if slot != nil && slot.CurrentMemoryID == newMemID {
		ownedNewID = slot.OwnedMemoryID
		if b.unifySharedToDefault && verifyRes.status == unifiedSlotVerified && (!verifyRes.hasSharedKey || verifyRes.metaSharedKey != key) {
			ownedNewID = false
		}
	} else {
		if !b.unifySharedToDefault && !candidateOwnershipSafe {
			ownedNewID = false
		}
		if otherUsed, err := b.sharedStore.otherKeyUsesMemoryID(ctx, key, newMemID); err != nil || otherUsed {
			ownedNewID = false
		}
	}

	metaBytes, _ := json.Marshal(metaObj)
	nextSlot := sharedKeySlot{
		Key:             key,
		CurrentMemoryID: newMemID,
		Version:         nextVer,
		Kind:            kind,
		Content:         surfaceContent,
		Body:            trimmed,
		Importance:      importance,
		Veracity:        veracity,
		MetadataJSON:    string(metaBytes),
		OwnedMemoryID:   ownedNewID,
		WrittenBy:       writtenBy,
		UpdatedBy:       updatedBy,
		CreatedAt:       createdAt,
		UpdatedAt:       nowStr,
	}
	// Publish key index BEFORE retiring prior owned row so index-write failure never destroys existing state.
	if err := b.sharedStore.recordKeyUpsert(ctx, slot, nextSlot); err != nil {
		return structuredRejectionResult(toolName, "error", "SHARED_STORE_ERROR", "",
			"stored shared memory but failed to update key index", true, map[string]any{"memory_id": newMemID}), "tool_error", nil
	}

	// Retire superseded working_memory row only after the replacement key revision is durably indexed.
	if slot != nil && slot.CurrentMemoryID != "" && slot.CurrentMemoryID != newMemID {
		canRetire := slot.OwnedMemoryID
		if b.unifySharedToDefault {
			canRetire = canRetire && verifyRes.status == unifiedSlotVerified && verifyRes.hasSharedKey && verifyRes.metaSharedKey == key
		}
		if canRetire {
			if otherUsed, err := b.sharedStore.otherKeyUsesMemoryID(ctx, key, slot.CurrentMemoryID); err == nil && !otherUsed {
				b.callUpstreamSharedForget(ctx, slot.CurrentMemoryID)
			}
		}
	}

	payload := v.payload
	payload["key"] = key
	payload["version"] = nextVer
	payload["get_by_key_arguments"] = map[string]any{"key": key}
	if slot != nil {
		payload["previous_version"] = slot.Version
		payload["previous_memory_id"] = slot.CurrentMemoryID
	}
	buildSuccessPayload(payload, newMemID, revStatus)
	return jsonToolResult(payload, false), "ok", nil
}

type sharedWriteVerdict int

const (
	sharedWriteVerdictStored sharedWriteVerdict = iota
	sharedWriteVerdictFiltered
	sharedWriteVerdictRejected
	sharedWriteVerdictUnknown
)

type sharedWriteValidation struct {
	verdict      sharedWriteVerdict
	payload      map[string]any
	memoryID     string
	sharedDB     string
	errorCode    string
	errorMessage string
}

func decodeSingleJSONObjectBytes(raw []byte) (map[string]any, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var payload map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return payload, true
}

func jsonValuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	switch av := a.(type) {
	case string, bool, json.Number:
		return av == b
	default:
		ab, errA := json.Marshal(a)
		bb, errB := json.Marshal(b)
		return errA == nil && errB == nil && bytes.Equal(ab, bb)
	}
}

func structuredContentConsistent(textPayload, structPayload map[string]any) bool {
	if structPayload == nil {
		return true
	}
	for _, k := range []string{"status", "memory_id", "error", "error_code", "ok", "stored", "message"} {
		tv, tHas := textPayload[k]
		sv, sHas := structPayload[k]
		if tHas != sHas || (tHas && !jsonValuesEqual(tv, sv)) {
			return false
		}
	}
	for k, sv := range structPayload {
		if tv, tHas := textPayload[k]; tHas && !jsonValuesEqual(tv, sv) {
			return false
		}
	}
	return true
}

func strictJSONString(m map[string]any, key string) (val string, present, ok bool) {
	raw, exists := m[key]
	if !exists {
		return "", false, true
	}
	s, isStr := raw.(string)
	return s, true, isStr
}

func strictJSONBool(m map[string]any, key string) (val, present, ok bool) {
	raw, exists := m[key]
	if !exists {
		return false, false, true
	}
	b, isBool := raw.(bool)
	return b, true, isBool
}

func decodeVerifiedToolPayloadWithStruct(res *mcp.CallToolResult) (map[string]any, map[string]any, bool) {
	if res == nil || len(res.Content) != 1 {
		return nil, nil, false
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return nil, nil, false
	}
	payload, ok := decodeSingleJSONObjectBytes([]byte(tc.Text))
	if !ok {
		return nil, nil, false
	}
	var structPayload map[string]any
	if res.StructuredContent != nil {
		rawStruct, isRaw := res.StructuredContent.(json.RawMessage)
		if !isRaw {
			return nil, nil, false
		}
		var structOK bool
		structPayload, structOK = decodeSingleJSONObjectBytes(rawStruct)
		if !structOK || !structuredContentConsistent(payload, structPayload) {
			return nil, nil, false
		}
	}
	return payload, structPayload, true
}

func validateSharedWriteResult(res *mcp.CallToolResult, unifyToDefault bool) sharedWriteValidation {
	unknown := sharedWriteValidation{
		verdict:      sharedWriteVerdictUnknown,
		errorCode:    "BACKEND_OUTCOME_UNKNOWN",
		errorMessage: "backend returned an ambiguous or malformed response; write outcome is unknown",
	}
	payload, ok := decodeVerifiedToolPayloadStrict(res)
	if !ok {
		return unknown
	}

	statusStr, _, statusOK := strictJSONString(payload, "status")
	errStr, hasErrField, errOK := strictJSONString(payload, "error")
	errCodeStr, _, errCodeOK := strictJSONString(payload, "error_code")
	memIDStr, _, memIDOK := strictJSONString(payload, "memory_id")
	sharedDB, _, sharedDBOK := strictJSONString(payload, "shared_db")
	bankStr, hasBank, bankOK := strictJSONString(payload, "bank")
	okBool, hasOK, okFieldOK := strictJSONBool(payload, "ok")
	storedBool, hasStored, storedFieldOK := strictJSONBool(payload, "stored")
	if !statusOK || !errOK || !errCodeOK || !memIDOK || !sharedDBOK || !bankOK || !okFieldOK || !storedFieldOK {
		return unknown
	}
	if unifyToDefault && hasBank && bankStr != "default" {
		return unknown
	}

	hasNonEmptyErr := strings.TrimSpace(errStr) != ""
	hasNonEmptyErrCode := strings.TrimSpace(errCodeStr) != ""

	if statusStr == "filtered" || statusStr == "filtered_shared" {
		if hasNonEmptyErr || (hasErrField && errStr != "") || hasNonEmptyErrCode || (hasOK && okBool) || (hasStored && storedBool) || memIDStr != "" {
			return unknown
		}
		return sharedWriteValidation{
			verdict:      sharedWriteVerdictFiltered,
			errorCode:    "WRITE_POLICY_FILTERED",
			errorMessage: "shared memory write was rejected by upstream write admission policy",
		}
	}

	if hasNonEmptyErr {
		if statusStr == "stored" || statusStr == "stored_shared" || (hasOK && okBool) || (hasStored && storedBool) {
			return unknown
		}
		code, safeMsg, known := sanitizeUpstreamError(errStr)
		if !known {
			return unknown
		}
		return sharedWriteValidation{
			verdict:      sharedWriteVerdictRejected,
			errorCode:    code,
			errorMessage: safeMsg,
		}
	}
	if hasErrField && errStr != "" {
		return unknown
	}

	expectedStatus := "stored_shared"
	if unifyToDefault {
		expectedStatus = "stored"
	}
	if res.IsError || statusStr != expectedStatus ||
		memIDStr == "" || strings.IndexFunc(memIDStr, unicode.IsSpace) >= 0 ||
		hasNonEmptyErrCode || (hasOK && !okBool) || (hasStored && !storedBool) {
		return unknown
	}

	return sharedWriteValidation{
		verdict:  sharedWriteVerdictStored,
		payload:  payload,
		memoryID: memIDStr,
		sharedDB: sharedDB,
	}
}

func sharedWriteRejectionResult(toolName string, v sharedWriteValidation) *mcp.CallToolResult {
	switch v.verdict {
	case sharedWriteVerdictStored:
		return nil
	case sharedWriteVerdictFiltered:
		return structuredRejectionResult(toolName, "filtered_shared", "WRITE_POLICY_FILTERED", "content", v.errorMessage, true, nil)
	default:
		code := v.errorCode
		if code == "" {
			code = "BACKEND_OUTCOME_UNKNOWN"
		}
		return structuredRejectionResult(toolName, "error", code, "", v.errorMessage, true, nil)
	}
}

func sanitizeUpstreamError(errMsg string) (code, safeMessage string, known bool) {
	lower := strings.ToLower(strings.TrimSpace(errMsg))
	switch {
	case lower == "memory_not_found" || lower == "memory not found":
		return "MEMORY_NOT_FOUND", "memory not found", true
	case lower == "validation_failed":
		return "VALIDATION_FAILED", "upstream validation failed", true
	case strings.Contains(lower, "kind must be one of"):
		return "INVALID_KIND", "kind must be one of: meta, preference, correction, identity", true
	case strings.Contains(lower, "veracity"):
		return "INVALID_VERACITY", "invalid veracity value rejected by upstream", true
	case strings.Contains(lower, "raw conversation content"):
		return "RAW_CONVERSATION_NOT_ALLOWED", "raw conversation content is not allowed in shared memory", true
	case lower == "content is required":
		return "REQUIRED_FIELD_MISSING", "content is required", true
	case lower == "metadata must be an object":
		return "INVALID_ARGUMENT", "metadata must be an object", true
	case strings.Contains(lower, "conflicts with the authenticated identity"):
		return "IDENTITY_CONFLICT", "request conflicts with the authenticated identity", true
	default:
		return "BACKEND_OUTCOME_UNKNOWN", "backend rejected or failed the shared memory write; outcome is unknown", false
	}
}

func classifyUpstreamErrorCode(errMsg string) string {
	if code, _, known := sanitizeUpstreamError(errMsg); known {
		return code
	}
	lower := strings.ToLower(strings.TrimSpace(errMsg))
	switch {
	case strings.Contains(lower, "not found"):
		return "MEMORY_NOT_FOUND"
	case lower == "batch_validation_failed":
		return "BATCH_VALIDATION_FAILED"
	case lower == "batch_failed":
		return "BATCH_FAILED"
	case strings.Contains(lower, "is required"):
		return "REQUIRED_FIELD_MISSING"
	default:
		return "INVALID_ARGUMENT"
	}
}

func isMutationTool(toolName string) bool {
	switch toolName {
	case "mnemosyne_remember", "mnemosyne_shared_remember", "mnemosyne_remember_canonical",
		"mnemosyne_move_canonical", "mnemosyne_forget_canonical",
		"mnemosyne_remember_media", "mnemosyne_update", "mnemosyne_validate", "mnemosyne_batch",
		"mnemosyne_scratchpad_write", "mnemosyne_triple_add", "mnemosyne_graph_link", "mnemosyne_import":
		return true
	default:
		return false
	}
}

type unifiedSlotVerifyStatus int

const (
	unifiedSlotVerified unifiedSlotVerifyStatus = iota
	unifiedSlotMissing
	unifiedSlotMismatched
	unifiedSlotBackendError
	unifiedSlotRPCError
)

type unifiedSlotVerification struct {
	status        unifiedSlotVerifyStatus
	reason        string
	memory        map[string]any
	metaMap       map[string]any
	metaSharedKey string
	hasSharedKey  bool
	errResult     *mcp.CallToolResult
	errOutcome    string
	rpcErr        error
}

func parseBackendMetadataMap(raw any) map[string]any {
	switch v := raw.(type) {
	case map[string]any:
		return v
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		if parsed, ok := decodeSingleJSONObjectBytes([]byte(v)); ok {
			return parsed
		}
		return nil
	default:
		return nil
	}
}

func buildConflictSlotExtra(key string, slot *sharedKeySlot, verifiedLive bool, reason string) map[string]any {
	extra := map[string]any{
		"key":               key,
		"current_memory_id": nil,
	}
	if slot != nil {
		extra["current_memory_id"] = slot.CurrentMemoryID
		if verifiedLive {
			extra["current_content"] = slot.Content
			extra["current_body"] = slot.Body
			extra["current_kind"] = slot.Kind
			if slot.UpdatedBy != "" {
				extra["current_updated_by"] = slot.UpdatedBy
			}
		} else if reason != "" {
			extra["reason"] = reason
		}
	}
	return extra
}

func parseBackendGetResult(res *mcp.CallToolResult, slot *sharedKeySlot) (unifiedSlotVerifyStatus, string, map[string]any, map[string]any, string, bool) {
	if res == nil || res.IsError {
		return unifiedSlotBackendError, "", nil, nil, "", false
	}
	payload, ok := decodeVerifiedToolPayloadStrict(res)
	if !ok {
		return unifiedSlotBackendError, "", nil, nil, "", false
	}

	statusStr, hasStatus, statusOK := strictJSONString(payload, "status")
	errStr, hasErr, errOK := strictJSONString(payload, "error")
	errCodeStr, _, errCodeOK := strictJSONString(payload, "error_code")
	bankStr, hasBank, bankOK := strictJSONString(payload, "bank")
	okBool, hasOK, okFieldOK := strictJSONBool(payload, "ok")
	foundBool, hasFound, foundFieldOK := strictJSONBool(payload, "found")
	if !statusOK || !errOK || !errCodeOK || !bankOK || !okFieldOK || !foundFieldOK {
		return unifiedSlotBackendError, "", nil, nil, "", false
	}
	if (hasErr && errStr != "") || strings.TrimSpace(errCodeStr) != "" || (hasOK && !okBool) || (hasBank && bankStr != "default") {
		return unifiedSlotBackendError, "", nil, nil, "", false
	}

	switch statusStr {
	case "not_found":
		if hasFound && foundBool {
			return unifiedSlotBackendError, "", nil, nil, "", false
		}
		if memVal, hasMem := payload["memory"]; hasMem && memVal != nil {
			return unifiedSlotBackendError, "", nil, nil, "", false
		}
		if respID, hasRespID, respIDOK := strictJSONString(payload, "memory_id"); !respIDOK || !hasRespID || respID != slot.CurrentMemoryID {
			return unifiedSlotBackendError, "", nil, nil, "", false
		}
		return unifiedSlotMissing, "upstream_not_found", nil, nil, "", false

	case "ok":
		if !hasStatus || (hasFound && !foundBool) {
			return unifiedSlotBackendError, "", nil, nil, "", false
		}
		memObj, ok := payload["memory"].(map[string]any)
		if !ok || memObj == nil {
			return unifiedSlotBackendError, "", nil, nil, "", false
		}
		gotID, hasID, idOK := strictJSONString(memObj, "id")
		if !hasID || !idOK || strings.TrimSpace(gotID) == "" {
			return unifiedSlotBackendError, "", nil, nil, "", false
		}
		gotContent, hasContent, contentOK := strictJSONString(memObj, "content")
		if !hasContent || !contentOK {
			return unifiedSlotBackendError, "", nil, nil, "", false
		}
		if gotID != slot.CurrentMemoryID {
			return unifiedSlotMismatched, "id_mismatch", nil, nil, "", false
		}
		if gotContent != slot.Content {
			return unifiedSlotMismatched, "content_mismatch", nil, nil, "", false
		}
		metaMap := parseBackendMetadataMap(memObj["metadata"])
		var metaSharedKey string
		var hasSharedKey bool
		if metaMap != nil {
			if sk, hasSK, skOK := strictJSONString(metaMap, "shared_key"); hasSK && skOK && sk != "" {
				metaSharedKey = sk
				hasSharedKey = true
			}
		}
		return unifiedSlotVerified, "", memObj, metaMap, metaSharedKey, hasSharedKey

	default:
		return unifiedSlotBackendError, "", nil, nil, "", false
	}
}

// verifyUnifiedDefaultSlot performs a point lookup against mnemosyne_get(bank="default")
// to confirm the live backing row for an active unified shared key slot.
func (b *Bridge) verifyUnifiedDefaultSlot(ctx context.Context, toolName, key string, slot *sharedKeySlot, isWrite bool, meta mcp.Meta) unifiedSlotVerification {
	getArgs, _ := json.Marshal(map[string]any{"memory_id": slot.CurrentMemoryID, "bank": "default"})
	rawResp, callErr := b.backend.call(ctx, "tools/call", "mnemosyne_get", &mcp.CallToolParams{
		Name:      "mnemosyne_get",
		Arguments: json.RawMessage(getArgs),
		Meta:      legacyMeta(meta),
	})
	if tracker := callTrackerFromContext(ctx); tracker != nil {
		tracker.setPrimaryBytes(len(rawResp))
	}
	if callErr != nil {
		oc := "rpc_error"
		res, hErr := b.handleBackendCallError(ctx, callErr, &oc)
		if hErr != nil {
			return unifiedSlotVerification{status: unifiedSlotRPCError, errOutcome: oc, rpcErr: hErr}
		}
		return unifiedSlotVerification{status: unifiedSlotBackendError, errOutcome: oc, errResult: res}
	}
	res, decErr := b.decodeToolResult("mnemosyne_get", rawResp)
	if decErr != nil {
		return unifiedSlotVerification{status: unifiedSlotRPCError, errOutcome: "rpc_error", rpcErr: decErr}
	}

	st, reason, memObj, metaMap, metaSharedKey, hasSharedKey := parseBackendGetResult(res, slot)
	if st == unifiedSlotBackendError {
		return unifiedSlotVerification{
			status:     unifiedSlotBackendError,
			errOutcome: "tool_error",
			errResult: structuredRejectionResult(toolName, "error", "BACKEND_OUTCOME_UNKNOWN", "",
				"backend returned an unexpected or invalid get response", isWrite, nil),
		}
	}
	return unifiedSlotVerification{
		status:        st,
		reason:        reason,
		memory:        memObj,
		metaMap:       metaMap,
		metaSharedKey: metaSharedKey,
		hasSharedKey:  hasSharedKey,
	}
}

func formatVerifiedUnifiedMemoryMap(slot *sharedKeySlot, v unifiedSlotVerification) map[string]any {
	mem := map[string]any{}
	for k, val := range v.memory {
		mem[k] = val
	}
	gotContent, _ := mem["content"].(string)
	derivedKind, prefix, body := splitSurfacePrefixExact(gotContent)
	if v.metaMap != nil {
		if k, ok := v.metaMap["surface_kind"].(string); ok && strings.TrimSpace(k) != "" {
			derivedKind = strings.TrimSpace(k)
		}
		mem["metadata_parsed"] = v.metaMap
		if _, isStr := mem["metadata"].(string); !isStr {
			if encoded, err := json.Marshal(v.metaMap); err == nil {
				mem["metadata"] = string(encoded)
			}
		}
	} else if s, isStr := mem["metadata"].(string); !isStr || strings.TrimSpace(s) == "" {
		mem["metadata"] = "{}"
	}
	veracity, _ := mem["veracity"].(string)
	if (veracity == "" || veracity == "unknown") && v.metaMap != nil {
		if sv, ok := v.metaMap["surface_veracity"].(string); ok && sv != "" {
			veracity = sv
		}
	}
	if veracity == "" {
		if slot.Veracity != "" {
			veracity = slot.Veracity
		} else {
			veracity = "unknown"
		}
	}
	mem["veracity"] = veracity
	if mem["importance"] == nil {
		mem["importance"] = slot.Importance
	}
	if s, _ := mem["source"].(string); s == "" {
		mem["source"] = "surface_manual"
	}
	if s, _ := mem["created_at"].(string); s == "" && slot.CreatedAt != "" {
		mem["created_at"] = slot.CreatedAt
	}
	if s, _ := mem["timestamp"].(string); s == "" && slot.UpdatedAt != "" {
		mem["timestamp"] = slot.UpdatedAt
	}
	if s, _ := mem["scope"].(string); s == "" {
		mem["scope"] = "global"
	}
	if s, _ := mem["memory_store"].(string); s == "" {
		mem["memory_store"] = "working"
	}
	mem["id"] = slot.CurrentMemoryID
	mem["key"] = slot.Key
	mem["version"] = slot.Version
	mem["prefix"] = prefix
	mem["body"] = body
	mem["kind"] = derivedKind
	mem["store"] = "default"
	mem["bank"] = "default"
	mem["unified_to_default"] = true
	mem["active"] = true
	mem["content_length"] = utf8.RuneCountInString(gotContent)
	mem["truncated"] = false
	if slot.WrittenBy != "" {
		mem["written_by"] = slot.WrittenBy
	} else if v.metaMap != nil {
		if wb, ok := v.metaMap["written_by"].(string); ok && wb != "" {
			mem["written_by"] = wb
		}
	}
	if slot.UpdatedBy != "" {
		mem["updated_by"] = slot.UpdatedBy
	} else if v.metaMap != nil {
		if ub, ok := v.metaMap["updated_by"].(string); ok && ub != "" {
			mem["updated_by"] = ub
		}
	}
	return mem
}

// callUnifiedGetByKey handles key lookups for both mnemosyne_shared_get and intercepted mnemosyne_get
// in --unify-shared-to-default mode without mutating the key index on read.
func (b *Bridge) callUnifiedGetByKey(ctx context.Context, toolName, key string, includeHistory bool, includeContent bool, meta mcp.Meta) (*mcp.CallToolResult, string, error) {
	if b.coreSharedKeys {
		if _, keyErr := validateSharedKey(key); keyErr != "" {
			return structuredRejectionResult(toolName, "error", "INVALID_KEY", "key", keyErr, false, nil), "rejected_precheck", nil
		}
		return b.callCoreShared(ctx, toolName, map[string]any{
			"key": key, "include_history": includeHistory, "include_content": includeContent,
		}, meta, nil)
	}
	if b.sharedStore == nil {
		return structuredRejectionResult(toolName, "error", "SHARED_STORE_UNAVAILABLE", "",
			"shared surface store is not configured", false, nil), "tool_error", nil
	}
	slot, err := b.sharedStore.getSlotByKey(ctx, key)
	if err != nil {
		return structuredRejectionResult(toolName, "error", "SHARED_READ_FAILED", "",
			"failed to read shared key state", false, nil), "tool_error", nil
	}
	if slot == nil {
		resp := map[string]any{
			"status":             "not_found",
			"ok":                 true,
			"found":              false,
			"reason":             "key_not_registered",
			"store":              "default",
			"bank":               "default",
			"unified_to_default": true,
			"key":                key,
		}
		return jsonToolResult(resp, false), "ok", nil
	}

	v := b.verifyUnifiedDefaultSlot(ctx, toolName, key, slot, false, meta)
	switch v.status {
	case unifiedSlotRPCError:
		return nil, "rpc_error", v.rpcErr
	case unifiedSlotBackendError:
		return v.errResult, v.errOutcome, nil
	case unifiedSlotMissing:
		resp := map[string]any{
			"status":             "not_found",
			"ok":                 true,
			"found":              false,
			"reason":             v.reason,
			"store":              "default",
			"bank":               "default",
			"unified_to_default": true,
			"key":                slot.Key,
			"current_version":    slot.Version,
			"current_memory_id":  slot.CurrentMemoryID,
		}
		return jsonToolResult(resp, false), "ok", nil
	case unifiedSlotMismatched:
		msg := fmt.Sprintf("conflict for shared key %q: default-bank record %q diverged (%s) from slot version %d", slot.Key, slot.CurrentMemoryID, v.reason, slot.Version)
		extra := map[string]any{
			"found":              false,
			"reason":             v.reason,
			"store":              "default",
			"bank":               "default",
			"unified_to_default": true,
			"key":                slot.Key,
			"current_version":    slot.Version,
			"current_memory_id":  slot.CurrentMemoryID,
		}
		return structuredRejectionResult(toolName, "conflict", "STALE_SLOT_CONFLICT", "", msg, false, extra), "tool_error", nil
	default:
		mem := formatVerifiedUnifiedMemoryMap(slot, v)
		if !includeContent {
			delete(mem, "content")
		}
		resp := map[string]any{
			"status":             "ok",
			"ok":                 true,
			"found":              true,
			"store":              "default",
			"bank":               "default",
			"unified_to_default": true,
			"key":                slot.Key,
			"version":            slot.Version,
			"memory_id":          slot.CurrentMemoryID,
			"memory":             mem,
		}
		if includeHistory {
			if hist, hErr := b.sharedStore.loadKeyHistoryWithOptions(ctx, key, true, includeContent); hErr == nil {
				resp["history"] = hist
			}
		}
		return jsonToolResult(resp, false), "ok", nil
	}
}
