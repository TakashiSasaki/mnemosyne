package bridge

import (
	"context"
	"encoding/json"
	"testing"
)

func TestSplitSurfacePrefixExactReversible(t *testing.T) {
	cases := []struct {
		name       string
		input      string
		wantKind   string
		wantPrefix string
		wantBody   string
	}{
		{
			name:       "standard_meta",
			input:      "Surface meta: hello world",
			wantKind:   "meta",
			wantPrefix: "Surface meta: ",
			wantBody:   "hello world",
		},
		{
			name:       "trailing_whitespace_preserved_in_body",
			input:      "Surface meta: hello  ",
			wantKind:   "meta",
			wantPrefix: "Surface meta: ",
			wantBody:   "hello  ",
		},
		{
			name:       "leading_and_inter_whitespace",
			input:      "  Surface preference:   dark mode  ",
			wantKind:   "preference",
			wantPrefix: "  Surface preference:   ",
			wantBody:   "dark mode  ",
		},
		{
			name:       "no_prefix_plain",
			input:      "plain note without prefix",
			wantKind:   "meta",
			wantPrefix: "",
			wantBody:   "plain note without prefix",
		},
		{
			name:       "no_prefix_with_spaces",
			input:      "  plain note  ",
			wantKind:   "meta",
			wantPrefix: "  ",
			wantBody:   "plain note  ",
		},
		{
			name:       "empty",
			input:      "",
			wantKind:   "meta",
			wantPrefix: "",
			wantBody:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, prefix, body := splitSurfacePrefixExact(tc.input)
			if kind != tc.wantKind || prefix != tc.wantPrefix || body != tc.wantBody {
				t.Fatalf("got (%q, %q, %q), want (%q, %q, %q)", kind, prefix, body, tc.wantKind, tc.wantPrefix, tc.wantBody)
			}
			if prefix+body != tc.input {
				t.Fatalf("reversibility failed: %q + %q = %q != %q", prefix, body, prefix+body, tc.input)
			}
		})
	}

	// Existing splitSurfacePrefix behavior remains unchanged.
	k, b := splitSurfacePrefix("Surface meta: hello  ")
	if k != "meta" || b != "hello" {
		t.Fatalf("splitSurfacePrefix changed: got (%q, %q)", k, b)
	}
}

func TestSharedGetIncludeContentUnified(t *testing.T) {
	f := newUnifiedDeleteFixture(t)
	b, s, _ := startUnifiedDeleteBridge(t, f, true)
	defer s.Close()
	defer b.Close()

	// Verify tools/list exposes include_content on mnemosyne_shared_get.
	_, listResp, _ := rpc(t, s.URL, "tools/list", map[string]any{})
	var foundSharedGet bool
	for _, raw := range rpcResult(t, listResp)["tools"].([]any) {
		tm := raw.(map[string]any)
		if tm["name"] == "mnemosyne_shared_get" {
			foundSharedGet = true
			schema := tm["inputSchema"].(map[string]any)
			props := schema["properties"].(map[string]any)
			ic, ok := props["include_content"].(map[string]any)
			if !ok || ic["type"] != "boolean" || ic["default"] != false {
				t.Fatalf("unexpected include_content schema: %#v", props["include_content"])
			}
		}
	}
	if !foundSharedGet {
		t.Fatal("mnemosyne_shared_get not found in tools/list")
	}

	// Create v1, update to v2, and also test an unprefixed default-bank record + forgotten history entry.
	key := "policy:test:include_content"
	r1, err1 := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"key":     key,
		"kind":    "meta",
		"content": "rule version 1",
	}, "codex")
	if err1 || r1["stored"] != true {
		t.Fatalf("v1 store failed: isErr=%v out=%#v", err1, r1)
	}
	id1 := r1["memory_id"].(string)

	r2, err2 := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"key":              key,
		"kind":             "meta",
		"content":          "rule version 2",
		"expected_version": 1,
	}, "codex")
	if err2 || r2["stored"] != true {
		t.Fatalf("v2 store failed: isErr=%v out=%#v", err2, r2)
	}
	id2 := r2["memory_id"].(string)
	origContentV2 := "Surface meta: rule version 2"

	// 1. Default mnemosyne_shared_get(key=...) omits memory.content and returns prefix + body == original content.
	gDef, gDefErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key}, "codex")
	if gDefErr || gDef["found"] != true {
		t.Fatalf("default shared_get failed: isErr=%v out=%#v", gDefErr, gDef)
	}
	memDef := gDef["memory"].(map[string]any)
	if _, hasContent := memDef["content"]; hasContent {
		t.Fatalf("expected memory.content to be omitted by default, got %#v", memDef["content"])
	}
	if memDef["prefix"] != "Surface meta: " || memDef["body"] != "rule version 2" {
		t.Fatalf("unexpected prefix/body: prefix=%#v body=%#v", memDef["prefix"], memDef["body"])
	}
	if memDef["prefix"].(string)+memDef["body"].(string) != origContentV2 {
		t.Fatalf("prefix + body mismatch: %q", memDef["prefix"].(string)+memDef["body"].(string))
	}
	if _, hasMeta := memDef["metadata"].(string); !hasMeta {
		t.Fatalf("expected metadata JSON string preserved, got %#v", memDef["metadata"])
	}
	if _, hasParsed := memDef["metadata_parsed"].(map[string]any); !hasParsed {
		t.Fatalf("expected metadata_parsed preserved, got %#v", memDef["metadata_parsed"])
	}

	// 2. include_content=true returns memory.content and prefix + body == content.
	gInc, gIncErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key, "include_content": true}, "codex")
	if gIncErr || gInc["found"] != true {
		t.Fatalf("include_content=true shared_get failed: isErr=%v out=%#v", gIncErr, gInc)
	}
	memInc := gInc["memory"].(map[string]any)
	if memInc["content"] != origContentV2 {
		t.Fatalf("expected content=%q, got %#v", origContentV2, memInc["content"])
	}
	if memInc["prefix"].(string)+memInc["body"].(string) != memInc["content"].(string) {
		t.Fatalf("prefix + body != content")
	}

	// 3. include_history=true: default omits history[].content, include_content=true restores it, forgotten entry omits prefix/body/content.
	// Insert a forgotten v0 entry into history to verify redaction.
	_, sqlErr := b.sharedStore.keysDB.ExecContext(context.Background(), `
		INSERT INTO shared_key_history(
			key, version, memory_id, kind, content, body, importance, veracity,
			metadata_json, written_by, created_at, superseded_at, superseded_by_version, superseded_by_memory_id
		) VALUES (?, 0, 'mem_forgotten_0', 'meta', 'Surface meta: secret forgotten', 'secret forgotten', 0.8, 'stated', '{}', 'codex', '2026-01-01T00:00:00Z', '2026-01-02T00:00:00Z', NULL, NULL)
	`, key)
	if sqlErr != nil {
		t.Fatalf("insert forgotten history row: %v", sqlErr)
	}

	ghDef, ghDefErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key, "include_history": true}, "codex")
	if ghDefErr {
		t.Fatalf("include_history default failed: %#v", ghDef)
	}
	histDef := ghDef["history"].([]any)
	if len(histDef) != 3 {
		t.Fatalf("expected 3 history entries, got %d", len(histDef))
	}
	for _, rawH := range histDef {
		hm := rawH.(map[string]any)
		if hm["forgotten"] == true {
			for _, k := range []string{"content", "body", "prefix", "metadata"} {
				if _, exists := hm[k]; exists {
					t.Fatalf("forgotten history entry leaked %q: %#v", k, hm)
				}
			}
		} else {
			if _, hasContent := hm["content"]; hasContent {
				t.Fatalf("expected history[].content omitted by default, got %#v", hm)
			}
			if _, hasPrefix := hm["prefix"].(string); !hasPrefix {
				t.Fatalf("expected history[].prefix, got %#v", hm)
			}
			if _, hasBody := hm["body"].(string); !hasBody {
				t.Fatalf("expected history[].body, got %#v", hm)
			}
		}
	}

	ghInc, ghIncErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key, "include_history": true, "include_content": true}, "codex")
	if ghIncErr {
		t.Fatalf("include_history include_content=true failed: %#v", ghInc)
	}
	for _, rawH := range ghInc["history"].([]any) {
		hm := rawH.(map[string]any)
		if hm["forgotten"] == true {
			for _, k := range []string{"content", "body", "prefix", "metadata"} {
				if _, exists := hm[k]; exists {
					t.Fatalf("forgotten history entry leaked %q when include_content=true: %#v", k, hm)
				}
			}
		} else {
			c, ok := hm["content"].(string)
			if !ok || c == "" {
				t.Fatalf("expected history[].content with include_content=true, got %#v", hm)
			}
			if hm["prefix"].(string)+hm["body"].(string) != c {
				t.Fatalf("history prefix + body != content: %#v", hm)
			}
		}
	}

	// 4. Unprefixed content looked up by key still satisfies prefix + body == original_content.
	unprefixedKey := "policy:test:unprefixed"
	unprefixedContent := "No surface prefix here  "
	metaBytes, _ := json.Marshal(map[string]any{"shared_key": unprefixedKey, "surface_kind": "meta"})
	f.mu.Lock()
	f.workingByBank["default"]["mem_unprefixed"] = map[string]any{
		"id":       "mem_unprefixed",
		"content":  unprefixedContent,
		"metadata": string(metaBytes),
	}
	f.mu.Unlock()
	_, errUp := b.sharedStore.keysDB.ExecContext(context.Background(), `
		INSERT INTO shared_key_slots(key, current_memory_id, version, kind, content, body, importance, veracity, metadata_json, written_by, updated_by, created_at, updated_at, owned_memory_id)
		VALUES (?, 'mem_unprefixed', 1, 'meta', ?, 'No surface prefix here', 0.8, 'stated', ?, 'codex', 'codex', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 1)
	`, unprefixedKey, unprefixedContent, string(metaBytes))
	if errUp != nil {
		t.Fatalf("insert unprefixed slot: %v", errUp)
	}
	gUnp, gUnpErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": unprefixedKey}, "codex")
	if gUnpErr || gUnp["found"] != true {
		t.Fatalf("unprefixed shared_get failed: isErr=%v out=%#v", gUnpErr, gUnp)
	}
	memUnp := gUnp["memory"].(map[string]any)
	if _, hasContent := memUnp["content"]; hasContent {
		t.Fatalf("expected unprefixed memory.content omitted by default")
	}
	if memUnp["prefix"].(string)+memUnp["body"].(string) != unprefixedContent {
		t.Fatalf("unprefixed reversibility failed: %q + %q != %q", memUnp["prefix"], memUnp["body"], unprefixedContent)
	}

	// 5. Non-boolean include_content is rejected with INVALID_ARGUMENT.
	gBad, gBadErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key, "include_content": "true"}, "codex")
	if !gBadErr || gBad["error_code"] != "INVALID_ARGUMENT" {
		t.Fatalf("expected INVALID_ARGUMENT for string include_content, got isErr=%v out=%#v", gBadErr, gBad)
	}

	// 6. Backward compatibility:
	//    (a) unified mnemosyne_shared_get(memory_id=...) passthrough keeps content.
	gByID, gByIDErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"memory_id": id2}, "codex")
	if gByIDErr || gByID["status"] != "ok" {
		t.Fatalf("unified shared_get(memory_id) failed: isErr=%v out=%#v", gByIDErr, gByID)
	}
	if gByID["memory"].(map[string]any)["content"] != origContentV2 {
		t.Fatalf("expected passthrough memory.content preserved, got %#v", gByID["memory"])
	}
	//    (b) mnemosyne_get(key=...) (interceptGetIfShared) keeps content by default.
	mgByKey, mgErr := callToolWithStatus(t, s.URL, "mnemosyne_get", map[string]any{"key": key, "include_history": true}, "codex")
	if mgErr || mgByKey["status"] != "ok" {
		t.Fatalf("mnemosyne_get(key) failed: isErr=%v out=%#v", mgErr, mgByKey)
	}
	if mgByKey["memory"].(map[string]any)["content"] != origContentV2 {
		t.Fatalf("expected mnemosyne_get(key) to preserve memory.content, got %#v", mgByKey["memory"])
	}
	for _, rawH := range mgByKey["history"].([]any) {
		hm := rawH.(map[string]any)
		if hm["forgotten"] != true && hm["content"] == nil {
			t.Fatalf("expected mnemosyne_get(key) history[].content preserved, got %#v", hm)
		}
	}
	_ = id1
}

func TestSharedGetIncludeContentNonUnified(t *testing.T) {
	sf := newSQLiteSharedFixture(t)
	b, s := startSQLiteSharedBridge(t, sf, "agy")
	defer s.Close()
	defer b.Close()

	key := "policy:nonunified:include_content"
	r1, err1 := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"key":     key,
		"kind":    "meta",
		"content": "non-unified v1",
	}, "codex")
	if err1 || r1["stored"] != true {
		t.Fatalf("non-unified store failed: isErr=%v out=%#v", err1, r1)
	}
	memID := r1["memory_id"].(string)
	origContent := "Surface meta: non-unified v1"

	// By key (default: omits content, includes prefix + body == origContent).
	gKeyDef, gKeyErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key, "include_history": true}, "codex")
	if gKeyErr || gKeyDef["found"] != true {
		t.Fatalf("non-unified shared_get(key) failed: isErr=%v out=%#v", gKeyErr, gKeyDef)
	}
	memKey := gKeyDef["memory"].(map[string]any)
	if _, hasContent := memKey["content"]; hasContent {
		t.Fatalf("expected non-unified shared_get(key) to omit content by default")
	}
	if memKey["prefix"].(string)+memKey["body"].(string) != origContent {
		t.Fatalf("non-unified prefix + body mismatch: %#v", memKey)
	}
	histDef := gKeyDef["history"].([]any)
	if _, hasContent := histDef[0].(map[string]any)["content"]; hasContent {
		t.Fatalf("expected non-unified history[].content omitted by default")
	}

	// By key with include_content=true.
	gKeyInc, gKeyIncErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key, "include_content": true, "include_history": true}, "codex")
	if gKeyIncErr || gKeyInc["memory"].(map[string]any)["content"] != origContent {
		t.Fatalf("non-unified include_content=true failed: isErr=%v out=%#v", gKeyIncErr, gKeyInc)
	}
	histInc := gKeyInc["history"].([]any)
	if histInc[0].(map[string]any)["content"] != origContent {
		t.Fatalf("expected non-unified history[].content with include_content=true, got %#v", histInc[0])
	}

	// By memory_id (default omits content, include_content=true includes content).
	gIDDef, gIDErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"memory_id": memID}, "codex")
	if gIDErr || gIDDef["found"] != true {
		t.Fatalf("non-unified shared_get(memory_id) failed: isErr=%v out=%#v", gIDErr, gIDDef)
	}
	memIDMap := gIDDef["memory"].(map[string]any)
	if _, hasContent := memIDMap["content"]; hasContent {
		t.Fatalf("expected non-unified shared_get(memory_id) to omit content by default")
	}
	if memIDMap["prefix"].(string)+memIDMap["body"].(string) != origContent {
		t.Fatalf("non-unified getByID prefix + body mismatch: %#v", memIDMap)
	}

	gIDInc, gIDIncErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"memory_id": memID, "include_content": true}, "codex")
	if gIDIncErr || gIDInc["memory"].(map[string]any)["content"] != origContent {
		t.Fatalf("non-unified shared_get(memory_id, include_content=true) failed: isErr=%v out=%#v", gIDIncErr, gIDInc)
	}

	// mnemosyne_get(key=...) in non-unified mode keeps content by default.
	mg, mgErr := callToolWithStatus(t, s.URL, "mnemosyne_get", map[string]any{"key": key}, "codex")
	if mgErr || mg["memory"].(map[string]any)["content"] != origContent {
		t.Fatalf("non-unified mnemosyne_get(key) failed to preserve content: isErr=%v out=%#v", mgErr, mg)
	}
}
