package openai

import (
	"slices"
	"strings"

	codexmodels "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	responsesclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/responses"
)

func (h *OpenAIAPIHandler) codexClientModelsResponse(clientVersion ...string) map[string]any {
	version := ""
	if len(clientVersion) > 0 {
		version = clientVersion[0]
	}
	optimizeMultiAgentV2 := false
	canonicalPicker := false
	var applyPatchCapabilityForModel codexmodels.ApplyPatchCapabilityForModelFunc
	if h != nil {
		if cfg := h.CurrentConfig(); cfg != nil {
			optimizeMultiAgentV2 = cfg.Client.Codex.OptimizeMultiAgentV2
			canonicalPicker = cfg.Client.Codex.CanonicalPicker
			if cfg.Client.Codex.EnableApplyPatch {
				applyPatchCapabilityForModel = h.SupportsApplyPatchModel
			}
		}
	}
	var toolSearchCapabilityForModel codexmodels.ToolSearchCapabilityForModelFunc
	if h != nil && responsesclaude.ClientToolSearchEnabled() {
		toolSearchCapabilityForModel = h.SupportsNativeToolSearchModel
	}
	modelRegistry := registry.GetGlobalRegistry()
	response := codexmodels.BuildResponseForClientWithToolCapabilities(h.Models(), modelRegistry.GetModelProviders, modelRegistry.GetResponsesWebSearchCapability, applyPatchCapabilityForModel, toolSearchCapabilityForModel, optimizeMultiAgentV2, version)
	if canonicalPicker {
		models, _ := response["models"].([]map[string]any)
		hideNonCanonicalCodexModels(models, modelRegistry)
	}
	return response
}

// Keep the metadata for explicitly selected IDs; only the picker visibility changes.
func hideNonCanonicalCodexModels(models []map[string]any, modelRegistry *registry.ModelRegistry) {
	preferred := make(map[string]string, len(models))
	targets := make(map[string]string, len(models))
	for _, model := range models {
		slug, _ := model["slug"].(string)
		if strings.Contains(slug, "/") || !slices.Contains(modelRegistry.GetModelProviders(slug), "codex") {
			model["visibility"] = "hide"
		}
		if model["visibility"] != "list" {
			continue
		}
		target := slug
		if info := registry.LookupModelInfo(slug, "codex"); info != nil && info.MetadataModelID != "" {
			target = info.MetadataModelID
		}
		targets[slug] = target
		current := preferred[target]
		if current == "" || slug == target || (current != target && slug < current) {
			preferred[target] = slug
		}
	}
	for _, model := range models {
		slug, _ := model["slug"].(string)
		if target, ok := targets[slug]; ok && preferred[target] != slug {
			model["visibility"] = "hide"
		}
	}
}

// CodexClientModelsResponse builds a Codex client model response.
func CodexClientModelsResponse(models []map[string]any) map[string]any {
	return codexmodels.BuildResponse(models, nil, false)
}

// CodexClientModelsResponseWithMultiAgentV2 builds a Codex client model response
// and advertises multi-agent v2 for synthesized models when enabled.
func CodexClientModelsResponseWithMultiAgentV2(models []map[string]any, enabled bool) map[string]any {
	return codexmodels.BuildResponse(models, nil, enabled)
}

// CodexClientModelsResponseForClient builds a Codex client model response
// tailored for a specific client version.
func CodexClientModelsResponseForClient(models []map[string]any, clientVersion string, enabled bool) map[string]any {
	return codexmodels.BuildResponseForClient(models, nil, enabled, clientVersion)
}
