package api

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/idtoken"
	"github.com/giantswarm/model-manager/internal/jobs"
)

// Both transports answer every failure with the code classify gives it, and
// only a rejection of the caller's own bearer is a 401.
func TestTransportsAnswerTheSameCode(t *testing.T) {
	errorsDoc, err := os.ReadFile("../../docs/errors.md")
	require.NoError(t, err)
	callerRequest := func(t *testing.T) *http.Request {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/models", nil)
		return request.WithContext(idtoken.ContextWith(request.Context(), "caller-id-token"))
	}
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
			require.Contains(t, string(errorsDoc), "\n## "+test.code+"\n", "docs/errors.md documents the problem type")
			request := callerRequest(t)
			status, detail := classify(request.Context(), test.err)
			require.Equal(t, test.status, status)
			require.Equal(t, test.code, detail.Code)

			p := NewREST(nil, buildinfo.Info{}, slog.New(slog.DiscardHandler)).problem(request.Context(), test.err)
			require.Equal(t, test.status, p.GetStatus())
			require.Equal(t, test.code, p.Code)
			require.Equal(t, problemTitles[test.code], p.Title)

			result := errResult(request.Context(), test.err)
			require.True(t, result.IsError)
			require.True(t, strings.HasPrefix(result.Content[0].(mcp.TextContent).Text, test.code+": "))
		})
	}
}

// Every problem type has one title and one section in docs/errors.md, and
// the reverse.
func TestProblemTypesAreDocumented(t *testing.T) {
	errorsDoc, err := os.ReadFile("../../docs/errors.md")
	require.NoError(t, err)
	var documented []string
	for line := range strings.Lines(string(errorsDoc)) {
		if code, ok := strings.CutPrefix(strings.TrimSpace(line), "## "); ok {
			documented = append(documented, code)
		}
	}
	require.ElementsMatch(t, documented, slices.Collect(maps.Keys(problemTitles)))
}

// Without the caller's token on the request, model-manager called the
// Kubernetes API with its ServiceAccount: a rejection is not the caller's
// bearer, so neither transport answers 401 or names invalid_token.
func TestServiceAccountRejectionIsABackendError(t *testing.T) {
	rejected := apierrors.NewUnauthorized("service account token expired")
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/models", nil)

	p := NewREST(nil, buildinfo.Info{}, slog.New(slog.DiscardHandler)).problem(request.Context(), rejected)
	require.Equal(t, http.StatusBadGateway, p.GetStatus())
	require.Equal(t, "backend_error", p.Code)
	require.Equal(t, "backend request failed", p.Detail)

	result := errResult(request.Context(), rejected)
	require.True(t, result.IsError)
	require.Equal(t, "backend_error: backend request failed", result.Content[0].(mcp.TextContent).Text)
}
