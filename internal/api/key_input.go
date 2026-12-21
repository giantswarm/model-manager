package api

import (
	"errors"

	"github.com/giantswarm/mcp-oauth/handler"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/model-manager/internal/modelconfig"
)

// modelKeyInput names credential-api's model key form in inputRequests. The
// requestState is sealed for the caller, the tool and its arguments, which
// carry newKeyRequestId, so one key serves every operation.
const modelKeyInput = "model-key"

const modelKeyInputMessage = "Enter the model key on credential-api, then repeat the same model request."

// withModelKeyInput asks the caller to open credential-api's model key form
// when the tool answers modelconfig.ErrModelKeyInputRequired, in the shape of
// its protocol revision: an input request with a sealed requestState from
// 2026-07-28, -32042 before, and for a caller without URL mode elicitation a
// tool error without the URL. The caller repeats the call once the key is
// saved; accept means the person agreed to open the page, so a key still
// pending is asked for again. A retry that declines or cancels ends the call
// without writing.
func (o *operations) withModelKeyInput(tool mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return urlelicitationmcpgo.URLElicitationRequiredMiddleware(o.elicitor, modelKeyInput, handler.UserInfoFromContext,
		func(err error) (string, string, bool) {
			required, ok := errors.AsType[*modelconfig.ErrModelKeyInputRequired](err)
			if !ok {
				return "", "", false
			}
			return modelKeyInputMessage, required.Page.URL, true
		})(tool)
}

// keyInputResult is a write's result that can wait on the key form.
type keyInputResult interface {
	KeyInputPage() *modelconfig.ModelKeyInput
}

// keyInputPage is the key form out waits on, nil when none.
func keyInputPage(out any) *modelconfig.ModelKeyInput {
	if result, ok := out.(keyInputResult); ok {
		return result.KeyInputPage()
	}
	return nil
}

// asksForKey reports whether a tool answering O can wait on the key form.
func asksForKey[O any]() bool {
	_, ok := any((*O)(nil)).(keyInputResult)
	return ok
}
