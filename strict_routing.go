package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

type strictRoleConfig struct {
	AllowedModels []string `yaml:"allowed_models"`
}

type configStatusSnapshot struct {
	ConfigPath    string         `json:"config_path"`
	ConfigHash    string         `json:"config_hash"`
	LoadedAt      string         `json:"loaded_at,omitempty"`
	StrictRouting bool           `json:"strict_routing"`
	LastError     string         `json:"last_error,omitempty"`
	Roles         map[string]int `json:"roles,omitempty"`
}

var (
	strictRoutingFlag            bool
	modelsConfigPath             = "models.yaml"
	openRouterChatCompletionsURL = "https://openrouter.ai/api/v1/chat/completions"

	configHash      string
	configLoadedAt  time.Time
	configLastError string
)

func effectiveModelsConfigPath() string {
	if p := strings.TrimSpace(modelsConfigPath); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("FREERIDE_CONFIG_PATH")); p != "" {
		return p
	}
	return "models.yaml"
}

func isStrictRoutingEnabled(conf modelsConfig) bool {
	if strictRoutingFlag || conf.StrictRouting {
		return true
	}
	env := strings.ToLower(strings.TrimSpace(os.Getenv("FREERIDE_STRICT_ROUTING")))
	return env == "1" || env == "true" || env == "yes"
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func getConfigStatus() configStatusSnapshot {
	configMutex.RLock()
	defer configMutex.RUnlock()

	roles := make(map[string]int, len(globalModelsConfig.Roles))
	for name, rc := range globalModelsConfig.Roles {
		roles[name] = len(rc.AllowedModels)
	}
	loadedAt := ""
	if !configLoadedAt.IsZero() {
		loadedAt = configLoadedAt.UTC().Format(time.RFC3339)
	}
	return configStatusSnapshot{
		ConfigPath:    effectiveModelsConfigPath(),
		ConfigHash:    configHash,
		LoadedAt:      loadedAt,
		StrictRouting: isStrictRoutingEnabled(globalModelsConfig),
		LastError:     configLastError,
		Roles:         roles,
	}
}

func handleConfigStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(getConfigStatus())
}

// selectStrictCandidates resolves candidates strictly from conf.Roles[role].AllowedModels.
// It never adds discovered, free, local, or fallback models.
func selectStrictCandidates(role string, conf modelsConfig, cooldownFn func(string) bool, excludedFn func(string) bool) ([]string, int, string) {
	role = strings.TrimSpace(role)
	if role == "" {
		return nil, http.StatusBadRequest, "strict routing requires a role header (X-Slipway-Role or X-GasTown-Role)"
	}
	roleCfg, ok := conf.Roles[role]
	if !ok {
		return nil, http.StatusUnprocessableEntity, fmt.Sprintf("strict routing: unknown role %q", role)
	}
	if len(roleCfg.AllowedModels) == 0 {
		return nil, http.StatusServiceUnavailable, fmt.Sprintf("strict routing: role %q has no allowed_models configured", role)
	}

	var candidates []string
	seen := make(map[string]bool, len(roleCfg.AllowedModels))
	for _, raw := range roleCfg.AllowedModels {
		m := strings.TrimSpace(raw)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		if excludedFn != nil && excludedFn(m) {
			continue
		}
		if cooldownFn != nil && cooldownFn(m) {
			continue
		}
		candidates = append(candidates, m)
	}
	if len(candidates) == 0 {
		return nil, http.StatusServiceUnavailable, fmt.Sprintf("strict routing: no eligible model remains for role %q (all configured models are excluded or in cooldown)", role)
	}
	return candidates, http.StatusOK, ""
}

func writeStrictRoutingError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"type":    "strict_routing_no_eligible_model",
			"message": message,
		},
	})
}

// extractUpstreamModel inspects an OpenAI-compatible JSON response body for its
// reported "model" identifier, falling back to fallbackModel when absent.
func extractUpstreamModel(body []byte, fallbackModel string) string {
	var parsed struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil && strings.TrimSpace(parsed.Model) != "" {
		return strings.TrimSpace(parsed.Model)
	}
	return fallbackModel
}
