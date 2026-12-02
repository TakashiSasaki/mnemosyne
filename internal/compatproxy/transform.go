package compatproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// MaxJSONDepth bounds nested JSON objects and arrays to prevent stack/memory exhaustion.
const MaxJSONDepth = 64

// ModelProfile defines parameter compatibility transforms for an allowlisted model.
type ModelProfile struct {
	ConvertMaxTokens bool
	DropTemperature  bool
	DropStop         bool
}

// DefaultProfiles returns a copy of the tested model compatibility profiles.
func DefaultProfiles() map[string]ModelProfile {
	return map[string]ModelProfile{
		"gpt-6-luna": {
			ConvertMaxTokens: true,
			DropTemperature:  true,
			DropStop:         true,
		},
	}
}

// RequestMeta records allowlisted, non-secret metadata about a transformed request.
type RequestMeta struct {
	Model      string
	Transforms []string
}

// ValidationError represents a client request validation failure suitable for safe HTTP 4xx responses.
type ValidationError struct {
	Status  int
	Code    string
	Param   string
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}

// TransformRequest validates a chat completions JSON object and applies the allowlisted
// model profile transformations without modifying prompt, model, response_format, or unrelated fields.
func TransformRequest(body []byte, profiles map[string]ModelProfile) ([]byte, RequestMeta, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, RequestMeta{}, &ValidationError{
			Status:  400,
			Code:    "invalid_json",
			Message: "request body must be a JSON object",
		}
	}

	root, err := parseStrictJSONObject(body)
	if err != nil {
		return nil, RequestMeta{}, &ValidationError{
			Status:  400,
			Code:    "invalid_json",
			Message: err.Error(),
		}
	}

	rawModel, hasModel := root["model"]
	model, ok := rawModel.(string)
	if !hasModel || !ok || strings.TrimSpace(model) == "" {
		return nil, RequestMeta{}, &ValidationError{
			Status:  400,
			Code:    "invalid_type",
			Param:   "model",
			Message: "model must be a non-empty string",
		}
	}

	profile, allowed := profiles[model]
	if !allowed {
		return nil, RequestMeta{}, &ValidationError{
			Status:  400,
			Code:    "model_not_allowed",
			Param:   "model",
			Message: "model is not in the proxy allowlist",
		}
	}

	if rawStream, hasStream := root["stream"]; hasStream {
		streamBool, ok := rawStream.(bool)
		if !ok {
			return nil, RequestMeta{}, &ValidationError{
				Status:  400,
				Code:    "invalid_type",
				Param:   "stream",
				Message: "stream must be a boolean",
			}
		}
		if streamBool {
			return nil, RequestMeta{}, &ValidationError{
				Status:  400,
				Code:    "streaming_not_supported",
				Param:   "stream",
				Message: "streaming is not supported by this proxy",
			}
		}
	}

	rawMaxTokens, hasMaxTokens := root["max_tokens"]
	rawMaxCompletion, hasMaxCompletion := root["max_completion_tokens"]
	if hasMaxTokens && hasMaxCompletion {
		return nil, RequestMeta{}, &ValidationError{
			Status:  400,
			Code:    "conflicting_parameters",
			Param:   "max_tokens",
			Message: "cannot specify both max_tokens and max_completion_tokens",
		}
	}

	var transforms []string

	if hasMaxTokens {
		num, err := parsePositiveIntJSONNumber(rawMaxTokens)
		if err != nil {
			return nil, RequestMeta{}, &ValidationError{
				Status:  400,
				Code:    "invalid_value",
				Param:   "max_tokens",
				Message: "max_tokens must be a positive integer",
			}
		}
		if profile.ConvertMaxTokens {
			delete(root, "max_tokens")
			root["max_completion_tokens"] = num
			transforms = append(transforms, "max_tokens->max_completion_tokens")
		}
	}

	if hasMaxCompletion {
		if _, err := parsePositiveIntJSONNumber(rawMaxCompletion); err != nil {
			return nil, RequestMeta{}, &ValidationError{
				Status:  400,
				Code:    "invalid_value",
				Param:   "max_completion_tokens",
				Message: "max_completion_tokens must be a positive integer",
			}
		}
	}

	if profile.DropTemperature {
		if _, hasTemp := root["temperature"]; hasTemp {
			delete(root, "temperature")
			transforms = append(transforms, "drop_temperature")
		}
	}

	if profile.DropStop {
		if _, hasStop := root["stop"]; hasStop {
			delete(root, "stop")
			transforms = append(transforms, "drop_stop")
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(root); err != nil {
		return nil, RequestMeta{}, fmt.Errorf("encode transformed request: %w", err)
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return out, RequestMeta{Model: model, Transforms: transforms}, nil
}

func parsePositiveIntJSONNumber(v any) (json.Number, error) {
	num, ok := v.(json.Number)
	if !ok {
		return "", errors.New("not a JSON number")
	}
	s := num.String()
	if s == "" || strings.ContainsAny(s, ".eE+-") {
		// Reject floats, scientific notation, explicit signs; allow pure positive integer digits.
		// Note: '-' is already rejected here; '+' is invalid JSON anyway.
		return "", errors.New("not a positive integer")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return "", errors.New("must be positive integer")
	}
	return num, nil
}

func parseStrictJSONObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	val, err := decodeStrictValue(dec, 0)
	if err != nil {
		return nil, err
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, errors.New("top-level JSON value must be an object")
	}
	// Reject any trailing tokens after the top-level JSON object.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing data after JSON object")
	}
	return obj, nil
}

func decodeStrictValue(dec *json.Decoder, depth int) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("malformed JSON")
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	nextDepth := depth + 1
	if nextDepth > MaxJSONDepth {
		return nil, fmt.Errorf("JSON nesting depth exceeds maximum (%d)", MaxJSONDepth)
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, errors.New("malformed JSON object key")
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, errors.New("JSON object key must be a string")
			}
			if _, exists := obj[key]; exists {
				return nil, errors.New("duplicate JSON key")
			}
			val, err := decodeStrictValue(dec, nextDepth)
			if err != nil {
				return nil, err
			}
			obj[key] = val
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return nil, errors.New("malformed JSON object closing")
		}
		return obj, nil
	case '[':
		arr := make([]any, 0)
		for dec.More() {
			val, err := decodeStrictValue(dec, nextDepth)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return nil, errors.New("malformed JSON array closing")
		}
		return arr, nil
	default:
		return nil, errors.New("unexpected JSON delimiter")
	}
}
