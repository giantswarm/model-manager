package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/jobs"
)

// Both transports answer every failure with the code classify gives it, and
// only a rejection of the caller's own bearer is a 401.
func TestTransportsAnswerTheSameCode(t *testing.T) {
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{&http.MaxBytesError{Limit: 1}, http.StatusRequestEntityTooLarge, "request_too_large"},
		{jobs.ErrIdentityRequired, http.StatusForbidden, "forbidden"},
		{apierrors.NewUnauthorized("expired"), http.StatusUnauthorized, "invalid_token"},
		{fmt.Errorf("%w: x", backend.ErrNotFound), http.StatusNotFound, "not_found"},
		{jobs.ErrNotFound, http.StatusNotFound, "not_found"},
		{backend.ErrNoBackend, http.StatusPreconditionFailed, "no_backend"},
		{fmt.Errorf("%w: x", backend.ErrInvalid), http.StatusBadRequest, "invalid_request"},
		{fmt.Errorf("%w: x", backend.ErrUnsupported), http.StatusNotImplemented, "unsupported"},
		{&gitops.ErrGrantRequired{App: "github", Reason: "grant it"}, http.StatusForbidden, "grant_required"},
		{fmt.Errorf("%w: connect", gitops.ErrAuthRequired), http.StatusForbidden, "auth_required"},
		{fmt.Errorf("%w: x", gitops.ErrRepositoryUnavailable), http.StatusPreconditionFailed, "repository_unavailable"},
		{fmt.Errorf("%w: x", backend.ErrGitOpsOwned), http.StatusConflict, "gitops_owned"},
		{fmt.Errorf("%w: x", backend.ErrConflict), http.StatusConflict, "conflict"},
		{fmt.Errorf("%w: x", backend.ErrUnfit), http.StatusPreconditionFailed, "does_not_fit"},
		{fmt.Errorf("%w: x", backend.ErrUnavailable), http.StatusServiceUnavailable, "unavailable"},
		{jobs.ErrShuttingDown, http.StatusServiceUnavailable, "unavailable"},
		{fmt.Errorf("%w: x", backend.ErrForbidden), http.StatusForbidden, "forbidden"},
		{apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "x", errors.New("denied")), http.StatusForbidden, "forbidden"},
		{errors.New("upstream"), http.StatusBadGateway, "backend_error"},
	} {
		t.Run(test.code+"/"+test.err.Error(), func(t *testing.T) {
			failure := classify(test.err)
			require.Equal(t, test.status, failure.Status)
			require.Equal(t, test.code, failure.Code)

			recorder := httptest.NewRecorder()
			NewREST(nil, slog.New(slog.DiscardHandler)).writeError(recorder, test.err)
			require.Equal(t, test.status, recorder.Code)
			var body errorBody
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
			require.Equal(t, test.code, body.Error.Code)

			result := errResult(test.err)
			require.True(t, result.IsError)
			require.True(t, strings.HasPrefix(result.Content[0].(mcp.TextContent).Text, test.code+": "))
		})
	}
}
