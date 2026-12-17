package api

import (
	"maps"
	"slices"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

// deprecatedTools maps deprecated MCP names to their replacements.
var deprecatedTools = map[string]string{
	"search_models":      ToolSearchModelCatalog,
	"pull_model":         ToolDownloadModel,
	"stop_download":      ToolStopModelDownload,
	"delete_model":       ToolDeleteDownloadedModel,
	"load_model":         ToolServeModel,
	"unload_model":       ToolStopServingModel,
	"list_loaded_models": ToolListServedModels,
	"check_fit":          ToolCheckModelFit,
	"list_nodes":         ToolListServingNodes,
	"list_presets":       ToolListServingPresets,
	"get_backend":        ToolGetServingBackend,
	"list_backends":      ToolListServingBackends,
	"add_backend":        ToolAddServingBackend,
	"remove_backend":     ToolRemoveServingBackend,
}

func deprecationNotice(replacement string) string {
	return "Deprecated: call " + replacement + " instead; model-manager 3.0 removes this name."
}

// registerDeprecatedTools registers every deprecated name as a copy of its
// replacement, unless legacy already registered it with its own input.
func registerDeprecatedTools(s *mcpserver.MCPServer) {
	for _, name := range slices.Sorted(maps.Keys(deprecatedTools)) {
		if s.GetTool(name) != nil {
			continue
		}
		replacement := s.GetTool(deprecatedTools[name])
		tool := replacement.Tool
		tool.Name = name
		tool.Description = deprecationNotice(deprecatedTools[name])
		s.AddTool(tool, replacement.Handler)
	}
}
