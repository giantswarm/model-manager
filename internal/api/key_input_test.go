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

type keyFormHarness struct {
	t       *testing.T
	server  *mcpserver.MCPServer
	saved   bool
	written int
}

func newKeyFormHarness(t *testing.T, withElicitor bool) *keyFormHarness {
	t.Helper()
	h := &keyFormHarness{t: t, server: mcpserver.NewMCPServer("model-manager", "test", mcpserver.WithToolCapabilities(false))}
	ops := &operations{}
	if withElicitor {
		key := make([]byte, 32)
		rand.Read(key)
		t.Setenv("OAUTH_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(key))
		sealer, err := oauthconfig.NewRequestStateSealerFromEnv()
		require.NoError(t, err)
		ops.elicitor, err = urlelicitationmcpgo.New[*providers.UserInfo](sealer)
		require.NoError(t, err)
	}
	type input struct{}
	addTool(ops, h.server, mcp.NewTool(ToolCreateModel), func(context.Context, input) (*modelconfig.ModelCreationResult, error) {
		if !h.saved {
			return &modelconfig.ModelCreationResult{KeyInput: &modelconfig.ModelKeyInput{OperationID: "op-1", URL: keyFormURL}}, nil
		}
		h.written++
		return &modelconfig.ModelCreationResult{Mode: ModeApply}, nil
	})
	return h
}

// call sends create_model as alice at protocol version, declaring URL mode
// elicitation when urlMode, and answers action to the key form under
// requestState when it is set.
func (h *keyFormHarness) call(version string, urlMode bool, requestState string, action mcp.ElicitationResponseAction) string {
	h.t.Helper()
	capabilities := map[string]any{}
	if urlMode {
		capabilities["elicitation"] = map[string]any{"url": map[string]any{}}
	}
	params := map[string]any{"name": ToolCreateModel, "arguments": map[string]any{}}
	ctx := handler.ContextWithUserInfo(h.t.Context(), &providers.UserInfo{ID: "alice", Issuer: "https://dex.example.test", ClientID: "muster"})
	if version == mcp.LATEST_PROTOCOL_VERSION {
		params["_meta"] = map[string]any{
			mcp.MetaKeyProtocolVersion:    version,
			mcp.MetaKeyClientInfo:         map[string]string{"name": "test", "version": "0"},
			mcp.MetaKeyClientCapabilities: capabilities,
		}
	} else {
		session := &legacySession{capabilities: mcp.ClientCapabilities{}}
		if urlMode {
			session.capabilities.Elicitation = &mcp.ElicitationCapability{URL: &struct{}{}}
		}
		ctx = h.server.WithContext(ctx, session)
	}
	if requestState != "" {
		params["requestState"] = requestState
		params["inputResponses"] = map[string]any{modelKeyInputPrefix + "op-1": map[string]string{"action": string(action)}}
	}
	request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	require.NoError(h.t, err)
	response, err := json.Marshal(h.server.HandleMessage(ctx, request))
	require.NoError(h.t, err)
	return string(response)
}

func TestKeyFormModernCaller(t *testing.T) {
	h := newKeyFormHarness(t, true)

	first := h.call(mcp.LATEST_PROTOCOL_VERSION, true, "", "")
	var challenge struct {
		Result struct {
			ResultType   string
			RequestState string
		}
	}
	require.NoError(t, json.Unmarshal([]byte(first), &challenge))
	require.Equal(t, "input_required", challenge.Result.ResultType, first)
	require.Contains(t, first, keyFormURL)
	require.NotContains(t, first, `"code":-32603`)
	state := challenge.Result.RequestState
	require.NotEmpty(t, state)

	declined := h.call(mcp.LATEST_PROTOCOL_VERSION, true, state, mcp.ElicitationResponseActionDecline)
	require.Contains(t, declined, `"isError":true`)
	require.Contains(t, declined, "declined")

	pending := h.call(mcp.LATEST_PROTOCOL_VERSION, true, state, mcp.ElicitationResponseActionAccept)
	require.Contains(t, pending, "input_required", "an accepted form whose key is not saved is asked again")
	require.Zero(t, h.written)

	h.saved = true
	done := h.call(mcp.LATEST_PROTOCOL_VERSION, true, state, mcp.ElicitationResponseActionAccept)
	require.NotContains(t, done, "input_required")
	require.NotContains(t, done, `"isError":true`)
	require.Equal(t, 1, h.written)
}

func TestKeyFormLegacyCaller(t *testing.T) {
	h := newKeyFormHarness(t, true)

	answer := h.call("2025-11-25", true, "", "")
	require.Contains(t, answer, `"code":-32042`)
	require.Contains(t, answer, keyFormURL)
}

func TestKeyFormCallerWithoutURLMode(t *testing.T) {
	h := newKeyFormHarness(t, true)

	answer := h.call(mcp.LATEST_PROTOCOL_VERSION, false, "", "")
	require.NotContains(t, answer, "input_required")
	require.Contains(t, answer, `"keyInput"`)
	require.Contains(t, answer, keyFormURL)
}

func TestKeyFormWithoutElicitor(t *testing.T) {
	h := newKeyFormHarness(t, false)

	modern := h.call(mcp.LATEST_PROTOCOL_VERSION, true, "", "")
	require.NotContains(t, modern, `"code":-32603`)
	require.NotContains(t, modern, `"code":-32042`)
	require.Contains(t, modern, `"keyInput"`)

	legacy := h.call("2025-11-25", true, "", "")
	require.Contains(t, legacy, `"code":-32042`)
	require.Contains(t, legacy, keyFormURL)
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
