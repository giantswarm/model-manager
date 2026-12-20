package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/model-manager/internal/modelconfig"
)

// modelKeyInputPrefix prefixes the input request key of credential-api's
// model key form; the operation ID follows.
const modelKeyInputPrefix = "model_key_" // #nosec G101 -- an input request key prefix, not a credential

const modelKeyInputMessage = "Enter the model key on credential-api, then repeat the same model request."

// keyInputOutcome words each answer to the key form that ends the call
// without writing.
var keyInputOutcome = map[mcp.ElicitationResponseAction]string{
	mcp.ElicitationResponseActionDecline: "declined",
	mcp.ElicitationResponseActionCancel:  "cancelled",
}

// keyInputRefusal answers a 2026-07-28 retry that declined or cancelled the
// key form: the tool does not run. It returns nil for any other call.
func (o *operations) keyInputRefusal(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	user, ok := handler.UserInfoFromContext(ctx)
	if o.elicitor == nil || !ok || user == nil {
		return nil, nil
	}
	answer, err := o.elicitor.Result(ctx, request, user)
	if err != nil {
		return nil, err
	}
	if answer == nil || !strings.HasPrefix(answer.Key, modelKeyInputPrefix) || answer.Action == mcp.ElicitationResponseActionAccept {
		return nil, nil
	}
	return mcp.NewToolResultError(fmt.Sprintf("Key input was %s; nothing was written (a key already saved on credential-api's page stays saved). Do not retry unless the person asks to.", keyInputOutcome[answer.Action])), nil
}

// askForKey answers a write whose key waits on credential-api's form, in the
// shape of the caller's protocol revision: the elicitor answers an input
// request with a sealed requestState from 2026-07-28 and -32042 before. The
// caller repeats the call once the key is saved and the write lands. Without
// an elicitor only a 2025-11-25 caller is asked, with -32042: 2026-07-28
// reserves that code. A caller that is not asked gets out, whose keyInput
// names the page.
func (o *operations) askForKey(ctx context.Context, request mcp.CallToolRequest, page *modelconfig.ModelKeyInput, out any) (*mcp.CallToolResult, error) {
	if !urlelicitationmcpgo.SupportsURL(ctx) {
		return mcp.NewToolResultStructuredOnly(out), nil
	}
	user, ok := handler.UserInfoFromContext(ctx)
	if o.elicitor == nil || !ok || user == nil {
		if mcpserver.IsModernRequest(ctx) {
			return mcp.NewToolResultStructuredOnly(out), nil
		}
		return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{{
			Mode: mcp.ElicitationModeURL, ElicitationID: page.OperationID, URL: page.URL, Message: modelKeyInputMessage,
		}}}
	}
	// An accepted form whose key is still pending is asked again: accept
	// means the person agreed to open the page, not that they saved.
	answered, err := o.elicitor.Elicit(ctx, request, user, urlelicitation.URLParams{Key: modelKeyInputPrefix + page.OperationID, Message: modelKeyInputMessage, URL: page.URL}, nil)
	if err != nil {
		if _, required := errors.AsType[mcp.URLElicitationRequiredError](err); required {
			return nil, err
		}
		// Any other error is the server's (a page URL the library refuses, a
		// state it cannot seal), and its text can carry the page's URL.
		slog.ErrorContext(ctx, "model key URL elicitation failed", "error", err)
		return mcp.NewToolResultError("internal: model-manager could not ask for the model key; try again"), nil
	}
	return answered, nil
}
