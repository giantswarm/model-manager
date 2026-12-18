package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/providers"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/gitops"
)

func TestGitHubConnectProtocol(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	t.Setenv("OAUTH_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(key))
	sealer, err := oauthconfig.NewRequestStateSealerFromEnv()
	require.NoError(t, err)
	elicitor, err := urlelicitationmcpgo.New[*providers.UserInfo](sealer)
	require.NoError(t, err)
	server := mcpserver.NewMCPServer("model-manager", "test", mcpserver.WithToolCapabilities(false))
	operations := &operations{githubElicitor: elicitor}
	type input struct{}
	type output struct{ Accepted bool }
	const connectURL = "https://model-manager.example.test/connect/github?link=sealed"
	hasGrant := false
	calls := 0
	addTool(operations, server, mcp.NewTool(ToolWireModel), func(ctx context.Context, _ input) (*output, error) {
		calls++
		if !hasGrant {
			return nil, &gitops.ErrGitHubConnectRequired{URL: connectURL}
		}
		return &output{Accepted: gitops.GitHubConnectAccepted(ctx)}, nil
	})

	call := func(subject string, urlMode bool, requestState, action string) string {
		t.Helper()
		capabilities := map[string]any{}
		if urlMode {
			capabilities["elicitation"] = map[string]any{"url": map[string]any{}}
		}
		params := map[string]any{"name": ToolWireModel, "arguments": map[string]any{}, "_meta": map[string]any{
			mcp.MetaKeyProtocolVersion:    "2026-07-28",
			mcp.MetaKeyClientInfo:         map[string]string{"name": "test", "version": "0"},
			mcp.MetaKeyClientCapabilities: capabilities,
		}}
		if requestState != "" {
			params["requestState"] = requestState
			params["inputResponses"] = map[string]any{githubConnectInput: map[string]string{"action": action}}
		}
		request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
		require.NoError(t, err)
		ctx := handler.ContextWithUserInfo(t.Context(), &providers.UserInfo{ID: subject, Issuer: "https://dex.example.test", ClientID: "muster"})
		response, err := json.Marshal(server.HandleMessage(ctx, request))
		require.NoError(t, err)
		return string(response)
	}

	first := call("alice", true, "", "")
	var challenge struct {
		Result struct {
			ResultType   string
			RequestState string
		}
	}
	require.NoError(t, json.Unmarshal([]byte(first), &challenge))
	require.Equal(t, "input_required", challenge.Result.ResultType, first)
	require.Contains(t, first, connectURL)
	state := challenge.Result.RequestState
	require.NotEmpty(t, state)

	withoutURL := call("alice", false, "", "")
	require.Contains(t, withoutURL, `"isError":true`)
	require.NotContains(t, withoutURL, connectURL)

	require.Contains(t, call("bob", true, state, "accept"), `"error":`)
	require.Contains(t, call("alice", true, state, "decline"), `"isError":true`)
	require.Equal(t, 2, calls)

	hasGrant = true
	require.Contains(t, call("alice", true, state, "accept"), `"Accepted":true`)
	require.Contains(t, call("alice", true, "", ""), `"Accepted":false`)
}
