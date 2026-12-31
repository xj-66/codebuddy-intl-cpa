package main

// Global exclusions are exact bare upstream IDs, not wildcard patterns. They
// deliberately do not change catalog discovery: an excluded entry stays visible
// in the manager so it can be selected again, but cannot be emitted or invoked.
import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const maxExcludedModels = 1024

var excludedModelIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/+@-]*$`)

func exclusionPrefixes(state wbStateFile) []string {
	out := []string{"cn/", "cb/"}
	for _, realm := range []string{realmCN, realmGlobal} {
		s := defaultSettings(realm)
		if saved, ok := state.Realm[realm]; ok {
			s = saved
		}
		if p := mmPrefixFromSettings(realm, s); p != "" {
			out = append(out, strings.ToLower(p))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

func exclusionBareID(id string, state wbStateFile) string {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, p := range exclusionPrefixes(state) {
		if strings.HasPrefix(id, p) {
			return strings.TrimSpace(strings.TrimPrefix(id, p))
		}
	}
	return id
}

func normalizeExcludedModels(ids []string, state wbStateFile) ([]string, error) {
	if len(ids) > maxExcludedModels {
		return nil, fmt.Errorf("excluded_models must contain at most %d entries", maxExcludedModels)
	}
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, raw := range ids {
		id := strings.ToLower(strings.TrimSpace(raw))
		if len(id) == 0 || len(id) > 256 || strings.HasSuffix(id, "/") || !excludedModelIDPattern.MatchString(id) {
			return nil, fmt.Errorf("excluded_models contains an invalid model ID (use exact IDs, no wildcards or whitespace)")
		}
		// Catalog IDs are opaque: a namespace may happen to equal a routing
		// prefix today, and changing that prefix must not reinterpret storage.
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

// Follow both prefix and alias edges, including prefixed aliases and aliases
// whose targets are prefixed. Cycles terminate, and the bound fails closed.
func checkModelExclusionState(state wbStateFile, model string, attrs map[string]string) error {
	off := map[string]bool{}
	for _, id := range state.ExcludedModels {
		off[strings.ToLower(strings.TrimSpace(id))] = true
	}
	aliases := parseModelAliasAttribute(attrs)
	modelAliasCache.RLock()
	globalAliases := make(map[string]string, len(modelAliasCache.byAlias))
	for k, v := range modelAliasCache.byAlias {
		globalAliases[k] = v
	}
	modelAliasCache.RUnlock()
	queue := []string{model}
	seen := map[string]bool{}
	for len(queue) > 0 {
		id := strings.ToLower(strings.TrimSpace(queue[0]))
		queue = queue[1:]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		bare := exclusionBareID(id, state)
		if off[id] || off[bare] {
			return &upstreamStatusError{status: http.StatusForbidden, body: fmt.Sprintf("model %q is blocked by global WorkBuddy model exclusions", bare)}
		}
		if len(seen) > 64 {
			return &upstreamStatusError{status: http.StatusForbidden, body: "model alias chain exceeds exclusion safety limit"}
		}
		if bare != id {
			queue = append(queue, bare)
		}
		if target := aliases[id]; target != "" {
			queue = append(queue, target)
		} else if target := globalAliases[id]; target != "" {
			queue = append(queue, target)
		}
	}
	return nil
}

func checkModelExclusion(model string, attrs map[string]string) error {
	state, err := loadState()
	if err != nil {
		return &upstreamStatusError{status: http.StatusServiceUnavailable, body: "cannot read global WorkBuddy model exclusions; request blocked until settings are repaired"}
	}
	return checkModelExclusionState(state, model, attrs)
}

func checkCanonicalModelExclusion(model string) error {
	state, err := loadState()
	if err != nil {
		return &upstreamStatusError{status: http.StatusServiceUnavailable, body: "cannot read global WorkBuddy model exclusions; request blocked until settings are repaired"}
	}
	id := strings.ToLower(strings.TrimSpace(model))
	for _, excluded := range state.ExcludedModels {
		if id == strings.ToLower(strings.TrimSpace(excluded)) {
			return &upstreamStatusError{status: http.StatusForbidden, body: fmt.Sprintf("model %q is blocked by global WorkBuddy model exclusions", id)}
		}
	}
	return nil
}

// Hide from registration without hiding from the model manager catalog.
func mmEmissionExclusions(models []pluginapi.ModelInfo) []pluginapi.ModelInfo {
	if _, err := loadState(); err != nil {
		return nil
	}
	return filterModelExclusions(models, pluginapi.HostConfigSummary{})
}

func filterModelExclusions(models []pluginapi.ModelInfo, host pluginapi.HostConfigSummary) []pluginapi.ModelInfo {
	out := make([]pluginapi.ModelInfo, 0, len(models))
	for _, model := range models {
		if checkModelExclusion(model.ID, nil) == nil && len(filterExcludedModels([]pluginapi.ModelInfo{model}, host)) == 1 {
			out = append(out, model)
		}
	}
	return out
}

// Last-mile guard checks the actual outgoing model after all rewrites, including
// missing/retry fallbacks and free-to-paid switching. Catalog GETs are untouched.
func checkExcludedChatBody(req *http.Request, body []byte) error {
	if req.URL == nil || req.Method != http.MethodPost || !strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "/chat/completions") {
		return nil
	}
	var payload struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.Model == "" {
		return nil // preserve existing validation for malformed request bodies
	}
	return checkCanonicalModelExclusion(payload.Model)
}

func handleModelExclusionsGet() map[string]any {
	state, err := loadState()
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	excluded := append([]string{}, state.ExcludedModels...)
	return map[string]any{"excluded_models": excluded, "version": 1, "realms": map[string]any{"global": map[string]any{"disabled": excluded}, "cn": map[string]any{"disabled": []string{}}}}
}

func handleModelExclusionsPost(req pluginapi.ManagementRequest) map[string]any {
	var body struct {
		ExcludedModels *[]string `json:"excluded_models"`
	}
	if len(req.Body) > 512*1024 {
		return map[string]any{"error": "exclusions request is too large"}
	}
	if err := json.Unmarshal(req.Body, &body); err != nil || body.ExcludedModels == nil {
		return map[string]any{"error": "excluded_models is required and must be an array (use [] to clear)"}
	}
	var normalized []string
	err := mutateState(func(st *wbStateFile) error {
		var err error
		normalized, err = normalizeExcludedModels(*body.ExcludedModels, *st)
		if err == nil {
			st.ExcludedModels = append([]string(nil), normalized...)
		}
		return err
	})
	if err != nil {
		return map[string]any{"error": "cannot save model exclusions: " + err.Error()}
	}
	return map[string]any{"excluded_models": normalized, "reload": mmTriggerHostReload(req.Headers)}
}
