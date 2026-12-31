package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Normalized catalog of the 4.2.5 host fork with the pinned MCP SDK.
// Warn on startup drift. Reconnects must match the actual startup catalog.
const expectedCatalogFingerprint = "f2deb53b92d845efe911c0638659eb62b1f99f9bd68ef0f783c8a6a1d450c967"

// Core advertises its two private key operations only in unified mode.
const expectedCoreKeysFingerprint = "1286d65c7e1a486de0eacf6aa61b0823bba4db1e0c711c00b9e57470b134dc8c"

type backendCatalog struct {
	tools, prompts []json.RawMessage
	info           mcp.InitializeResult
	fingerprint    [32]byte
}

func readCatalog(ctx context.Context, client *legacyClient) (backendCatalog, error) {
	catalog := backendCatalog{info: client.info}
	var err error
	if client.info.Capabilities.Tools != nil {
		catalog.tools, err = client.catalog(ctx, "tools/list", "tools")
		if err != nil {
			return catalog, err
		}
	}
	if client.info.Capabilities.Prompts != nil {
		catalog.prompts, err = client.catalog(ctx, "prompts/list", "prompts")
		if err != nil {
			return catalog, err
		}
	}
	// Catalog order and JSON object key order are insignificant. UseNumber keeps
	// arbitrary schema integers exact. Reconnection must not silently serve a
	// changed contract under schemas already cached by frontend clients.
	identity := map[string]any{
		"instructions":       catalog.info.Instructions,
		"tools_capability":   catalog.info.Capabilities.Tools != nil,
		"prompts_capability": catalog.info.Capabilities.Prompts != nil,
	}
	for kind, entries := range map[string][]json.RawMessage{"tools": catalog.tools, "prompts": catalog.prompts} {
		items := map[string]any{}
		for _, raw := range entries {
			var fields map[string]any
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			if err := decoder.Decode(&fields); err != nil {
				return catalog, err
			}
			name, _ := fields["name"].(string)
			if name == "" || items[name] != nil {
				return catalog, errors.New("backend catalog has missing or duplicate names")
			}
			items[name] = fields
		}
		identity[kind] = items
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return catalog, err
	}
	catalog.fingerprint = sha256.Sum256(encoded)
	return catalog, nil
}

// Only a single unstructured JSON OBJECT can be promoted. Existing structured
// data, output schemas, arrays, strings, multi-content and non-JSON stay intact.
// In particular there is no recursive unquoting and no float64 round-trip.
func promoteJSON(result *mcp.CallToolResult) {
	if result.StructuredContent != nil || len(result.Content) != 1 {
		return
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return
	}
	raw := bytes.TrimSpace([]byte(text.Text))
	if len(raw) > 0 && raw[0] == '{' && json.Valid(raw) {
		result.StructuredContent = json.RawMessage(raw)
	}
}
