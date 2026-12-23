package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	DefaultRecallCap           = 100000
	DefaultMaxWriteChars       = 2000
	DefaultMaxSharedWriteChars = 1000
	rememberPreviewCap         = 100
	sharedRememberPreviewCap   = 120
	validatePreviousPreviewCap = 200
)

type behaviorLimits struct {
	RecallCap            int
	MaxWriteChars        int
	MaxSharedWriteChars  int
	ExportDir            string
	UnifySharedToDefault bool
}

var (
	writtenByRe = regexp.MustCompile(`(?i)\[written_by:\s*([a-z0-9_-]+)`)
	updatedByRe = regexp.MustCompile(`(?i)\[updated_by:\s*([a-z0-9_-]+)`)
)

// Common standalone Japanese particles / stopwords that inflate FTS5 / CJK char-scatter scores.
var japaneseParticles = map[string]bool{
	"の": true, "と": true, "を": true, "は": true, "が": true,
	"に": true, "で": true, "へ": true, "や": true, "も": true,
	"か": true, "な": true, "ね": true, "よ": true, "わ": true,
	"から": true, "まで": true, "より": true, "について": true, "に関する": true,
}

var englishStopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "how": true, "in": true,
	"is": true, "it": true, "of": true, "on": true, "or": true, "that": true,
	"the": true, "this": true, "to": true, "was": true, "what": true, "when": true,
	"where": true, "which": true, "who": true, "why": true, "with": true,
}

type preprocessState struct {
	inputContent       string
	effectiveContent   string
	inputLength        int
	effectiveLength    int
	attributedTo       string
	hasWrittenByFooter bool
	hasUpdatedByFooter bool
	metadataNormalized bool
	requestedLimit     int
	upstreamLimit      int
	vecWeight          *float64
	ftsWeight          *float64
	importanceWeight   *float64
	query              string
}

func normalizeAgentName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case s == "":
		return ""
	case strings.Contains(s, "antigravity") || s == "agy" || strings.HasPrefix(s, "agy-"):
		return "agy"
	case strings.Contains(s, "hermes"):
		return "hermes"
	case strings.Contains(s, "codex"):
		return "codex"
	case s == "microsoft copilot", s == "microsoft copilot studio", s == "copilot studio":
		return "copilot"
	case strings.Contains(s, "agent-zero") || strings.Contains(s, "agent0") || s == "a0":
		return "agent-zero"
	case strings.Contains(s, "chatgpt") || strings.Contains(s, "openai"):
		return "chatgpt"
	default:
		return s
	}
}

const (
	metadataPayloadOnlyNote    = "Stored as payload only; NOT embedded, FTS-indexed, or searchable/filterable via recall. Include any searchable keywords, tags, project names, or identifiers in `content` as well."
	recallMetadataNote         = "Does not filter or match on `metadata` fields. For structured key/slot or graph lookups, use `mnemosyne_recall_canonical`, `mnemosyne_triple_query`, or `mnemosyne_shared_get`."
	defaultBankGuidance        = "Shared default bank policy: All agents share the 'default' bank on this server. Omit 'bank' (or pass 'default') for all normal reads and writes; only pass a different bank name when the user explicitly requests an isolated tenant bank."
	unifiedDefaultInstructions = "Mnemosyne is the shared persistent memory server for all agents on this host.\n" +
		"- Single shared bank: All agents share the 'default' bank. Omit 'bank' (or pass 'default') for all normal reads and writes; only pass a different bank name when the user explicitly requests an isolated tenant bank.\n" +
		"- Unified shared tools: mnemosyne_shared_* tools are unified into the 'default' bank. Prefer mnemosyne_remember / mnemosyne_recall (or mnemosyne_recall_full) for normal memories; use mnemosyne_shared_remember(key=...) when you need key-based idempotent revisions.\n" +
		"- Inflow routes & extraction guidance:\n" +
		"  1) Working memory (mnemosyne_remember / mnemosyne_shared_remember): durable notes, findings, handoffs, and preferences. Background regex extraction rarely extracts Japanese facts/triples; pass extract=True (LLM extraction) for high-value decisions/relationships, and leave extract=False for routine logs to save latency/cost.\n" +
		"  2) Direct structured facts (zero-LLM, deterministic): mnemosyne_remember_canonical / mnemosyne_recall_canonical / mnemosyne_move_canonical for single-value constant/identity slots (separate from mnemosyne_recall; use mnemosyne_diagnose to verify canonical.owner_id); mnemosyne_triple_add for temporal (subject, predicate, object) graph edges.\n" +
		"  3) Ephemeral notes: mnemosyne_scratchpad_write for temporary session-only scratch notes.\n" +
		"- Identifiers & metadata: Metadata is NOT indexed for search; always include searchable IDs, commit SHAs, hashes, and URLs inside 'content'.\n" +
		"- Attribution: Include [written_by: <agent> @ YYYY-MM-DD] (or [updated_by: ...]) in content and metadata.written_by on writes.\n" +
		"- Full recall: mnemosyne_recall_full returns untruncated content; if using mnemosyne_recall, follow up with mnemosyne_get when truncated=true.\n" +
		"- Detailed guide: Read MCP resource mnemosyne://guide/usage (or call mnemosyne_shared_get(key=\"guide:mnemosyne:usage\") if your client does not support MCP Resources) for the full operational guide.\n" +
		"- Canonical registry: Call mnemosyne_shared_get(key=\"policy:canonical:registry\") for CanonicalStore category registry, naming rules, and domain schemas."
)

// adjustToolDefinition updates upstream tool descriptions and schemas to document
// caps, full-text recall behavior, enums, retrieval tools, and accept array/object metadata cleanly.
func adjustToolDefinition(tool *mcp.Tool, lim behaviorLimits) {
	adjustDefaultBankSchema(&tool.InputSchema)
	switch tool.Name {
	case "mnemosyne_shared_remember":
		if lim.UnifySharedToDefault {
			tool.Description = "Store a shared memory in the unified 'default' bank, with optional 'key'-based idempotent revisions (revision_status: 'created' | 'unchanged' | 'updated') and optimistic concurrency ('expected_version' / 'expected_memory_id'). Keyed records are auto-pinned (pinned=1, exempt from mnemosyne_sleep consolidation and TTL/size trimming). Note: updating a key replaces memory_id (retiring the old row), so avoid targeting keyed shared memories with mnemosyne_graph_link; for single-DB single-source-of-truth specs (e.g. server configs) consider mnemosyne_remember_canonical. Prefer mnemosyne_remember for normal memories; use mnemosyne_shared_remember when you need 'key'-based upserts or a 'Surface <kind>: ' prefix."
			if lim.MaxSharedWriteChars > 0 {
				tool.Description += fmt.Sprintf(" Note: Effective content is limited to <= %d characters (including the 'Surface <kind>: ' prefix); over-length or invalid writes return isError=true with machine-readable error_code. Read back in one call via mnemosyne_shared_get (by memory_id or key).", lim.MaxSharedWriteChars)
			}
		} else if lim.MaxSharedWriteChars > 0 {
			tool.Description = strings.TrimSpace(tool.Description) +
				fmt.Sprintf(" Note: New shared memories are limited to <= %d effective characters (including the 'Surface <kind>: ' prefix); over-length or invalid writes return isError=true with machine-readable error_code. Pass optional 'key' for idempotent shared rule revisions (revision_status: 'created' | 'unchanged' | 'updated') and 'expected_version' / 'expected_memory_id' for conflict detection. Read back in one call via mnemosyne_shared_get (by memory_id or key). Reads via mnemosyne_shared_recall return full untruncated content (up to %d characters).", lim.MaxSharedWriteChars, lim.RecallCap)
		}
		if lim.MaxSharedWriteChars > 0 {
			longestPrefix := 0
			for _, kind := range AllowedSharedKinds {
				longestPrefix = max(longestPrefix, utf8.RuneCountInString(computeSurfaceContent("", kind)))
			}
			if n := lim.MaxSharedWriteChars - longestPrefix; n > 0 {
				tool.Description += fmt.Sprintf(" A body of up to %d characters fits every supported kind.", n)
			}
		}
		tool.Description = strings.TrimSpace(tool.Description) +
			` For host memory conventions and key policies, read mnemosyne_shared_get(key="guide:mnemosyne:usage").`
		adjustSharedRememberSchema(&tool.InputSchema)
		relaxMetadataSchema(&tool.InputSchema)
	case "mnemosyne_shared_recall":
		if lim.UnifySharedToDefault {
			tool.Description = fmt.Sprintf("Search the unified 'default' bank (equivalent to mnemosyne_recall). Returns full untruncated content up to %d characters (indicated by content_length and truncated fields). Multi-word queries use hybrid re-ranking and automatic token fallback when the upstream lexical gate returns 0 hits. To fetch a known memory directly without search, call mnemosyne_get(memory_id='...') or mnemosyne_shared_get(key='...'). %s", lim.RecallCap, recallMetadataNote)
		} else {
			tool.Description = strings.TrimSpace(tool.Description) +
				fmt.Sprintf(" Note: Returns full untruncated content up to %d characters (indicated by content_length and truncated fields). Multi-word queries use hybrid re-ranking and automatic token fallback when the upstream lexical gate returns 0 hits. To fetch a known shared memory directly without search, call mnemosyne_shared_get(memory_id='sf_...') or mnemosyne_shared_get(key='...'). %s", lim.RecallCap, recallMetadataNote)
		}
	case "mnemosyne_shared_forget", "mnemosyne_shared_stats":
		if lim.UnifySharedToDefault {
			tool.Description = strings.TrimSpace(tool.Description) +
				" Unified bank mode: operates directly on the unified 'default' bank."
		}
	case "mnemosyne_get":
		if lim.UnifySharedToDefault {
			tool.Description = strings.TrimSpace(tool.Description) +
				" Note: Reads from the unified 'default' bank (also supports 'key' lookup for keyed revisions)."
		} else {
			tool.Description = strings.TrimSpace(tool.Description) +
				" Note: Supports both private bank IDs and shared surface IDs ('sf_...' or store='surface', or via mnemosyne_shared_get) with strict store isolation."
		}
		adjustGetSchema(&tool.InputSchema, lim)
	case "mnemosyne_triple_query":
		adjustTripleQuerySchema(&tool.InputSchema)
	case "mnemosyne_export":
		if lim.ExportDir != "" {
			tool.Description = strings.TrimSpace(tool.Description) +
				fmt.Sprintf(" Security: output_path is confined to .json files inside %s (bare filenames like 'backup.json' are placed inside that directory; path traversal outside it is rejected).", lim.ExportDir)
		}
		tool.Description = strings.TrimSpace(tool.Description) +
			" Note: JSON export (schema v1.3) includes canonical_facts, but does NOT include bridge-managed shared key slots/history (bridge_shared_keys.db); use host_snapshot for coordinated full backups."
	case "mnemosyne_import":
		if lim.ExportDir != "" {
			tool.Description = strings.TrimSpace(tool.Description) +
				fmt.Sprintf(" Security: input_path is confined to .json files inside %s.", lim.ExportDir)
		}
	case "mnemosyne_recall":
		tool.Description = strings.TrimSpace(tool.Description) +
			fmt.Sprintf(" Note: Returns full untruncated content up to %d characters (indicated by content_length and truncated fields). If truncated=true, call mnemosyne_get or mnemosyne_recall_full. %s", lim.RecallCap, recallMetadataNote)
	case "mnemosyne_remember":
		if lim.MaxWriteChars > 0 {
			tool.Description = strings.TrimSpace(tool.Description) +
				fmt.Sprintf(" Note: New memories are capped at <= %d characters (split larger documents into atomic entries). content_preview in the response shows only the first 100 characters (input_length, stored_length, and truncated=false are also returned).", lim.MaxWriteChars)
		} else {
			tool.Description = strings.TrimSpace(tool.Description) +
				" Note: content_preview in the response shows only the first 100 characters (input_length, stored_length, and truncated=false are also returned)."
		}
		tool.Description = strings.TrimSpace(tool.Description) +
			` For host memory conventions and key policies, read mnemosyne_shared_get(key="guide:mnemosyne:usage").`
		adjustRememberVeracitySchema(&tool.InputSchema)
		relaxMetadataSchema(&tool.InputSchema)
	case "mnemosyne_batch":
		tool.Description = strings.TrimSpace(tool.Description) +
			" For remember operations, use metadata.written_by per operation or author_id for the batch to record who wrote the memory."
		adjustBatchSchema(&tool.InputSchema)
	case "mnemosyne_update":
		if lim.MaxWriteChars > 0 {
			tool.Description = strings.TrimSpace(tool.Description) +
				fmt.Sprintf(" Note: Updated content is capped at <= %d characters.", lim.MaxWriteChars)
		}
	case "mnemosyne_remember_canonical":
		if lim.UnifySharedToDefault {
			tool.Description = strings.ReplaceAll(tool.Description, "Scoped privately to this profile.", "Stored in the active bank (shared 'default' bank by default).")
		}
		if lim.MaxWriteChars > 0 {
			tool.Description = strings.TrimSpace(tool.Description) +
				fmt.Sprintf(" Note: Canonical body is capped at <= %d characters.", lim.MaxWriteChars)
		}
		tool.Description = strings.TrimSpace(tool.Description) +
			` Before writing structured/domain slots, read mnemosyne_shared_get(key="policy:canonical:registry") for category registry, naming rules, and body schemas.`
	case "mnemosyne_recall_canonical", "mnemosyne_forget_canonical", "mnemosyne_move_canonical":
		if lim.UnifySharedToDefault {
			tool.Description = strings.ReplaceAll(tool.Description, "This operation is private to that owner.", "Operates in the active bank (shared 'default' bank by default).")
			if !strings.Contains(tool.Description, "default' bank") {
				tool.Description = strings.TrimSpace(tool.Description) +
					" Note: Operates in the active bank (shared 'default' bank by default)."
			}
		}
		if tool.Name == "mnemosyne_recall_canonical" {
			tool.Description = strings.TrimSpace(tool.Description) +
				` For the category registry and domain schemas, read mnemosyne_shared_get(key="policy:canonical:registry").`
		}
	case "mnemosyne_stats":
		tool.Description = strings.TrimSpace(tool.Description) +
			" Note: In beam mode, active memories live in stats.beam.working_memory.total + stats.beam.episodic_memory.total (also reported as stats.active_beam_total_memories); stats.total_memories counts only the legacy memories table."
	}
}

func adjustTripleQuerySchema(rawSchema *any) {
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
	if _, exists := props["limit"]; !exists {
		props["limit"] = map[string]any{
			"type":        "integer",
			"minimum":     1,
			"description": "Optional maximum number of triples to return.",
		}
	}
	if updated, err := json.Marshal(schema); err == nil {
		*rawSchema = json.RawMessage(updated)
	}
}

func adjustDefaultBankSchema(rawSchema *any) {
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
		return
	}
	bankProp, ok := props["bank"].(map[string]any)
	if !ok {
		return
	}
	bankProp["description"] = defaultBankGuidance
	if updated, err := json.Marshal(schema); err == nil {
		*rawSchema = json.RawMessage(updated)
	}
}

func relaxMetadataSchema(rawSchema *any) {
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
		return
	}
	metaProp, ok := props["metadata"].(map[string]any)
	if !ok {
		return
	}
	metaProp["type"] = []string{"object", "array"}
	desc, _ := metaProp["description"].(string)
	if !strings.Contains(desc, "arrays of tag strings are automatically normalized") {
		desc = strings.TrimSpace(desc + " (JSON object preferred; arrays of tag strings are automatically normalized to {\"tags\": [...]}).")
	}
	if !strings.Contains(desc, "NOT embedded, FTS-indexed") {
		desc = strings.TrimSpace(desc + " " + metadataPayloadOnlyNote)
	}
	metaProp["description"] = desc
	if updated, err := json.Marshal(schema); err == nil {
		*rawSchema = json.RawMessage(updated)
	}
}

func buildRecallFullTool(recallSchema json.RawMessage, lim behaviorLimits) *mcp.Tool {
	schema := recallSchema
	if len(schema) == 0 {
		schema = json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Search query"},"limit":{"type":"integer","default":5},"bank":{"type":"string"}},"required":["query"]}`)
	}
	var rawAny any = schema
	adjustDefaultBankSchema(&rawAny)
	if adjusted, ok := rawAny.(json.RawMessage); ok && len(adjusted) > 0 {
		schema = adjusted
	}
	rc := lim.RecallCap
	if rc <= 0 {
		rc = DefaultRecallCap
	}
	readOnly := true
	openWorld := false
	return &mcp.Tool{
		Name:        "mnemosyne_recall_full",
		Description: fmt.Sprintf("Search Mnemosyne for relevant memories (hybrid vector + FTS5 + importance with bridge re-ranking and 0-hit token fallback) and automatically fetch full, untruncated content (up to %d characters) for every hit via mnemosyne_get in a single tool call. %s", rc, recallMetadataNote),
		InputSchema: schema,
		Annotations: &mcp.ToolAnnotations{
			Title:         "Recall Memories (Full Text)",
			ReadOnlyHint:  readOnly,
			OpenWorldHint: &openWorld,
		},
	}
}

func computeSurfaceContent(content, kind string) string {
	trimmed := strings.TrimSpace(content)
	lower := strings.ToLower(trimmed)
	prefixes := []string{
		"surface meta:",
		"surface preference:",
		"surface correction:",
		"surface identity:",
		"surface fact:",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return trimmed
		}
	}
	labelMap := map[string]string{
		"meta":       "Surface meta",
		"preference": "Surface preference",
		"correction": "Surface correction",
		"identity":   "Surface identity",
	}
	label, ok := labelMap[strings.ToLower(strings.TrimSpace(kind))]
	if !ok {
		label = "Surface meta"
	}
	return fmt.Sprintf("%s: %s", label, trimmed)
}

// normalizeMetadataValue converts array or non-object metadata values into a JSON object.
func normalizeMetadataValue(val any) (map[string]any, bool) {
	switch v := val.(type) {
	case nil:
		return map[string]any{}, false
	case map[string]any:
		return v, false
	case []any:
		out := map[string]any{}
		var tags []any
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				for k, mv := range m {
					out[k] = mv
				}
			} else {
				tags = append(tags, item)
			}
		}
		if len(tags) > 0 {
			out["tags"] = tags
		}
		return out, true
	default:
		return map[string]any{"value": v}, true
	}
}

func rejectTooLongResult(toolName, fieldName string, inputLen, effectiveLen, maxLen, maxBodyLen int, guidance string) *mcp.CallToolResult {
	errPayload := map[string]any{
		"ok":              false,
		"stored":          false,
		"error":           guidance,
		"error_code":      "CONTENT_TOO_LONG",
		"field":           fieldName,
		"status":          "rejected_too_long",
		"tool":            toolName,
		"input_length":    inputLen,
		"max_write_chars": maxLen,
		"truncated":       true,
	}
	if effectiveLen > 0 {
		errPayload["effective_length"] = effectiveLen
	}
	if maxBodyLen > 0 {
		errPayload["max_body_length"] = maxBodyLen
	}
	encoded, _ := json.Marshal(errPayload)
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
	}
}

// preprocessToolCall normalizes arguments (B4, B5) and enforces write length limits.
func preprocessToolCall(toolName string, rawArgs json.RawMessage, callerAgent string, lim behaviorLimits) (json.RawMessage, preprocessState, *mcp.CallToolResult) {
	var state preprocessState
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		return rawArgs, state, nil
	}
	var args map[string]any
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	if err := dec.Decode(&args); err != nil || args == nil {
		return rawArgs, state, nil
	}

	changed := false
	content, _ := args["content"].(string)
	if content != "" {
		state.inputContent = content
		state.inputLength = utf8.RuneCountInString(content)
		if m := writtenByRe.FindStringSubmatch(content); len(m) > 1 {
			state.hasWrittenByFooter = true
			state.attributedTo = normalizeAgentName(m[1])
		}
		if m := updatedByRe.FindStringSubmatch(content); len(m) > 1 {
			state.hasUpdatedByFooter = true
		}
	}

	switch toolName {
	case "mnemosyne_remember":
		rawVeracity, verPresent, verOK := parseStrictStringArg(args, "veracity")
		if !verOK {
			return rawArgs, state, structuredRejectionResult(toolName, "error", "INVALID_VERACITY", "veracity",
				fmt.Sprintf("invalid veracity %q: veracity must be one of: %s", rawVeracity, strings.Join(AllowedVeracityValues, ", ")),
				true, map[string]any{"received": rawVeracity, "allowed_values": AllowedVeracityValues})
		}
		if verPresent && strings.TrimSpace(rawVeracity) != "" {
			normVer := strings.ToLower(strings.TrimSpace(rawVeracity))
			if !isAllowedString(normVer, AllowedVeracityValues) {
				return rawArgs, state, structuredRejectionResult(toolName, "error", "INVALID_VERACITY", "veracity",
					fmt.Sprintf("invalid veracity %q: veracity must be one of: %s", rawVeracity, strings.Join(AllowedVeracityValues, ", ")),
					true, map[string]any{"received": rawVeracity, "allowed_values": AllowedVeracityValues})
			}
		}
		if lim.MaxWriteChars > 0 && state.inputLength > lim.MaxWriteChars {
			return rawArgs, state, rejectTooLongResult(
				toolName, "content", state.inputLength, 0, lim.MaxWriteChars, lim.MaxWriteChars,
				fmt.Sprintf("content exceeds the %d-character write limit (input_length=%d). Please split this memory into atomic notes of <= %d characters each.",
					lim.MaxWriteChars, state.inputLength, lim.MaxWriteChars),
			)
		}
		state.attributedTo, state.metadataNormalized, changed = applyRememberAttribution(args, state.attributedTo, callerAgent)
		state.effectiveContent = content
		state.effectiveLength = state.inputLength

	case "mnemosyne_update":
		if lim.MaxWriteChars > 0 && state.inputLength > lim.MaxWriteChars {
			return rawArgs, state, rejectTooLongResult(
				toolName, "content", state.inputLength, 0, lim.MaxWriteChars, lim.MaxWriteChars,
				fmt.Sprintf("updated content exceeds the %d-character write limit (input_length=%d). Please split or summarize to <= %d characters.",
					lim.MaxWriteChars, state.inputLength, lim.MaxWriteChars),
			)
		}

	case "mnemosyne_validate":
		action, _ := args["action"].(string)
		newContent, _ := args["new_content"].(string)
		newLen := utf8.RuneCountInString(newContent)
		if action == "update" && lim.MaxWriteChars > 0 && newLen > lim.MaxWriteChars {
			return rawArgs, state, rejectTooLongResult(
				toolName, "new_content", newLen, 0, lim.MaxWriteChars, lim.MaxWriteChars,
				fmt.Sprintf("new_content exceeds the %d-character write limit (input_length=%d). Please split or summarize to <= %d characters.",
					lim.MaxWriteChars, newLen, lim.MaxWriteChars),
			)
		}

	case "mnemosyne_remember_canonical":
		body, _ := args["body"].(string)
		bodyLen := utf8.RuneCountInString(body)
		if lim.MaxWriteChars > 0 && bodyLen > lim.MaxWriteChars {
			return rawArgs, state, rejectTooLongResult(
				toolName, "body", bodyLen, 0, lim.MaxWriteChars, lim.MaxWriteChars,
				fmt.Sprintf("canonical body exceeds the %d-character write limit (input_length=%d). Please keep canonical entries <= %d characters.",
					lim.MaxWriteChars, bodyLen, lim.MaxWriteChars),
			)
		}
		if m := writtenByRe.FindStringSubmatch(body); len(m) > 1 {
			state.attributedTo = normalizeAgentName(m[1])
		}
		src, _ := args["source"].(string)
		author := state.attributedTo
		if author == "" {
			author = callerAgent
		}
		if (src == "" || src == "user") && author != "" {
			args["source"] = author
			state.attributedTo = author
			changed = true
		}

	case "mnemosyne_batch":
		if ops, ok := args["operations"].([]any); ok {
			batchAuthor := resolveAuthor(args, nil, "", callerAgent)
			for i, rawOp := range ops {
				opMap, ok := rawOp.(map[string]any)
				if !ok {
					continue
				}
				opContent, _ := opMap["content"].(string)
				if lim.MaxWriteChars > 0 {
					opLen := utf8.RuneCountInString(opContent)
					if opLen > lim.MaxWriteChars {
						return rawArgs, state, rejectTooLongResult(
							toolName, fmt.Sprintf("operations[%d].content", i), opLen, 0, lim.MaxWriteChars, lim.MaxWriteChars,
							fmt.Sprintf("operations[%d].content exceeds the %d-character write limit (input_length=%d). Please split into entries of <= %d characters.",
								i, lim.MaxWriteChars, opLen, lim.MaxWriteChars),
						)
					}
				}
				if action, _ := opMap["action"].(string); action == "remember" {
					footerAgent := ""
					if m := writtenByRe.FindStringSubmatch(opContent); len(m) > 1 {
						footerAgent = normalizeAgentName(m[1])
					}
					_, normalized, updated := applyRememberAttribution(opMap, footerAgent, batchAuthor)
					state.metadataNormalized = state.metadataNormalized || normalized
					changed = changed || updated
					continue
				}
				if _, hasMeta := opMap["metadata"]; hasMeta {
					metaObj, norm := normalizeMetadataValue(opMap["metadata"])
					if norm {
						opMap["metadata"] = metaObj
						state.metadataNormalized = true
						changed = true
					}
				}
			}
		}

	case "mnemosyne_recall", "mnemosyne_shared_recall", "mnemosyne_recall_full":
		state.query, _ = args["query"].(string)
		state.requestedLimit = parseLimitArg(args["limit"], 5)
		state.vecWeight = parseOptionalFloat(args["vec_weight"])
		state.ftsWeight = parseOptionalFloat(args["fts_weight"])
		state.importanceWeight = parseOptionalFloat(args["importance_weight"])
		// Fetch a wider candidate pool from upstream so hybrid re-ranking can rescue
		// high-FTS/vector/exact-ID memories even when low importance lowers upstream score.
		upstreamLimit := max(state.requestedLimit*5, 50)
		if upstreamLimit > 100 {
			upstreamLimit = 100
		}
		state.upstreamLimit = upstreamLimit
		if upstreamLimit > state.requestedLimit {
			args["limit"] = upstreamLimit
			changed = true
		}

	case "mnemosyne_triple_query":
		if rawLim, hasLim := args["limit"]; hasLim {
			state.requestedLimit = parseLimitArg(rawLim, 0)
			delete(args, "limit")
			changed = true
		}

	case "mnemosyne_export":
		if lim.ExportDir != "" {
			rawPath, _ := args["output_path"].(string)
			resolved, errMsg := resolveConfinedExportPath(lim.ExportDir, rawPath)
			if errMsg != "" {
				return rawArgs, state, structuredRejectionResult(toolName, "error", "INVALID_EXPORT_PATH", "output_path", errMsg, true, map[string]any{
					"allowed_dir": lim.ExportDir,
				})
			}
			if resolved != rawPath {
				args["output_path"] = resolved
				changed = true
			}
		}

	case "mnemosyne_import":
		if lim.ExportDir != "" {
			rawPath, _ := args["input_path"].(string)
			resolved, errMsg := resolveConfinedExportPath(lim.ExportDir, rawPath)
			if errMsg != "" {
				return rawArgs, state, structuredRejectionResult(toolName, "error", "INVALID_IMPORT_PATH", "input_path", errMsg, true, map[string]any{
					"allowed_dir": lim.ExportDir,
				})
			}
			if resolved != rawPath {
				args["input_path"] = resolved
				changed = true
			}
		}
	}

	if !changed {
		return rawArgs, state, nil
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return rawArgs, state, nil
	}
	return encoded, state, nil
}

func applyRememberAttribution(args map[string]any, footerAgent, callerAgent string) (author string, normalized, changed bool) {
	metadata, normalized := normalizeMetadataValue(args["metadata"])
	author = resolveAuthor(args, metadata, footerAgent, callerAgent)
	changed = normalized
	if _, explicit := metadata["written_by"]; !explicit && author != "" {
		metadata["written_by"] = author
		changed = true
	}
	if changed {
		args["metadata"] = metadata
	}
	return author, normalized, changed
}

func resolveAuthor(args, metaObj map[string]any, footerAgent, callerAgent string) string {
	if v, ok := metaObj["written_by"].(string); ok && strings.TrimSpace(v) != "" {
		return normalizeAgentName(v)
	}
	if v, ok := args["author_id"].(string); ok && strings.TrimSpace(v) != "" {
		return normalizeAgentName(v)
	}
	if footerAgent != "" {
		return footerAgent
	}
	return normalizeAgentName(callerAgent)
}

func parseLimitArg(v any, def int) int {
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil && i > 0 {
			return int(i)
		}
	case float64:
		if int(n) > 0 {
			return int(n)
		}
	case int:
		if n > 0 {
			return n
		}
	}
	return def
}

func parseOptionalFloat(v any) *float64 {
	switch n := v.(type) {
	case json.Number:
		if f, err := n.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return &f
		}
	case float64:
		if !math.IsNaN(n) && !math.IsInf(n, 0) {
			return &n
		}
	}
	return nil
}

func toFloat64(v any) float64 {
	switch n := v.(type) {
	case json.Number:
		f, _ := n.Float64()
		return f
	case float64:
		return n
	case int:
		return float64(n)
	}
	return 0
}

// postprocessToolCall enriches tool responses for B1, B6, B8, B9, retrieval hints, and consistent error flags.
func postprocessToolCall(ctx context.Context, b *Bridge, toolName string, rawArgs json.RawMessage, state preprocessState, result *mcp.CallToolResult) {
	if result == nil || len(result.Content) != 1 {
		return
	}
	textContent, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return
	}
	raw := bytes.TrimSpace([]byte(textContent.Text))
	if len(raw) == 0 || raw[0] != '{' {
		return
	}
	var payload map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return
	}

	lim := behaviorLimits{RecallCap: DefaultRecallCap, MaxWriteChars: DefaultMaxWriteChars, MaxSharedWriteChars: DefaultMaxSharedWriteChars}
	if b != nil {
		lim = b.limits()
	}

	// Ensure MCP isError and structured error_code align whenever upstream returns an error or filtered rejection.
	if errMsg, hasErr := payload["error"].(string); hasErr && errMsg != "" {
		result.IsError = true
		payload["ok"] = false
		if _, hasCode := payload["error_code"]; !hasCode {
			payload["error_code"] = classifyUpstreamErrorCode(errMsg)
		}
		if _, hasStatus := payload["status"]; !hasStatus {
			payload["status"] = "error"
		}
		if isMutationTool(toolName) {
			payload["stored"] = false
		}
		if encoded, err := json.Marshal(payload); err == nil {
			textContent.Text = string(encoded)
		}
		return
	}

	if isMutationTool(toolName) && (payload["status"] == "filtered" || payload["status"] == "filtered_shared") {
		result.IsError = true
		payload["ok"] = false
		payload["stored"] = false
		payload["error_code"] = "WRITE_POLICY_FILTERED"
		payload["error"] = "memory write was rejected by upstream write admission policy"
		if encoded, err := json.Marshal(payload); err == nil {
			textContent.Text = string(encoded)
		}
		return
	}

	if result.IsError {
		return
	}

	modified := false
	switch toolName {
	case "mnemosyne_remember":
		if payload["status"] == "stored" {
			preview, _ := payload["content_preview"].(string)
			memID, _ := payload["memory_id"].(string)
			bank, _ := payload["bank"].(string)
			if bank == "" {
				bank = "default"
			}
			payload["ok"] = true
			payload["stored"] = true
			payload["store"] = "private"
			payload["get_tool"] = "mnemosyne_get"
			if memID != "" {
				payload["get_arguments"] = map[string]any{"memory_id": memID, "bank": bank}
			}
			payload["input_length"] = state.inputLength
			payload["stored_length"] = state.effectiveLength
			payload["preview_length"] = utf8.RuneCountInString(preview)
			payload["truncated"] = false
			payload["preview_truncated"] = state.effectiveLength > rememberPreviewCap
			if lim.MaxWriteChars > 0 {
				payload["max_write_chars"] = lim.MaxWriteChars
			}
			payload["content_has_written_by_footer"] = state.hasWrittenByFooter
			if state.attributedTo != "" {
				payload["attributed_to"] = state.attributedTo
			}
			if state.metadataNormalized {
				payload["metadata_normalized"] = true
			}
			modified = true
		}

	case "mnemosyne_update":
		if payload["status"] == "updated" {
			payload["ok"] = true
			payload["stored"] = true
			modified = true
		} else if payload["status"] == "not_found" {
			result.IsError = true
			payload["ok"] = false
			payload["stored"] = false
			payload["error_code"] = "MEMORY_NOT_FOUND"
			payload["error"] = "memory_id not found"
			modified = true
		}

	case "mnemosyne_remember_canonical":
		if st, _ := payload["status"].(string); st == "created" || st == "unchanged" || st == "updated" || st == "stored" {
			payload["ok"] = true
			payload["stored"] = true
			modified = true
		}

	case "mnemosyne_move_canonical":
		if st, _ := payload["status"].(string); st == "moved" || st == "unchanged" {
			payload["ok"] = true
			payload["stored"] = st == "moved"
			modified = true
		}

	case "mnemosyne_shared_forget":
		if payload["status"] == "deleted" && b != nil && b.sharedStore != nil {
			if memID, _ := payload["memory_id"].(string); memID != "" {
				b.sharedStore.retireByMemoryID(ctx, memID)
			}
		}

	case "mnemosyne_shared_stats":
		if dbPath, _ := payload["shared_db"].(string); dbPath != "" && b != nil && b.sharedStore != nil {
			b.sharedStore.setSharedDBPathIfEmpty(dbPath)
		}

	case "mnemosyne_validate":
		if prev, ok := payload["previous_content"].(string); ok {
			prevLen := utf8.RuneCountInString(prev)
			payload["previous_content_length"] = prevLen
			payload["previous_content_preview_cap"] = validatePreviousPreviewCap
			payload["previous_content_truncated"] = prevLen >= validatePreviousPreviewCap
			modified = true
		}
		if b != nil && !b.unifySharedToDefault && b.sharedStore != nil && payload["store"] == "surface" {
			act, _ := payload["status"].(string)
			memID, _ := payload["memory_id"].(string)
			if memID != "" && (act == "validation_delete" || act == "validation_invalidate") {
				b.sharedStore.retireByMemoryID(ctx, memID)
			}
		}

	case "mnemosyne_stats":
		if b != nil {
			if b.version != "" {
				payload["bridge_version"] = b.version
			}
			if b.catalogFingerprint != "" {
				payload["catalog_fingerprint"] = b.catalogFingerprint
			}
			modified = true
		}
		if statsMap, ok := payload["stats"].(map[string]any); ok {
			if legacyTotal, hasLegacy := statsMap["total_memories"]; hasLegacy {
				statsMap["legacy_total_memories"] = legacyTotal
			}
			if beamMap, ok := statsMap["beam"].(map[string]any); ok {
				var wmTotal, emTotal int64
				if wm, ok := beamMap["working_memory"].(map[string]any); ok {
					wmTotal = int64(toFloat64(wm["total"]))
				}
				if em, ok := beamMap["episodic_memory"].(map[string]any); ok {
					emTotal = int64(toFloat64(em["total"]))
				}
				statsMap["active_beam_total_memories"] = wmTotal + emTotal
				statsMap["total_memories_note"] = "In beam mode, active memories are in stats.beam.working_memory.total + stats.beam.episodic_memory.total (active_beam_total_memories); total_memories counts only the legacy memories table."
			}
			modified = true
		}

	case "mnemosyne_diagnose":
		if b != nil {
			if b.version != "" {
				payload["bridge_version"] = b.version
			}
			if b.catalogFingerprint != "" {
				payload["catalog_fingerprint"] = b.catalogFingerprint
			}
			modified = true
		}

	case "mnemosyne_batch":
		if b != nil && b.unifySharedToDefault {
			if auditEvents, ok := payload["audit_events"].([]any); ok {
				for _, rawEv := range auditEvents {
					if ev, ok := rawEv.(map[string]any); ok {
						if ev["bank"] == "private" {
							ev["bank"] = "default"
							modified = true
						}
					}
				}
			}
		}

	case "mnemosyne_get":
		if payload["status"] == "ok" {
			payload["ok"] = true
			payload["found"] = true
			payload["store"] = "private"
			modified = true
		} else if payload["status"] == "not_found" {
			payload["ok"] = true
			payload["found"] = false
			payload["store"] = "private"
			modified = true
		}

	case "mnemosyne_recall", "mnemosyne_shared_recall":
		enrichAndRerankRecallPayload(ctx, b, toolName, rawArgs, state, payload)
		modified = true

	case "mnemosyne_triple_query":
		if state.requestedLimit > 0 {
			for _, key := range []string{"results", "triples"} {
				if arr, ok := payload[key].([]any); ok && len(arr) > state.requestedLimit {
					payload[key] = arr[:state.requestedLimit]
					if _, hasRC := payload["results_count"]; hasRC {
						payload["results_count"] = state.requestedLimit
					}
					if _, hasC := payload["count"]; hasC {
						payload["count"] = state.requestedLimit
					}
					modified = true
				}
			}
		}

	case "mnemosyne_graph_query":
		for _, key := range []string{"results", "edges", "nodes"} {
			if arr, ok := payload[key].([]any); ok {
				for _, rawItem := range arr {
					if m, ok := rawItem.(map[string]any); ok {
						if w, hasW := m["weight"]; hasW {
							rounded := math.Round(toFloat64(w)*10000) / 10000
							m["weight"] = rounded
							modified = true
						}
					}
				}
			}
		}
	}

	if modified {
		if encoded, err := json.Marshal(payload); err == nil {
			textContent.Text = string(encoded)
		}
	}
}

func enrichAndRerankRecallPayload(ctx context.Context, b *Bridge, toolName string, rawArgs json.RawMessage, state preprocessState, payload map[string]any) {
	results, _ := payload["results"].([]any)

	// B6: If upstream returned 0 hits for a multi-token query, try decomposing into high-signal tokens.
	if len(results) == 0 && strings.TrimSpace(state.query) != "" {
		tokens := extractFallbackTokens(state.query)
		if len(tokens) >= 2 && b != nil && b.backend != nil {
			merged, usedTokens := runTokenDecompositionFallback(ctx, b, toolName, rawArgs, tokens, state.requestedLimit*2)
			if len(merged) > 0 {
				results = merged
				payload["results"] = results
				payload["count"] = len(results)
				payload["fallback_used"] = true
				payload["fallback_strategy"] = "token_decomposition"
				payload["fallback_tokens"] = usedTokens
			}
		}
		if len(results) == 0 {
			payload["zero_result_diagnosis"] = "0 memories matched the upstream lexical gate. Try fewer, space-separated technical keywords or identifiers (1-2 terms) instead of a long multi-word or particle-heavy query."
		}
	}

	// Exact-identifier rescue: when the query contains a high-specificity identifier
	// (e.g. snake_case probe/symbol or long hex/UUID) that was dropped by upstream's
	// importance-weighted top_k cutoff, run one zero-importance-weight pass to rescue it.
	idTokens := extractIdentifierTokens(state.query)
	exactIDRescueUsed := false
	if len(idTokens) > 0 && state.importanceWeight == nil && b != nil && b.backend != nil && !resultsHaveExactIdentifier(results, idTokens) {
		rescued := runExactIdentifierRescue(ctx, b, toolName, rawArgs, idTokens)
		if len(rescued) > 0 {
			seenIDs := map[string]bool{}
			for _, rawItem := range results {
				if m, ok := rawItem.(map[string]any); ok {
					if id, _ := m["id"].(string); id != "" {
						seenIDs[id] = true
					}
				}
			}
			for _, item := range rescued {
				if m, ok := item.(map[string]any); ok {
					if id, _ := m["id"].(string); id != "" && !seenIDs[id] {
						seenIDs[id] = true
						results = append(results, m)
						exactIDRescueUsed = true
					}
				}
			}
		}
	}

	// B9 + B1: Annotate truncation/length fields and apply balanced hybrid re-ranking.
	vw, fw, iw := resolveHybridWeights(state.vecWeight, state.ftsWeight, state.importanceWeight)
	queryHasCJK := containsCJK(state.query)
	queryTokens := extractContentTokens(state.query)

	recallCap := DefaultRecallCap
	if b != nil {
		recallCap = b.limits().RecallCap
	}
	anyTruncated := false
	canRerank := len(results) > 1
	batchHasVec := false
	for _, rawItem := range results {
		if m, ok := rawItem.(map[string]any); ok && toFloat64(m["dense_score"]) > 0 {
			batchHasVec = true
			break
		}
	}
	for _, rawItem := range results {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		content, _ := item["content"].(string)
		cLen := utf8.RuneCountInString(content)
		truncated := cLen >= recallCap
		if truncated {
			anyTruncated = true
		}
		item["content_length"] = cLen
		item["recall_cap"] = recallCap
		item["truncated"] = truncated
		if toolName == "mnemosyne_recall" && truncated {
			item["full_retrieval_tool"] = "mnemosyne_get"
		}

		origScore := toFloat64(item["score"])
		if _, exists := item["upstream_score"]; !exists {
			item["upstream_score"] = origScore
		}
		vecScore := toFloat64(item["dense_score"])
		ftsScore := toFloat64(item["fts_score"])
		if ftsScore == 0 {
			ftsScore = toFloat64(item["keyword_score"])
		}
		impScore := toFloat64(item["importance"])
		decay := toFloat64(item["recency_decay"])
		if decay <= 0 {
			decay = 1.0
		}

		// Apply hybrid re-ranking when vector similarity or CJK query tokens are present.
		if vecScore > 0 || (queryHasCJK && len(queryTokens) > 0) {
			effectiveFTS := ftsScore
			if len(queryTokens) > 0 {
				ratio := tokenSubstringMatchRatio(content, queryTokens)
				if queryHasCJK {
					// Dampen CJK single-character scatter inflation where fts_score=1.0
					// even though 0 contiguous query words appear in content.
					effectiveFTS = 0.4*ftsScore + 0.6*ratio
				} else if ftsScore == 0 && ratio > 0 {
					effectiveFTS = ratio
				}
				item["token_match_ratio"] = math.Round(ratio*10000) / 10000
			}
			var hybrid float64
			if vecScore > 0 || batchHasVec {
				hybrid = vecScore*vw + effectiveFTS*fw + impScore*iw
			} else {
				// Vector score unavailable for the whole batch (e.g. unindexed bank); re-normalize fts + importance.
				denom := fw + iw
				if denom <= 0 {
					denom = 1.0
				}
				hybrid = (effectiveFTS*fw + impScore*iw) / denom
			}
			// Gentle recency modulation (85% base + 15% recency decay).
			hybrid = hybrid * (0.85 + 0.15*decay)
			if len(idTokens) > 0 && contentHasExactIdentifier(content, idTokens) {
				hybrid = min(1.0, hybrid+0.30)
				item["exact_id_match"] = true
			}
			item["score"] = math.Round(hybrid*10000) / 10000
			item["reranked"] = true
		} else if len(idTokens) > 0 && contentHasExactIdentifier(content, idTokens) {
			item["score"] = math.Round(min(1.0, origScore+0.30)*10000) / 10000
			item["exact_id_match"] = true
			item["reranked"] = true
		}
	}

	if canRerank || exactIDRescueUsed {
		sort.SliceStable(results, func(i, j int) bool {
			mi, _ := results[i].(map[string]any)
			mj, _ := results[j].(map[string]any)
			return toFloat64(mi["score"]) > toFloat64(mj["score"])
		})
		if state.requestedLimit > 0 && len(results) > state.requestedLimit {
			results = results[:state.requestedLimit]
			// Recalculate anyTruncated after slicing to limit.
			anyTruncated = false
			for _, r := range results {
				if m, ok := r.(map[string]any); ok {
					if t, _ := m["truncated"].(bool); t {
						anyTruncated = true
					}
				}
			}
		}
		payload["results"] = results
		payload["count"] = len(results)
	}
	if _, hasTopK := payload["top_k"]; hasTopK && state.requestedLimit > 0 {
		payload["top_k"] = state.requestedLimit
	}
	if explainMap, ok := payload["explain"].(map[string]any); ok {
		explainMap["bridge_rerank"] = map[string]any{
			"upstream_limit":  state.upstreamLimit,
			"requested_limit": state.requestedLimit,
			"reranked":        canRerank || exactIDRescueUsed,
			"exact_id_rescue": exactIDRescueUsed,
			"final_count":     len(results),
		}
	}

	if toolName == "mnemosyne_shared_recall" {
		if dbPath, _ := payload["shared_db"].(string); dbPath != "" && b != nil && b.sharedStore != nil {
			b.sharedStore.setSharedDBPathIfEmpty(dbPath)
		}
		payload["store"] = "surface"
		payload["get_tool"] = "mnemosyne_shared_get"
		if b != nil && b.sharedStore != nil {
			b.sharedStore.enrichSharedRecallResults(ctx, results)
		}
	} else if toolName == "mnemosyne_recall" {
		bank, _ := payload["bank"].(string)
		if bank == "" {
			bank = "default"
		}
		payload["store"] = "private"
		payload["get_tool"] = "mnemosyne_get"
		for _, rawItem := range results {
			if item, ok := rawItem.(map[string]any); ok {
				if id, _ := item["id"].(string); id != "" {
					item["store"] = "private"
					item["get_tool"] = "mnemosyne_get"
					item["get_arguments"] = map[string]any{"memory_id": id, "bank": bank}
				}
			}
		}
	}

	payload["recall_content_cap"] = recallCap
	payload["any_truncated"] = anyTruncated
}

func resolveHybridWeights(vecW, ftsW, impW *float64) (float64, float64, float64) {
	vw, fw, iw := 0.5, 0.3, 0.2
	if vecW != nil && *vecW >= 0 {
		vw = *vecW
	}
	if ftsW != nil && *ftsW >= 0 {
		fw = *ftsW
	}
	if impW != nil && *impW >= 0 {
		iw = *impW
	}
	sum := vw + fw + iw
	if sum <= 0 {
		return 0.5, 0.3, 0.2
	}
	return vw / sum, fw / sum, iw / sum
}

func containsCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			return true
		}
	}
	return false
}

// extractContentTokens splits a query into meaningful contiguous tokens, excluding
// standalone Japanese particles and single-character punctuation.
func extractContentTokens(query string) []string {
	rawFields := strings.FieldsFunc(query, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(",.;:!?()[]{}<>\"'、。・，．「」『』（）【】｜/\\", r)
	})
	var tokens []string
	seen := map[string]bool{}
	for _, f := range rawFields {
		t := strings.ToLower(strings.TrimSpace(f))
		if t == "" || japaneseParticles[t] {
			continue
		}
		// Strip trailing common Japanese particles glued to ASCII/kanji words when token is long enough.
		for _, suffix := range []string{"について", "に関する", "とは", "での", "への", "から", "まで"} {
			if strings.HasSuffix(t, suffix) && utf8.RuneCountInString(t) > utf8.RuneCountInString(suffix)+1 {
				t = strings.TrimSuffix(t, suffix)
				break
			}
		}
		if utf8.RuneCountInString(t) < 2 || japaneseParticles[t] {
			continue
		}
		if !seen[t] {
			seen[t] = true
			tokens = append(tokens, t)
		}
	}
	return tokens
}

func tokenSubstringMatchRatio(content string, tokens []string) float64 {
	if len(tokens) == 0 {
		return 0
	}
	lowerContent := strings.ToLower(content)
	matched := 0
	for _, tok := range tokens {
		if strings.Contains(lowerContent, tok) {
			matched++
		}
	}
	return float64(matched) / float64(len(tokens))
}

// extractFallbackTokens selects up to 3 high-signal tokens from a multi-word query
// for B6 fallback when the full query hits 0 results due to the upstream lexical gate.
func extractFallbackTokens(query string) []string {
	tokens := extractContentTokens(query)
	var filtered []string
	for _, t := range tokens {
		if englishStopwords[t] {
			continue
		}
		filtered = append(filtered, t)
	}
	if len(filtered) < 2 {
		return nil
	}
	// Prioritize technical/ASCII identifiers or longer tokens.
	sort.SliceStable(filtered, func(i, j int) bool {
		li := utf8.RuneCountInString(filtered[i])
		lj := utf8.RuneCountInString(filtered[j])
		return li > lj
	})
	if len(filtered) > 3 {
		filtered = filtered[:3]
	}
	return filtered
}

func runTokenDecompositionFallback(ctx context.Context, b *Bridge, toolName string, rawArgs json.RawMessage, tokens []string, perTokenLimit int) ([]any, []string) {
	if perTokenLimit < 5 {
		perTokenLimit = 5
	}
	baseArgs, ok := decodeArgsObject(rawArgs)
	if !ok {
		return nil, nil
	}

	seenIDs := map[string]bool{}
	var merged []any
	var usedTokens []string

	for _, tok := range tokens {
		subArgs := make(map[string]any, len(baseArgs))
		for k, v := range baseArgs {
			subArgs[k] = v
		}
		subArgs["query"] = tok
		subArgs["limit"] = perTokenLimit
		subRaw, err := json.Marshal(subArgs)
		if err != nil {
			continue
		}
		if tracker := callTrackerFromContext(ctx); tracker != nil {
			tracker.fallbackCalls++
		}
		respRaw, err := b.backend.call(ctx, "tools/call", toolName, &mcp.CallToolParams{
			Name: toolName, Arguments: json.RawMessage(subRaw),
		})
		if err != nil {
			continue
		}
		res, err := b.decodeToolResult(toolName, respRaw)
		if err != nil || res.IsError || len(res.Content) != 1 {
			continue
		}
		tc, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			continue
		}
		var subPayload map[string]any
		dec := json.NewDecoder(strings.NewReader(tc.Text))
		dec.UseNumber()
		if err := dec.Decode(&subPayload); err != nil {
			continue
		}
		subResults, _ := subPayload["results"].([]any)
		if len(subResults) > 0 {
			usedTokens = append(usedTokens, tok)
		}
		for _, item := range subResults {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			id, _ := m["id"].(string)
			if id == "" || seenIDs[id] {
				continue
			}
			seenIDs[id] = true
			merged = append(merged, m)
		}
	}
	return merged, usedTokens
}

const (
	maxFullGetBatch = 10
	maxFullGetIDLen = 256
)

type fullGetTarget struct {
	id   string
	item map[string]any
}

func validFullGetID(id string) bool {
	return id != "" && utf8.ValidString(id) && utf8.RuneCountInString(id) <= maxFullGetIDLen
}

func applyFullGetRecord(item map[string]any, fullContent string, meta any, hasMeta bool) {
	item["content"] = fullContent
	item["content_length"] = utf8.RuneCountInString(fullContent)
	item["truncated"] = false
	item["full_content_fetched"] = true
	delete(item, "full_retrieval_tool")
	if hasMeta && item["metadata"] == nil {
		item["metadata"] = meta
	}
}

func markFullGetUnfetched(item map[string]any, anyTruncated *bool) {
	item["full_content_fetched"] = false
	if t, _ := item["truncated"].(bool); t {
		*anyTruncated = true
	}
}

func parseFullGetV1Meta(raw json.RawMessage) ([]any, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false
	}
	rawMeta := fields["_meta"]
	if len(rawMeta) == 0 {
		return nil, false
	}
	var meta mcp.Meta
	if err := decodeNumbers(rawMeta, &meta); err != nil {
		return nil, false
	}
	entries, ok := meta[fullGetV1MetaKey].([]any)
	return entries, ok
}

func applyPrimaryGetResult(b *Bridge, item map[string]any, expectedID, expectedBank string, getRaw json.RawMessage, getErr error, anyTruncated *bool) (string, bool) {
	if getErr != nil {
		markFullGetUnfetched(item, anyTruncated)
		return "failed", false
	}
	getRes, decErr := b.decodeToolResult("mnemosyne_get", getRaw)
	if decErr != nil || getRes == nil || getRes.IsError {
		markFullGetUnfetched(item, anyTruncated)
		return "failed", false
	}
	getPayload, ok := decodeVerifiedToolPayloadStrict(getRes)
	if !ok {
		markFullGetUnfetched(item, anyTruncated)
		return "failed", false
	}
	errStr, hasErr, errOK := strictJSONString(getPayload, "error")
	errCodeStr, hasErrCode, errCodeOK := strictJSONString(getPayload, "error_code")
	okBool, hasOK, okFieldOK := strictJSONBool(getPayload, "ok")
	foundBool, hasFound, foundFieldOK := strictJSONBool(getPayload, "found")
	bankStr, hasBank, bankOK := strictJSONString(getPayload, "bank")
	statusStr, hasStatus, statusOK := strictJSONString(getPayload, "status")
	if !errOK || !errCodeOK || !okFieldOK || !foundFieldOK || !bankOK || !hasStatus || !statusOK {
		markFullGetUnfetched(item, anyTruncated)
		return "failed", false
	}
	if (hasErr && strings.TrimSpace(errStr) != "") || (hasErrCode && strings.TrimSpace(errCodeStr) != "") || (hasOK && !okBool) {
		markFullGetUnfetched(item, anyTruncated)
		return "failed", false
	}
	if hasBank && bankStr != expectedBank {
		markFullGetUnfetched(item, anyTruncated)
		return "failed", false
	}
	switch statusStr {
	case "ok":
		if hasFound && !foundBool {
			markFullGetUnfetched(item, anyTruncated)
			return "failed", false
		}
		if topID, hasTopID, topIDOK := strictJSONString(getPayload, "memory_id"); !topIDOK || (hasTopID && topID != expectedID) {
			markFullGetUnfetched(item, anyTruncated)
			return "failed", false
		}
		mem, ok := getPayload["memory"].(map[string]any)
		if !ok {
			markFullGetUnfetched(item, anyTruncated)
			return "failed", false
		}
		memID, hasID, memIDOK := strictJSONString(mem, "id")
		if !hasID || !memIDOK || memID == "" || memID != expectedID {
			markFullGetUnfetched(item, anyTruncated)
			return "failed", false
		}
		fullContent, ok := mem["content"].(string)
		if !ok {
			markFullGetUnfetched(item, anyTruncated)
			return "failed", false
		}
		meta, hasMeta := mem["metadata"]
		applyFullGetRecord(item, fullContent, meta, hasMeta)
		return "fetched", true
	case "not_found":
		if hasFound && foundBool {
			markFullGetUnfetched(item, anyTruncated)
			return "failed", false
		}
		if memRaw, hasMem := getPayload["memory"]; hasMem && memRaw != nil {
			markFullGetUnfetched(item, anyTruncated)
			return "failed", false
		}
		memID, hasID, memIDOK := strictJSONString(getPayload, "memory_id")
		if !hasID || !memIDOK || memID == "" || memID != expectedID {
			markFullGetUnfetched(item, anyTruncated)
			return "failed", false
		}
		markFullGetUnfetched(item, anyTruncated)
		return "not_found", true
	default:
		markFullGetUnfetched(item, anyTruncated)
		return "failed", false
	}
}

func recordFullGetOutcome(tracker *callTracker, status string) {
	switch status {
	case "fetched":
		tracker.fullFetched++
	case "not_found":
		tracker.fullNotFound++
	default:
		tracker.fullFailed++
	}
}

func (b *Bridge) fetchSingleFullGet(ctx context.Context, target fullGetTarget, bank string, tracker *callTracker, anyTruncated *bool) {
	if ctx.Err() != nil {
		markFullGetUnfetched(target.item, anyTruncated)
		tracker.fullFailed++
		return
	}
	getArgs, _ := json.Marshal(map[string]any{
		"memory_id": target.id,
		"bank":      bank,
	})
	getRaw, getErr := b.backend.call(ctx, "tools/call", "mnemosyne_get", &mcp.CallToolParams{
		Name:      "mnemosyne_get",
		Arguments: json.RawMessage(getArgs),
	})
	status, _ := applyPrimaryGetResult(b, target.item, target.id, bank, getRaw, getErr, anyTruncated)
	recordFullGetOutcome(tracker, status)
}

func validFullGetV1EntryFields(entry map[string]any, isOK bool) bool {
	for k := range entry {
		switch k {
		case "id", "status":
		case "content", "metadata":
			if !isOK {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func applyFullGetV1Extras(extras []fullGetTarget, entries []any, tracker *callTracker, anyTruncated *bool) int {
	if len(entries) > len(extras) {
		return 0
	}
	served := 0
	for i, rawEntry := range entries {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			break
		}
		entryID, ok := entry["id"].(string)
		if !ok || entryID != extras[i].id {
			break
		}
		status, ok := entry["status"].(string)
		if !ok {
			break
		}
		switch status {
		case "ok":
			if !validFullGetV1EntryFields(entry, true) {
				return served
			}
			fullContent, ok := entry["content"].(string)
			if !ok {
				return served
			}
			meta, hasMeta := entry["metadata"]
			applyFullGetRecord(extras[i].item, fullContent, meta, hasMeta)
			tracker.fullFetched++
			tracker.fullGetV1Hits++
			served++
		case "not_found":
			if !validFullGetV1EntryFields(entry, false) {
				return served
			}
			markFullGetUnfetched(extras[i].item, anyTruncated)
			tracker.fullNotFound++
			tracker.fullGetV1Hits++
			served++
		default:
			return served
		}
	}
	return served
}

// callRecallFull implements the composite mnemosyne_recall_full tool (B3).
func (b *Bridge) callRecallFull(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	tracker, ctx, finish := b.beginToolCall(ctx, "mnemosyne_recall_full")
	defer finish()
	if err := rejectContinuations(req); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()

	// Dispatch to mnemosyne_recall first (including B6 fallback and B9 re-ranking).
	recallReq := *req
	recallParams := *req.Params
	recallParams.Name = "mnemosyne_recall"
	recallReq.Params = &recallParams

	res, err := b.executeToolCall(ctx, &recallReq, tracker)
	if err != nil || res == nil || res.IsError || len(res.Content) != 1 {
		return res, err
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return res, nil
	}
	var payload map[string]any
	if err := decodeNumbers(json.RawMessage(tc.Text), &payload); err != nil {
		return res, nil
	}

	bank, _ := payload["bank"].(string)
	if bank == "" {
		bank = "default"
	}
	results, _ := payload["results"].([]any)
	var targets []fullGetTarget
	for _, rawItem := range results {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		id, _ := item["id"].(string)
		if id == "" {
			continue
		}
		targets = append(targets, fullGetTarget{id: id, item: item})
	}
	tracker.fullRequested = len(targets)
	anyTruncated := false

	for idx := 0; idx < len(targets); {
		if ctx.Err() != nil {
			for j := idx; j < len(targets); j++ {
				markFullGetUnfetched(targets[j].item, &anyTruncated)
				tracker.fullFailed++
			}
			break
		}
		primary := targets[idx]
		var extras []fullGetTarget
		var extraIDs []string
		if validFullGetID(primary.id) {
			extraSeen := map[string]bool{primary.id: true}
			for k := idx + 1; k < len(targets) && len(extras) < maxFullGetBatch-1; k++ {
				eid := targets[k].id
				if !validFullGetID(eid) || extraSeen[eid] {
					break
				}
				extraSeen[eid] = true
				extras = append(extras, targets[k])
				extraIDs = append(extraIDs, eid)
			}
		}

		getArgs, _ := json.Marshal(map[string]any{
			"memory_id": primary.id,
			"bank":      bank,
		})
		params := &mcp.CallToolParams{
			Name:      "mnemosyne_get",
			Arguments: json.RawMessage(getArgs),
		}
		if len(extraIDs) > 0 {
			params.Meta = mcp.Meta{fullGetV1MetaKey: extraIDs}
		}
		getRaw, getErr := b.backend.call(ctx, "tools/call", "mnemosyne_get", params)
		status, usable := applyPrimaryGetResult(b, primary.item, primary.id, bank, getRaw, getErr, &anyTruncated)
		recordFullGetOutcome(tracker, status)

		served := 0
		if usable && len(extras) > 0 {
			if entries, ok := parseFullGetV1Meta(getRaw); ok {
				served = applyFullGetV1Extras(extras, entries, tracker, &anyTruncated)
			}
		}
		for _, rem := range extras[served:] {
			b.fetchSingleFullGet(ctx, rem, bank, tracker, &anyTruncated)
		}
		idx += 1 + len(extras)
	}

	if tracker.fullRequested > 0 && tracker.fullFetched < tracker.fullRequested {
		tracker.fullPartials = 1
	}
	payload["any_truncated"] = anyTruncated
	payload["full_fetch"] = true
	if encoded, err := json.Marshal(payload); err == nil {
		tc.Text = string(encoded)
	}
	return res, nil
}

var identifierSplitRe = regexp.MustCompile(`[\s\[\]()"'` + "`" + `,;]+`)

func extractIdentifierTokens(query string) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range identifierSplitRe.Split(strings.TrimSpace(query), -1) {
		tok := strings.Trim(raw, ".:/\\")
		if len(tok) < 6 {
			continue
		}
		isASCII := true
		hasDigit := false
		hasUnderscore := false
		hasAlpha := false
		for _, r := range tok {
			if r > 127 {
				isASCII = false
				break
			}
			switch {
			case r >= '0' && r <= '9':
				hasDigit = true
			case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
				hasAlpha = true
			case r == '_':
				hasUnderscore = true
			case r == '-' || r == '.' || r == ':':
			default:
				isASCII = false
			}
		}
		if !isASCII || !hasAlpha {
			continue
		}
		if (hasUnderscore && len(tok) >= 6) || (hasDigit && len(tok) >= 12) {
			low := strings.ToLower(tok)
			if !seen[low] {
				seen[low] = true
				out = append(out, tok)
			}
		}
	}
	return out
}

func contentHasExactIdentifier(content string, idTokens []string) bool {
	low := strings.ToLower(content)
	for _, tok := range idTokens {
		if strings.Contains(low, strings.ToLower(tok)) {
			return true
		}
	}
	return false
}

func resultsHaveExactIdentifier(results []any, idTokens []string) bool {
	for _, rawItem := range results {
		if m, ok := rawItem.(map[string]any); ok {
			if c, _ := m["content"].(string); c != "" && contentHasExactIdentifier(c, idTokens) {
				return true
			}
		}
	}
	return false
}

func runExactIdentifierRescue(ctx context.Context, b *Bridge, toolName string, origRawArgs json.RawMessage, idTokens []string) []any {
	// Change ranking only. Dropping source, from_date or to_date here can
	// reintroduce a record explicitly excluded by the original recall.
	rescueArgs, ok := decodeArgsObject(origRawArgs)
	if !ok {
		return nil
	}
	rescueArgs["limit"] = 20
	rescueArgs["importance_weight"] = 0.0
	rescueArgs["fts_weight"] = 0.7
	rescueArgs["vec_weight"] = 0.3
	encoded, err := json.Marshal(rescueArgs)
	if err != nil {
		return nil
	}
	if tracker := callTrackerFromContext(ctx); tracker != nil {
		tracker.identifierRescueCalls++
	}
	raw, err := b.backend.call(ctx, "tools/call", toolName, &mcp.CallToolParams{
		Name:      toolName,
		Arguments: json.RawMessage(encoded),
	})
	if err != nil {
		return nil
	}
	res, err := b.decodeToolResult(toolName, raw)
	if err != nil || res == nil || res.IsError || len(res.Content) != 1 {
		return nil
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return nil
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(tc.Text), &p); err != nil {
		return nil
	}
	items, _ := p["results"].([]any)
	var matched []any
	for _, rawItem := range items {
		if m, ok := rawItem.(map[string]any); ok {
			if c, _ := m["content"].(string); c != "" && contentHasExactIdentifier(c, idTokens) {
				matched = append(matched, m)
			}
		}
	}
	return matched
}

func resolveConfinedExportPath(exportDir, rawPath string) (string, string) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", "path is required and must be a .json file inside the allowed export directory"
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", "path contains invalid NUL byte"
	}
	baseAbs, err := filepath.Abs(exportDir)
	if err != nil {
		return "", "invalid server export directory configuration"
	}
	_ = os.MkdirAll(baseAbs, 0o700)
	if resolvedBase, err := filepath.EvalSymlinks(baseAbs); err == nil {
		baseAbs = resolvedBase
	}
	var candidate string
	if filepath.IsAbs(trimmed) {
		candidate = filepath.Clean(trimmed)
	} else {
		candidate = filepath.Clean(filepath.Join(baseAbs, trimmed))
	}
	rel, err := filepath.Rel(baseAbs, candidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Sprintf("path %q escapes allowed export directory %s", rawPath, baseAbs)
	}
	if strings.ToLower(filepath.Ext(candidate)) != ".json" {
		return "", "export/import path must end with .json"
	}
	// Resolve existing parent directory to prevent symlink escape.
	parentDir := filepath.Dir(candidate)
	if resolvedParent, err := filepath.EvalSymlinks(parentDir); err == nil {
		relParent, rErr := filepath.Rel(baseAbs, resolvedParent)
		if rErr != nil || relParent == ".." || strings.HasPrefix(relParent, ".."+string(filepath.Separator)) {
			return "", fmt.Sprintf("path %q resolves via symlink outside allowed export directory", rawPath)
		}
		candidate = filepath.Join(resolvedParent, filepath.Base(candidate))
	}
	return candidate, ""
}
