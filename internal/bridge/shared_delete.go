package bridge

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type defaultRowState int

const (
	defaultRowUnknown defaultRowState = iota
	defaultRowPresent
	defaultRowAbsent
)

type batchOpExpectation struct {
	action   string
	memoryID string
}

type unifiedDeletePlan struct {
	eligible            bool
	backendTool         string
	rawArgs             json.RawMessage
	targetIDs           []string
	reqOps              []batchOpExpectation
	preCheckOmittedBank bool
}

func strictJSONInt(m map[string]any, key string) (val int, present, ok bool) {
	raw, exists := m[key]
	if !exists {
		return 0, false, true
	}
	n, isNum := raw.(json.Number)
	if !isNum {
		return 0, true, false
	}
	if strings.ContainsAny(n.String(), ".eE") {
		return 0, true, false
	}
	i, err := n.Int64()
	if err != nil {
		return 0, true, false
	}
	return int(i), true, true
}

func structuredContentDeleteConsistent(textPayload, structPayload map[string]any) bool {
	if structPayload == nil {
		return true
	}
	for _, k := range []string{"bank", "store", "deleted", "found", "failed_index", "operations_count", "results"} {
		tv, tHas := textPayload[k]
		sv, sHas := structPayload[k]
		if sHas && (!tHas || !jsonValuesEqual(tv, sv)) {
			return false
		}
	}
	return true
}

func decodeVerifiedToolPayloadStrict(res *mcp.CallToolResult) (map[string]any, bool) {
	payload, structPayload, ok := decodeVerifiedToolPayloadWithStruct(res)
	if !ok || !structuredContentDeleteConsistent(payload, structPayload) {
		return nil, false
	}
	return payload, true
}

func hasCommonDeleteRejection(payload map[string]any) bool {
	errStr, hasErr, errOK := strictJSONString(payload, "error")
	errCodeStr, hasErrCode, errCodeOK := strictJSONString(payload, "error_code")
	okBool, hasOK, okFieldOK := strictJSONBool(payload, "ok")
	deletedBool, hasDeleted, delFieldOK := strictJSONBool(payload, "deleted")
	foundBool, hasFound, foundFieldOK := strictJSONBool(payload, "found")
	if !errOK || !errCodeOK || !okFieldOK || !delFieldOK || !foundFieldOK {
		return true
	}
	return (hasErr && errStr != "") || (hasErrCode && strings.TrimSpace(errCodeStr) != "") ||
		(hasOK && !okBool) || (hasDeleted && !deletedBool) || (hasFound && !foundBool)
}

func parseDefaultRowPresenceResult(res *mcp.CallToolResult, expectedID string) defaultRowState {
	if res == nil || res.IsError {
		return defaultRowUnknown
	}
	payload, ok := decodeVerifiedToolPayloadStrict(res)
	if !ok || hasCommonDeleteRejection(payload) {
		return defaultRowUnknown
	}
	statusStr, hasStatus, statusOK := strictJSONString(payload, "status")
	_, hasFound, _ := strictJSONBool(payload, "found")
	foundBool, _, _ := strictJSONBool(payload, "found")
	bankStr, hasBank, bankOK := strictJSONString(payload, "bank")
	if !statusOK || !bankOK || (hasBank && bankStr != "default") {
		return defaultRowUnknown
	}
	switch statusStr {
	case "not_found":
		if hasFound && foundBool {
			return defaultRowUnknown
		}
		if memVal, hasMem := payload["memory"]; hasMem && memVal != nil {
			return defaultRowUnknown
		}
		respID, hasRespID, respIDOK := strictJSONString(payload, "memory_id")
		if !respIDOK || !hasRespID || respID != expectedID {
			return defaultRowUnknown
		}
		return defaultRowAbsent
	case "ok":
		if !hasStatus || (hasFound && !foundBool) {
			return defaultRowUnknown
		}
		memObj, ok := payload["memory"].(map[string]any)
		if !ok || memObj == nil {
			return defaultRowUnknown
		}
		gotID, hasID, idOK := strictJSONString(memObj, "id")
		if !hasID || !idOK || gotID != expectedID {
			return defaultRowUnknown
		}
		return defaultRowPresent
	default:
		return defaultRowUnknown
	}
}

func (b *Bridge) probeDefaultRowPresence(ctx context.Context, memoryID string, meta mcp.Meta) defaultRowState {
	if b == nil || b.backend == nil || strings.TrimSpace(memoryID) == "" {
		return defaultRowUnknown
	}
	getArgs, _ := json.Marshal(map[string]any{"memory_id": memoryID, "bank": "default"})
	rawResp, callErr := b.backend.call(ctx, "tools/call", "mnemosyne_get", &mcp.CallToolParams{
		Name:      "mnemosyne_get",
		Arguments: json.RawMessage(getArgs),
		Meta:      legacyMeta(meta),
	})
	if callErr != nil {
		return defaultRowUnknown
	}
	res, decErr := b.decodeToolResult("mnemosyne_get", rawResp)
	if decErr != nil {
		return defaultRowUnknown
	}
	return parseDefaultRowPresenceResult(res, memoryID)
}

func validateForgetDeleted(res *mcp.CallToolResult, requestedID string) bool {
	if res == nil || res.IsError || requestedID == "" {
		return false
	}
	payload, ok := decodeVerifiedToolPayloadStrict(res)
	if !ok || hasCommonDeleteRejection(payload) {
		return false
	}
	statusStr, hasStatus, statusOK := strictJSONString(payload, "status")
	memIDStr, hasMemID, memIDOK := strictJSONString(payload, "memory_id")
	bankStr, hasBank, bankOK := strictJSONString(payload, "bank")
	storeStr, hasStore, storeOK := strictJSONString(payload, "store")
	return hasStatus && statusOK && statusStr == "deleted" &&
		hasMemID && memIDOK && memIDStr == requestedID &&
		bankOK && (!hasBank || bankStr == "default") &&
		storeOK && (!hasStore || storeStr == "private" || storeStr == "default")
}

func validateValidateDeleted(res *mcp.CallToolResult, requestedID string) bool {
	if res == nil || res.IsError || requestedID == "" {
		return false
	}
	payload, ok := decodeVerifiedToolPayloadStrict(res)
	if !ok || hasCommonDeleteRejection(payload) {
		return false
	}
	statusStr, hasStatus, statusOK := strictJSONString(payload, "status")
	memIDStr, hasMemID, memIDOK := strictJSONString(payload, "memory_id")
	storeStr, hasStore, storeOK := strictJSONString(payload, "store")
	bankStr, hasBank, bankOK := strictJSONString(payload, "bank")
	return hasStatus && statusOK && statusStr == "validation_delete" &&
		hasMemID && memIDOK && memIDStr == requestedID &&
		hasStore && storeOK && storeStr == "private" &&
		hasBank && bankOK && bankStr == "default"
}

func validateBatchDeletedIDs(res *mcp.CallToolResult, reqOps []batchOpExpectation) ([]string, bool) {
	if res == nil || res.IsError || len(reqOps) == 0 {
		return nil, false
	}
	payload, ok := decodeVerifiedToolPayloadStrict(res)
	if !ok || hasCommonDeleteRejection(payload) {
		return nil, false
	}
	if _, hasFailedIdx := payload["failed_index"]; hasFailedIdx {
		return nil, false
	}
	statusStr, hasStatus, statusOK := strictJSONString(payload, "status")
	bankStr, hasBank, bankOK := strictJSONString(payload, "bank")
	opsCount, hasOpsCount, opsCountOK := strictJSONInt(payload, "operations_count")
	if !hasStatus || !statusOK || statusStr != "ok" ||
		!hasBank || !bankOK || bankStr != "default" ||
		!hasOpsCount || !opsCountOK || opsCount != len(reqOps) {
		return nil, false
	}
	resultsRaw, hasResults := payload["results"].([]any)
	if !hasResults || len(resultsRaw) != len(reqOps) {
		return nil, false
	}
	seenIdx := make([]bool, len(reqOps))
	seenDeleted := map[string]bool{}
	var deletedIDs []string
	for _, rawItem := range resultsRaw {
		item, ok := rawItem.(map[string]any)
		if !ok || item == nil {
			return nil, false
		}
		idx, hasIdx, idxOK := strictJSONInt(item, "index")
		actStr, hasAct, actOK := strictJSONString(item, "action")
		itemStatus, hasItemStatus, itemStatusOK := strictJSONString(item, "status")
		if !hasIdx || !idxOK || idx < 0 || idx >= len(reqOps) || seenIdx[idx] ||
			!hasAct || !actOK || actStr != reqOps[idx].action ||
			!hasItemStatus || !itemStatusOK || hasCommonDeleteRejection(item) {
			return nil, false
		}
		seenIdx[idx] = true
		switch actStr {
		case "forget":
			if itemStatus != "deleted" {
				return nil, false
			}
			itemMemID, hasItemMemID, itemMemIDOK := strictJSONString(item, "memory_id")
			if !hasItemMemID || !itemMemIDOK || itemMemID == "" || itemMemID != reqOps[idx].memoryID {
				return nil, false
			}
			if !seenDeleted[itemMemID] {
				seenDeleted[itemMemID] = true
				deletedIDs = append(deletedIDs, itemMemID)
			}
		case "invalidate":
			if itemStatus != "invalidated" {
				return nil, false
			}
		case "update":
			if itemStatus != "updated" {
				return nil, false
			}
		case "remember":
			if itemStatus != "stored" {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return deletedIDs, true
}

func validateUnifiedDeletedIDs(toolName string, res *mcp.CallToolResult, plan unifiedDeletePlan) []string {
	switch toolName {
	case "mnemosyne_shared_forget", "mnemosyne_forget":
		if validateForgetDeleted(res, plan.targetIDs[0]) {
			return []string{plan.targetIDs[0]}
		}
	case "mnemosyne_validate":
		if validateValidateDeleted(res, plan.targetIDs[0]) {
			return []string{plan.targetIDs[0]}
		}
	case "mnemosyne_batch":
		if deletedIDs, ok := validateBatchDeletedIDs(res, plan.reqOps); ok {
			return deletedIDs
		}
	}
	return nil
}

func (b *Bridge) confirmAbsentAndRetireUnifiedIDs(ctx context.Context, toolName string, ids []string, meta mcp.Meta) {
	if b == nil || b.sharedStore == nil || len(ids) == 0 {
		return
	}
	ref := callReference(ctx)
	retiredTotal := 0
	skippedNotAbsent := 0
	retireErrors := 0
	for _, id := range ids {
		if b.probeDefaultRowPresence(ctx, id, meta) != defaultRowAbsent {
			skippedNotAbsent++
			continue
		}
		retired, err := b.sharedStore.retireSlotsByMemoryID(ctx, id)
		if err != nil {
			retireErrors++
			continue
		}
		retiredTotal += retired
	}
	if retireErrors > 0 || skippedNotAbsent > 0 {
		b.logger.Warn("unified key retirement completed with skipped or failed cleanups",
			"tool", toolName, "call_ref", ref, "matched_deleted_ids", len(ids),
			"retired_slots", retiredTotal, "skipped_not_absent", skippedNotAbsent, "cleanup_errors", retireErrors)
		return
	}
	b.logger.Info("unified key slots retired after deletion",
		"tool", toolName, "call_ref", ref, "matched_deleted_ids", len(ids), "retired_slots", retiredTotal)
}

func classifyDefaultBankTarget(rawBank string, bankPresent bool) (explicitDefault, omittedBank bool) {
	if !bankPresent || rawBank == "" {
		return false, true
	}
	if rawBank == "default" {
		return true, false
	}
	return false, false
}

func planUnifiedDelete(toolName string, rawArgs json.RawMessage, args map[string]any) unifiedDeletePlan {
	switch toolName {
	case "mnemosyne_shared_forget":
		rawMemID, memPresent, memOK := parseStrictStringArg(args, "memory_id")
		memID := strings.TrimSpace(rawMemID)
		if !memOK || !memPresent || memID == "" {
			return unifiedDeletePlan{}
		}
		args["bank"] = "default"
		forcedArgs, _ := json.Marshal(args)
		return unifiedDeletePlan{
			eligible:    true,
			backendTool: "mnemosyne_forget",
			rawArgs:     forcedArgs,
			targetIDs:   []string{memID},
		}

	case "mnemosyne_forget":
		rawMemID, memPresent, memOK := parseStrictStringArg(args, "memory_id")
		rawBank, bankPresent, bankOK := parseStrictStringArg(args, "bank")
		memID := strings.TrimSpace(rawMemID)
		if !memOK || !memPresent || memID == "" || !bankOK {
			return unifiedDeletePlan{}
		}
		explicitDefault, omittedBank := classifyDefaultBankTarget(rawBank, bankPresent)
		if !explicitDefault && !omittedBank {
			return unifiedDeletePlan{}
		}
		return unifiedDeletePlan{
			eligible:            true,
			backendTool:         "mnemosyne_forget",
			rawArgs:             rawArgs,
			targetIDs:           []string{memID},
			preCheckOmittedBank: omittedBank,
		}

	case "mnemosyne_validate":
		action, actPresent, actOK := parseStrictStringArg(args, "action")
		if !actOK || !actPresent || action != "delete" {
			return unifiedDeletePlan{}
		}
		rawMemID, memPresent, memOK := parseStrictStringArg(args, "memory_id")
		if !memOK || !memPresent || rawMemID == "" {
			return unifiedDeletePlan{}
		}
		store, storePresent, storeOK := parseStrictStringArg(args, "store")
		bank, bankPresent, bankOK := parseStrictStringArg(args, "bank")
		if !storeOK || !bankOK {
			return unifiedDeletePlan{}
		}
		if storePresent {
			if store != "private" {
				return unifiedDeletePlan{}
			}
		} else {
			if bank == "surface" {
				return unifiedDeletePlan{}
			}
			if bank == "private" {
				bank = ""
				bankPresent = false
			}
		}
		explicitDefault, omittedBank := classifyDefaultBankTarget(bank, bankPresent)
		if !explicitDefault && !omittedBank {
			return unifiedDeletePlan{}
		}
		return unifiedDeletePlan{
			eligible:    true,
			backendTool: "mnemosyne_validate",
			rawArgs:     rawArgs,
			targetIDs:   []string{rawMemID},
		}

	case "mnemosyne_batch":
		if rawDry, hasDry := args["dry_run"]; hasDry && rawDry != nil {
			if isDry, isBool := rawDry.(bool); !isBool || isDry {
				return unifiedDeletePlan{}
			}
		}
		rawBank, bankPresent, bankOK := parseStrictStringArg(args, "bank")
		if !bankOK {
			return unifiedDeletePlan{}
		}
		explicitDefault, omittedBank := classifyDefaultBankTarget(rawBank, bankPresent)
		if !explicitDefault && !omittedBank {
			return unifiedDeletePlan{}
		}
		rawOps, opsOK := args["operations"].([]any)
		if !opsOK || len(rawOps) == 0 || len(rawOps) > 50 {
			return unifiedDeletePlan{}
		}
		reqOps := make([]batchOpExpectation, len(rawOps))
		var forgetIDs []string
		seenForget := map[string]bool{}
		for i, rawOp := range rawOps {
			opMap, ok := rawOp.(map[string]any)
			if !ok {
				return unifiedDeletePlan{}
			}
			act, actPresent, actOK := parseStrictStringArg(opMap, "action")
			if !actOK || !actPresent || act == "" {
				return unifiedDeletePlan{}
			}
			reqOps[i].action = act
			if act == "forget" {
				rawID, idPresent, idOK := parseStrictStringArg(opMap, "memory_id")
				memID := strings.TrimSpace(rawID)
				if !idOK || !idPresent || memID == "" {
					return unifiedDeletePlan{}
				}
				reqOps[i].memoryID = memID
				if !seenForget[memID] {
					seenForget[memID] = true
					forgetIDs = append(forgetIDs, memID)
				}
			}
		}
		if len(forgetIDs) == 0 {
			return unifiedDeletePlan{}
		}
		return unifiedDeletePlan{
			eligible:    true,
			backendTool: "mnemosyne_batch",
			rawArgs:     rawArgs,
			targetIDs:   forgetIDs,
			reqOps:      reqOps,
		}
	}
	return unifiedDeletePlan{}
}

func (b *Bridge) callUnifiedSharedForget(ctx context.Context, req *mcp.CallToolRequest, callerAgent string, outcome *string, responseBytes *int) (*mcp.CallToolResult, error) {
	args, ok := decodeArgsObject(req.Params.Arguments)
	if !ok {
		*outcome = "rejected_precheck"
		return structuredRejectionResult("mnemosyne_shared_forget", "error", "INVALID_JSON", "", "arguments must be a valid JSON object", false, nil), nil
	}
	plan := planUnifiedDelete("mnemosyne_shared_forget", req.Params.Arguments, args)
	if !plan.eligible || b.sharedStore == nil {
		return b.callUnifiedSharedForward(ctx, req, "mnemosyne_forget", callerAgent, outcome, responseBytes)
	}
	res, _, err := b.executeUnifiedDelete(ctx, req, plan, callerAgent, outcome, responseBytes)
	return res, err
}

func (b *Bridge) interceptUnifiedDeleteSync(ctx context.Context, req *mcp.CallToolRequest, callerAgent string, outcome *string, responseBytes *int) (*mcp.CallToolResult, bool, error) {
	if b == nil || !b.unifySharedToDefault || b.sharedStore == nil {
		return nil, false, nil
	}
	args, ok := decodeArgsObject(req.Params.Arguments)
	if !ok {
		return nil, false, nil
	}
	plan := planUnifiedDelete(req.Params.Name, req.Params.Arguments, args)
	if !plan.eligible {
		return nil, false, nil
	}
	return b.executeUnifiedDelete(ctx, req, plan, callerAgent, outcome, responseBytes)
}

func (b *Bridge) executeUnifiedDelete(ctx context.Context, req *mcp.CallToolRequest, plan unifiedDeletePlan, callerAgent string, outcome *string, responseBytes *int) (*mcp.CallToolResult, bool, error) {
	// Hold sharedStore.mu before checking the key index so concurrent keyed writes
	// cannot commit a slot between index inspection and backend deletion.
	b.sharedStore.mu.Lock()
	defer b.sharedStore.mu.Unlock()

	indexedMap, idxErr := b.sharedStore.indexedMemoryIDs(ctx, plan.targetIDs)
	if idxErr != nil {
		b.logger.Warn("unified key index lookup failed before deletion",
			"tool", req.Params.Name, "call_ref", callReference(ctx), "index_read_errors", 1)
	}

	processedArgs, preState, shortCircuit := preprocessToolCall(plan.backendTool, plan.rawArgs, callerAgent, b.limits())
	if shortCircuit != nil {
		*outcome = "rejected_precheck"
		return shortCircuit, true, nil
	}

	preConfirmed := !plan.preCheckOmittedBank
	if plan.preCheckOmittedBank && idxErr == nil && len(indexedMap) > 0 {
		preConfirmed = b.probeDefaultRowPresence(ctx, plan.targetIDs[0], req.Params.Meta) == defaultRowPresent
	}

	result, earlyRes, err := b.invokeBackendToolRaw(ctx, plan.backendTool, processedArgs, req.Params.Meta, outcome, responseBytes)
	if earlyRes != nil || err != nil {
		return earlyRes, true, err
	}

	var deletedIDs []string
	if idxErr == nil && len(indexedMap) > 0 {
		deletedIDs = validateUnifiedDeletedIDs(req.Params.Name, result, plan)
	}

	finalRes := b.finalizeBackendToolResult(ctx, plan.backendTool, processedArgs, preState, result, outcome)

	if preConfirmed && len(deletedIDs) > 0 {
		var toRetire []string
		for _, id := range deletedIDs {
			if indexedMap[id] {
				toRetire = append(toRetire, id)
			}
		}
		if len(toRetire) > 0 {
			b.confirmAbsentAndRetireUnifiedIDs(ctx, req.Params.Name, toRetire, req.Params.Meta)
		}
	}

	return finalRes, true, nil
}
