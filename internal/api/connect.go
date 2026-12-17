package api

import (
	"context"
	"errors"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/model-manager/internal/gitops"
)

const githubConnectInput = "github-connect"

// WithGitHubElicitor handles consent for model-manager's GitHub App.
func WithGitHubElicitor(elicitor *urlelicitationmcpgo.Elicitor[*providers.UserInfo]) Option {
	return func(o *operations) { o.githubElicitor = elicitor }
}

func (o *operations) githubConnectRetry(ctx context.Context, request mcp.CallToolRequest) (context.Context, *mcp.CallToolResult, error) {
	user, ok := handler.UserInfoFromContext(ctx)
	if o.githubElicitor == nil || request.Params.RequestState == "" || !ok {
		return ctx, nil, nil
	}
	answer, err := o.githubElicitor.Result(ctx, request, user)
	if err != nil {
		return ctx, nil, err
	}
	if answer == nil || answer.Key != githubConnectInput {
		return ctx, nil, nil
	}
	if answer.Action != mcp.ElicitationResponseActionAccept {
		return ctx, mcp.NewToolResultError("GitHub consent was declined or cancelled. Retry only if the caller asks."), nil
	}
	return gitops.WithGitHubConnectAccepted(ctx), nil, nil
}

func (o *operations) toolFailure(ctx context.Context, request mcp.CallToolRequest, err error) (*mcp.CallToolResult, error) {
	connect, required := errors.AsType[*gitops.ErrGitHubConnectRequired](err)
	user, ok := handler.UserInfoFromContext(ctx)
	if !required || o.githubElicitor == nil || !ok {
		return errResult(ctx, err), nil
	}
	return o.githubElicitor.Elicit(ctx, request, user, urlelicitation.URLParams{
		Key:     githubConnectInput,
		Message: "Connect GitHub to model-manager so it can open a pull request as you.",
		URL:     connect.URL,
	}, nil)
}
