package api

import (
	"context"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/requeststate"
	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	"github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/model-manager/internal/gitops"
)

type githubElicitationKey struct{}
type githubOffer func(*gitops.ErrGrantRequired) (*mcp.CallToolResult, error)
type githubElicitor struct {
	*mcpgo.Elicitor[*providers.UserInfo]
}

// WithGitHubElicitation allows commit tools to request the caller's GitHub grant.
func WithGitHubElicitation(sealer *requeststate.Sealer) (Option, error) {
	elicitor, err := mcpgo.New[*providers.UserInfo](sealer)
	if err != nil {
		return nil, err
	}
	return func(o *operations) { o.githubElicitation = &githubElicitor{elicitor} }, nil
}

func (e *githubElicitor) middleware(next mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		user, ok := handler.UserInfoFromContext(ctx)
		if !ok || user == nil {
			return next(ctx, req)
		}
		response, err := e.Result(ctx, req, user)
		if err != nil {
			return nil, err
		}
		if response != nil && response.Action != mcp.ElicitationResponseActionAccept {
			return mcp.NewToolResultError("GitHub connection declined or cancelled"), nil
		}
		offer := githubOffer(func(grant *gitops.ErrGrantRequired) (*mcp.CallToolResult, error) {
			return e.Elicit(ctx, req, user, urlelicitation.URLParams{
				Key: "github", Message: grant.Reason, URL: grant.ConnectURL,
			}, nil)
		})
		return next(context.WithValue(ctx, githubElicitationKey{}, offer), req)
	}
}
