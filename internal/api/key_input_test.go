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

	"github.com/giantswarm/model-manager/internal/modelconfig"
)

const keyFormURL = "https://credential-api.example.test/operations/op-1"

// keyFormServer serves create_model, which waits on the key form until saved
// is set, behind an elicitor.
type keyFormServer struct {
	t       *testing.T
	server  *mcpserver.MCPServer
	saved   bool
	ran     int
	written int
}

func newKeyFormServer(t *testing.T) *keyFormServer {
	t.Helper()
	key := make([]byte, 32)
	rand.Read(key)
	t.Setenv("OAUTH_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(key))
	sealer, err := oauthconfig.NewRequestStateSealerFromEnv()
	require.NoError(t, err)
	elicitor, err := urlelicitationmcpgo.New[*providers.UserInfo](sealer)
	require.NoError(t, err)
	k := &keyFormServer{t: t, server: mcpserver.NewMCPServer("model-manager", "test", mcpserver.WithToolCapabilities(false))}
	type input struct{}
	addTool(&operations{elicitor: elicitor}, k.server, mcp.NewTool(ToolCreateModel), func(context.Context, input) (*modelconfig.ModelCreationResult, error) {
		k.ran++
		if !k.saved {
			return &modelconfig.ModelCreationResult{KeyInput: &modelconfig.ModelKeyInput{OperationID: "op-1", URL: keyFormURL}}, nil
		}
		k.written++
		return &modelconfig.ModelCreationResult{Mode: ModeApply}, nil
	})
	return k
}

// call sends create_model as alice at protocol version, declaring URL mode
// elicitation when urlMode, and answers action to the key form under
// requestState when it is set.
func (k *keyFormServer) call(version string, urlMode bool, requestState string, action mcp.ElicitationResponseAction) string {
	k.t.Helper()
	capabilities := mcp.ClientCapabilities{}
	if urlMode {
		capabilities.Elicitation = &mcp.ElicitationCapability{URL: &struct{}{}}
	}
	params := map[string]any{"name": ToolCreateModel, "arguments": map[string]any{}}
	ctx := handler.ContextWithUserInfo(k.t.Context(), &providers.UserInfo{ID: "alice", Issuer: "https://dex.example.test", ClientID: "muster"})
	if version == mcp.LATEST_PROTOCOL_VERSION {
		params["_meta"] = map[string]any{
			mcp.MetaKeyProtocolVersion:    version,
			mcp.MetaKeyClientInfo:         map[string]string{"name": "test", "version": "0"},
			mcp.MetaKeyClientCapabilities: capabilities,
		}
	} else {
		ctx = k.server.WithContext(ctx, &legacySession{capabilities: capabilities})
	}
	if requestState != "" {
		params["requestState"] = requestState
		params["inputResponses"] = map[string]any{modelKeyInput: map[string]string{"action": string(action)}}
	}
	request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	require.NoError(k.t, err)
	response, err := json.Marshal(k.server.HandleMessage(ctx, request))
	require.NoError(k.t, err)
	return string(response)
}

func TestKeyFormAsksAModernCallerWithAnInputRequest(t *testing.T) {
	k := newKeyFormServer(t)

	first := k.call(mcp.LATEST_PROTOCOL_VERSION, true, "", "")
	var challenge struct {
		Result struct {
			ResultType   string
			RequestState string
		}
	}
	require.NoError(t, json.Unmarshal([]byte(first), &challenge))
	require.Equal(t, "input_required", challenge.Result.ResultType, first)
	require.Contains(t, first, keyFormURL)
	state := challenge.Result.RequestState
	require.NotEmpty(t, state)

	ran := k.ran
	declined := k.call(mcp.LATEST_PROTOCOL_VERSION, true, state, mcp.ElicitationResponseActionDecline)
	require.Contains(t, declined, `"isError":true`)
	require.Equal(t, ran, k.ran, "a declined form runs nothing")

	pending := k.call(mcp.LATEST_PROTOCOL_VERSION, true, state, mcp.ElicitationResponseActionAccept)
	require.Contains(t, pending, "input_required", "an accepted form whose key is not saved is asked again")
	require.Zero(t, k.written)

	k.saved = true
	done := k.call(mcp.LATEST_PROTOCOL_VERSION, true, state, mcp.ElicitationResponseActionAccept)
	require.NotContains(t, done, "input_required")
	require.NotContains(t, done, `"isError":true`)
	require.Equal(t, 1, k.written)
}

func TestKeyFormAsksALegacyCallerWithURLElicitationRequired(t *testing.T) {
	answer := newKeyFormServer(t).call("2025-11-25", true, "", "")
	require.Contains(t, answer, `"code":-32042`)
	require.Contains(t, answer, keyFormURL)
}

func TestKeyFormLeavesTheURLOutForACallerWithoutURLMode(t *testing.T) {
	for _, version := range []string{mcp.LATEST_PROTOCOL_VERSION, "2025-11-25"} {
		t.Run(version, func(t *testing.T) {
			answer := newKeyFormServer(t).call(version, false, "", "")
			require.Contains(t, answer, `"isError":true`)
			require.NotContains(t, answer, keyFormURL)
		})
	}
}

func TestOnlyWritesThatCanWaitOnTheKeyFormAskForIt(t *testing.T) {
	require.True(t, asksForKey[modelconfig.ModelCreationResult]())
	require.True(t, asksForKey[modelconfig.ModelKeyReplacementResult]())
	require.False(t, asksForKey[modelconfig.ModelWriteResult]())
	require.False(t, asksForKey[modelconfig.DefaultModelResult]())
}

// legacySession is a 2025-11-25 client session that declared capabilities.
type legacySession struct {
	capabilities mcp.ClientCapabilities
}

func (s *legacySession) Initialize()       {}
func (s *legacySession) Initialized() bool { return true }
func (s *legacySession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return make(chan mcp.JSONRPCNotification, 1)
}
func (s *legacySession) SessionID() string                              { return "legacy" }
func (s *legacySession) GetClientInfo() mcp.Implementation              { return mcp.Implementation{Name: "test"} }
func (s *legacySession) SetClientInfo(mcp.Implementation)               {}
func (s *legacySession) GetClientCapabilities() mcp.ClientCapabilities  { return s.capabilities }
func (s *legacySession) SetClientCapabilities(c mcp.ClientCapabilities) { s.capabilities = c }
