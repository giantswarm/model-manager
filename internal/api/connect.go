package api

import (
	"context"
	"errors"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/model-manager/internal/gitops"
)

const githubConnectInput = "github-connect"

// WithURLElicitor asks the caller to open model-manager's pages: the GitHub
// App's consent and credential-api's model key form.
func WithURLElicitor(elicitor *urlelicitationmcpgo.Elicitor[*providers.UserInfo]) Option {
	return func(o *operations) { o.elicitor = elicitor }
}

func (o *operations) withGitHubConnect(tool mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	connect := urlelicitationmcpgo.URLElicitationRequiredMiddleware(o.elicitor, githubConnectInput, handler.UserInfoFromContext,
		func(err error) (string, string, bool) {
			required, ok := errors.AsType[*gitops.ErrGitHubConnectRequired](err)
			if !ok {
				return "", "", false
			}
			return "Connect GitHub to model-manager so it can open a pull request as you.", required.URL, true
		})
	return connect(func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if answer, ok := urlelicitationmcpgo.ElicitationResultFromContext(ctx); ok && answer.Key == githubConnectInput {
			ctx = gitops.WithGitHubConnectAccepted(ctx)
		}
		return tool(ctx, request)
	})
}

func (o *operations) toolFailure(ctx context.Context, err error) (*mcp.CallToolResult, error) {
	user, ok := handler.UserInfoFromContext(ctx)
	if _, required := errors.AsType[*gitops.ErrGitHubConnectRequired](err); required && o.elicitor != nil && ok && user != nil {
		return nil, err
	}
	return errResult(ctx, err), nil
}
