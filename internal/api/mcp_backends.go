package api

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/model-manager/internal/backend"
)

// Backend registration tools: add_serving_backend / remove_serving_backend write a backend
// document (docs/backends.md) as the caller. Both take dryRun and mode; mode
// apply is the only accepted value until the commit path (a pull request
// through the broker grant) lands.
const (
	ToolAddServingBackend    = "add_serving_backend"
	ToolRemoveServingBackend = "remove_serving_backend"

	argGPUPoolTaint = "kserve.gpuPool.taint"

	// ModeApply writes live as the caller; ModeCommit opens a pull request.
	ModeApply  = "apply"
	ModeCommit = "commit"

	// registrationWait bounds how long add/remove wait for the watch to
	// deliver the write before answering with the current state.
	registrationWait = 5 * time.Second
)

func (o *operations) registerBackendTools(s *mcpserver.MCPServer) {
	addTool(o, s, mcp.NewTool(ToolAddServingBackend,
		describe(ToolAddServingBackend),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.addBackend)

	addTool(o, s, mcp.NewTool(ToolRemoveServingBackend,
		describe(ToolRemoveServingBackend),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
	), o.removeBackend)
}

// gpuPoolFrom builds the GPU pool from the taint, as key[=value][:effect]
// (kubectl taint's notation), and the node labels. Nil when both are empty.
func gpuPoolFrom(taint string, selector map[string]string) (*backend.GPUPool, error) {
	if taint == "" && len(selector) == 0 {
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
	if len(selector) > 0 {
		pool.NodeSelector = maps.Clone(selector)
	}
	return pool, nil
}
