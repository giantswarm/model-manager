package api

import (
	"fmt"
	"strings"
	"time"

	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/model-manager/internal/backend"
)

// Backend registration tools: add_backend / remove_backend write a backend
// document (docs/backends.md) as the caller. Both take dryRun and mode; mode
// apply is the only accepted value until the commit path (a pull request
// through the broker grant) lands.
const (
	ToolAddBackend    = "add_backend"
	ToolRemoveBackend = "remove_backend"

	argGPUPoolTaint    = "gpuPoolTaint"
	argGPUPoolSelector = "gpuPoolNodeSelector"

	// ModeApply writes live as the caller; ModeCommit opens a pull request.
	ModeApply  = "apply"
	ModeCommit = "commit"

	// registrationWait bounds how long add/remove wait for the watch to
	// deliver the write before answering with the current state.
	registrationWait = 5 * time.Second
)

func (o *operations) registerBackendTools(s *mcpserver.MCPServer) {
	addTool(s, mcp.NewTool(ToolAddBackend,
		mcp.WithInputSchema[AddBackendInput](),
		mcp.WithOutputSchema[AddBackendOutput](),
		tooldescmcpgo.Describe("Register a serving backend at runtime by writing its backend document, a ConfigMap in model-manager's namespace, as you.",
			"One backend per name (default: the kind); kserve takes one per serving cluster, named kserve-<cluster> beside the installation's own kserve. "+
				"An existing document of the name is replaced; a name the chart configures is refused. "+
				"Host backends (ollama, lmstudio, lemonade) take endpoint; kserve takes the target cluster (local, else apiServer and caBundle, never credentials) and servingNamespace. "+
				"mode commit is not available yet."),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.addBackend)

	addTool(s, mcp.NewTool(ToolRemoveBackend,
		mcp.WithInputSchema[RemoveBackendInput](),
		mcp.WithOutputSchema[RemoveBackendOutput](),
		tooldescmcpgo.Describe("Remove a backend registered at runtime: unwire model-manager's ModelConfigs for it, then delete its backend document.",
			"Refused with conflict, nothing removed, while a ModelConfig of the backend no model-manager deletes (no instance label, or applied by Flux) would be left pointing at nothing; the refusal names each and where it is removed. "+
				"Its served models keep running: unload them first. A backend the chart configures cannot be removed here. dryRun reports what would go and blockedBy."),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.removeBackend)
}

// gpuPoolFrom parses the GPU pool arguments: the taint as key[=value][:effect]
// (kubectl taint's notation), the selector as key=value[,key=value]. Nil when
// both are empty.
func gpuPoolFrom(taint, selector string) (*backend.GPUPool, error) {
	if taint == "" && selector == "" {
		return nil, nil
	}
	pool := &backend.GPUPool{}
	if taint != "" {
		kv, effect, _ := strings.Cut(taint, ":")
		key, value, _ := strings.Cut(kv, "=")
		if key == "" {
			return nil, fmt.Errorf("%s: must be key[=value][:effect], got %q", argGPUPoolTaint, taint)
		}
		pool.Taint = &backend.Taint{Key: key, Value: value, Effect: effect}
	}
	if selector != "" {
		pool.NodeSelector = map[string]string{}
		for _, pair := range strings.Split(selector, ",") {
			key, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if !ok || key == "" {
				return nil, fmt.Errorf("%s: must be key=value[,key=value], got %q", argGPUPoolSelector, selector)
			}
			pool.NodeSelector[key] = value
		}
	}
	return pool, nil
}
