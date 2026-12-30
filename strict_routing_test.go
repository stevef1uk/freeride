package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resetStrictTestState(t *testing.T) {
	t.Helper()
	origStrict := strictRoutingFlag
	origPath := modelsConfigPath
	origURL := openRouterChatCompletionsURL
	origKey := os.Getenv("OPENROUTER_API_KEY")

	configMutex.Lock()
	origConf := globalModelsConfig
	origHash := configHash
	origLoaded := configLoadedAt
	origErr := configLastError
	configMutex.Unlock()

	t.Cleanup(func() {
		strictRoutingFlag = origStrict
		modelsConfigPath = origPath
		openRouterChatCompletionsURL = origURL
		if origKey == "" {
			_ = os.Unsetenv("OPENROUTER_API_KEY")
		} else {
			_ = os.Setenv("OPENROUTER_API_KEY", origKey)
		}
		configMutex.Lock()
		globalModelsConfig = origConf
		configHash = origHash
		configLoadedAt = origLoaded
		configLastError = origErr
		configMutex.Unlock()
	})
}

func TestStrictRoutingOnlyUsesAllowedModels(t *testing.T) {
	resetStrictTestState(t)

	conf := modelsConfig{
		StrictRouting: true,
		ReliableFree:  []string{"free/unapproved-model:free"},
		CuratedPaid:   []string{"paid/unapproved-fallback"},
		Roles: map[string]strictRoleConfig{
			"implementer": {AllowedModels: []string{"anthropic/claude-sonnet-4", "openai/gpt-4.1"}},
			"empty":       {AllowedModels: []string{}},
		},
	}

	// Valid role returns exact allowed list
	got, code, msg := selectStrictCandidates("implementer", conf, nil, nil)
	if code != http.StatusOK || msg != "" {
		t.Fatalf("expected OK, got code=%d msg=%q", code, msg)
	}
	if len(got) != 2 || got[0] != "anthropic/claude-sonnet-4" || got[1] != "openai/gpt-4.1" {
		t.Fatalf("unexpected strict candidates: %v", got)
	}

	// Missing role rejected
	_, code, _ = selectStrictCandidates("", conf, nil, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing role, got %d", code)
	}

	// Unknown role rejected
	_, code, _ = selectStrictCandidates("unknown", conf, nil, nil)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for unknown role, got %d", code)
	}

	// Empty allowed_models rejected with 503 (never falls back to ReliableFree or CuratedPaid)
	got, code, _ = selectStrictCandidates("empty", conf, nil, nil)
	if code != http.StatusServiceUnavailable || len(got) != 0 {
		t.Fatalf("expected 503 with empty candidates, got code=%d candidates=%v", code, got)
	}

	// All allowed models in cooldown -> 503, no fallback
	allCooled := func(string) bool { return true }
	got, code, _ = selectStrictCandidates("implementer", conf, allCooled, nil)
	if code != http.StatusServiceUnavailable || len(got) != 0 {
		t.Fatalf("expected 503 when all allowed models in cooldown, got code=%d candidates=%v", code, got)
	}
}

func TestStrictRoutingPreservesUpstreamModelAndToolCalls(t *testing.T) {
	resetStrictTestState(t)

	var seenUpstreamModel string
	var seenToolCount int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode upstream request: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		seenUpstreamModel, _ = req["model"].(string)
		if tools, ok := req["tools"].([]interface{}); ok {
			seenToolCount = len(tools)
		}

		// Upstream returns a pinned actual model snapshot ID different from requested model
		resp := map[string]interface{}{
			"id":     "chatcmpl-test-1",
			"object": "chat.completion",
			"model":  "vendor/actual-model-2026-12",
			"choices": []map[string]interface{}{
				{
					"index": 0,
					"message": map[string]interface{}{
						"role":    "assistant",
						"content": nil,
						"tool_calls": []map[string]interface{}{
							{
								"id":   "call_123",
								"type": "function",
								"function": map[string]interface{}{
									"name":      "read_file",
									"arguments": `{"path":"README.md"}`,
								},
							},
						},
					},
					"finish_reason": "tool_calls",
				},
			},
			"usage": map[string]interface{}{
				"prompt_tokens":     42,
				"completion_tokens": 17,
				"total_tokens":      59,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer upstream.Close()

	openRouterChatCompletionsURL = upstream.URL
	_ = os.Setenv("OPENROUTER_API_KEY", "test-key")
	strictRoutingFlag = true

	configMutex.Lock()
	globalModelsConfig = modelsConfig{
		StrictRouting: true,
		Roles: map[string]strictRoleConfig{
			"implementer": {AllowedModels: []string{"vendor/configured-route"}},
		},
	}
	configMutex.Unlock()

	payload := map[string]interface{}{
		"model": "requested-logical-alias",
		"messages": []map[string]interface{}{
			{"role": "user", "content": "Read README.md"},
		},
		"tools": []map[string]interface{}{
			{
				"type": "function",
				"function": map[string]interface{}{
					"name":        "read_file",
					"description": "Read a file from the workspace",
					"parameters": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"path": map[string]interface{}{"type": "string"},
						},
						"required": []string{"path"},
					},
				},
			},
		},
		"tool_choice": "auto",
	}
	bodyBytes, _ := json.Marshal(payload)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slipway-Role", "implementer")
	rec := httptest.NewRecorder()

	handleChatCompletions(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if seenUpstreamModel != "vendor/configured-route" {
		t.Fatalf("expected upstream model vendor/configured-route, got %q", seenUpstreamModel)
	}
	if seenToolCount != 1 {
		t.Fatalf("expected 1 tool forwarded to upstream, got %d", seenToolCount)
	}

	if gotHeader := rec.Header().Get("X-Freeride-Model"); gotHeader != "vendor/actual-model-2026-12" {
		t.Fatalf("expected X-Freeride-Model=vendor/actual-model-2026-12, got %q", gotHeader)
	}
	if gotReqHeader := rec.Header().Get("X-Freeride-Requested-Model"); gotReqHeader != "requested-logical-alias" {
		t.Fatalf("expected X-Freeride-Requested-Model=requested-logical-alias, got %q", gotReqHeader)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if parsed["model"] != "vendor/actual-model-2026-12" {
		t.Fatalf("expected preserved upstream model in JSON body, got %v", parsed["model"])
	}

	choices, _ := parsed["choices"].([]interface{})
	if len(choices) != 1 {
		t.Fatalf("expected 1 choice, got %d", len(choices))
	}
	msg, _ := choices[0].(map[string]interface{})["message"].(map[string]interface{})
	toolCalls, _ := msg["tool_calls"].([]interface{})
	if len(toolCalls) != 1 {
		t.Fatalf("expected 1 tool_call preserved in response, got %d", len(toolCalls))
	}
}

func TestConfigStatusAndInvalidReloadPreservesLastGood(t *testing.T) {
	resetStrictTestState(t)

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "models.yaml")
	validYAML := `version: 1
strict_routing: true
roles:
  architect:
    allowed_models:
      - vendor/model-a
`
	if err := os.WriteFile(cfgPath, []byte(validYAML), 0644); err != nil {
		t.Fatalf("write valid models.yaml: %v", err)
	}
	modelsConfigPath = cfgPath
	loadModelsConfig()

	rec := httptest.NewRecorder()
	handleConfigStatus(rec, httptest.NewRequest(http.MethodGet, "/api/config/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/config/status, got %d", rec.Code)
	}
	var st configStatusSnapshot
	if err := json.NewDecoder(rec.Body).Decode(&st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.StrictRouting {
		t.Fatal("expected strict_routing=true")
	}
	if len(st.ConfigHash) != 64 {
		t.Fatalf("expected 64-char sha256 config_hash, got %q", st.ConfigHash)
	}
	if st.LastError != "" {
		t.Fatalf("expected empty last_error, got %q", st.LastError)
	}
	goodHash := st.ConfigHash

	// Now corrupt the YAML and reload: last known-good config + hash must stay, last_error must be populated.
	if err := os.WriteFile(cfgPath, []byte("strict_routing: [unclosed"), 0644); err != nil {
		t.Fatalf("write invalid models.yaml: %v", err)
	}
	loadModelsConfig()

	st2 := getConfigStatus()
	if st2.ConfigHash != goodHash {
		t.Fatalf("expected good hash %q preserved on parse error, got %q", goodHash, st2.ConfigHash)
	}
	if !strings.Contains(st2.LastError, "parse") {
		t.Fatalf("expected parse error recorded in last_error, got %q", st2.LastError)
	}
}
