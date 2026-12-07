package api

import (
	"fmt"
	"strings"
	"time"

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
		describe(ToolAddBackend),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.addBackend)

	addTool(s, mcp.NewTool(ToolRemoveBackend,
		mcp.WithInputSchema[RemoveBackendInput](),
		mcp.WithOutputSchema[RemoveBackendOutput](),
		describe(ToolRemoveBackend),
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
