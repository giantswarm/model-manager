package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/mcp-toolkit/problem"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/idtoken"
	"github.com/giantswarm/model-manager/internal/jobs"
)

// Both transports answer every failure with the code of the problem classify
// gives it, and only a rejection of the caller's own bearer is a 401.
func TestTransportsAnswerTheSameCode(t *testing.T) {
	callerRequest := func(t *testing.T) *http.Request {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/models", nil)
		return request.WithContext(idtoken.ContextWith(request.Context(), "caller-id-token"))
	}
	for _, test := range []struct {
		err  error
		want problem.Type
	}{
		{&http.MaxBytesError{Limit: 1}, problem.RequestTooLarge},
		{jobs.ErrIdentityRequired, problem.Forbidden},
		{apierrors.NewUnauthorized("expired"), problem.InvalidToken},
		{fmt.Errorf("%w: x", backend.ErrNotFound), problem.NotFound},
		{jobs.ErrNotFound, problem.NotFound},
		{backend.ErrNoBackend, noBackend},
		{fmt.Errorf("%w: x", backend.ErrInvalid), problem.InvalidRequest},
		{fmt.Errorf("%w: x", backend.ErrUnsupported), problem.Unsupported},
		{&gitops.ErrGrantRequired{App: "github", Reason: "grant it"}, problem.GrantRequired},
		{fmt.Errorf("%w: connect", gitops.ErrAuthRequired), problem.AuthRequired},
		{fmt.Errorf("%w: x", gitops.ErrRepositoryUnavailable), problem.Conflict},
		{fmt.Errorf("%w: x", backend.ErrGitOpsOwned), problem.GitOpsOwned},
		{fmt.Errorf("%w: x", backend.ErrConflict), problem.Conflict},
		{fmt.Errorf("create: %w", apierrors.NewAlreadyExists(schema.GroupResource{Resource: "modelconfigs"}, "x")), problem.AlreadyExists},
		{fmt.Errorf("%w: x", backend.ErrUnfit), doesNotFit},
		{fmt.Errorf("%w: x", backend.ErrUnavailable), problem.Unavailable},
		{jobs.ErrShuttingDown, problem.Unavailable},
		{fmt.Errorf("%w: x", backend.ErrForbidden), problem.Forbidden},
		{apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "x", errors.New("denied")), problem.Forbidden},
		{errors.New("upstream"), problem.BackendError},
	} {
		t.Run(test.want.Code+"/"+test.err.Error(), func(t *testing.T) {
			request := callerRequest(t)
			kind, detail := classify(request.Context(), test.err)
			require.Equal(t, test.want, kind)
			require.Equal(t, test.want.Code, detail.Code)

			p := NewREST(nil, buildinfo.Info{}, slog.New(slog.DiscardHandler)).problem(request.Context(), test.err)
			require.Equal(t, test.want, problem.Type{URI: p.Type, Title: p.Title, Status: p.GetStatus(), Code: p.Code})

			result := errResult(request.Context(), test.err)
			require.True(t, result.IsError)
			require.True(t, strings.HasPrefix(result.Content[0].(mcp.TextContent).Text, test.want.Code+": "))
		})
	}
}

// huma's own refusals keep the status it has written, and their title is that
// status's text.
func TestRefusalsKeepTheStatusHumaWrote(t *testing.T) {
	for status, want := range map[int]problem.Type{
		http.StatusBadRequest:            problem.InvalidRequest,
		http.StatusUnprocessableEntity:   {URI: "about:blank", Title: "Unprocessable Entity", Status: http.StatusUnprocessableEntity, Code: "invalid_request"},
		http.StatusRequestEntityTooLarge: problem.RequestTooLarge,
		http.StatusInternalServerError:   {URI: "about:blank", Title: "Internal Server Error", Status: http.StatusInternalServerError, Code: "backend_error"},
	} {
		require.Equal(t, want, refusalType(status))
	}
}

// docs/errors.md has a section for each problem type only model-manager has,
// at the anchor its URI names, and no other.
func TestOwnProblemTypesAreDocumented(t *testing.T) {
	errorsDoc, err := os.ReadFile("../../docs/errors.md")
	require.NoError(t, err)
	var documented []string
	for line := range strings.Lines(string(errorsDoc)) {
		if code, ok := strings.CutPrefix(strings.TrimSpace(line), "## "); ok {
			documented = append(documented, errorDocs+code)
		}
	}
	require.ElementsMatch(t, documented, []string{noBackend.URI, doesNotFit.URI})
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
