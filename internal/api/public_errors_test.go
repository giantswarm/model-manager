package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/idtoken"
)

func TestPublicFailuresRetainStatusWithoutUpstreamDetails(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })
	const sensitive = "https://user:password@private.example.test/?token=secret" // #nosec G101 -- Credential-bearing fixture exercises public redaction.
	for _, test := range []struct {
		name          string
		err           error
		status        int
		code, message string
	}{
		{"unknown", errors.New(sensitive), http.StatusBadGateway, "backend_error", "backend request failed"},
		{"expired caller", apierrors.NewUnauthorized(sensitive), http.StatusUnauthorized, "invalid_token", "caller credential was rejected; retry with a fresh credential"},
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "private", errors.New(sensitive)), http.StatusForbidden, "forbidden", "operation forbidden for the caller"},
		{"unavailable", fmt.Errorf("%w: %s", backend.ErrUnavailable, sensitive), http.StatusServiceUnavailable, "unavailable", "backend unavailable"},
		{"validation", fmt.Errorf("%w: model is required", backend.ErrInvalid), http.StatusBadRequest, "invalid_request", "model is required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs.Reset()
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/models", nil)
			request = request.WithContext(idtoken.ContextWith(request.Context(), "caller-id-token"))
			p := (&REST{log: logger}).problem(request.Context(), test.err)
			require.Equal(t, test.status, p.GetStatus())
			body, err := json.Marshal(p)
			require.NoError(t, err)
			require.Contains(t, string(body), test.code)
			require.Contains(t, string(body), test.message)
			require.NotContains(t, string(body), sensitive)
			result := errResult(request.Context(), test.err)
			require.True(t, result.IsError)
			require.Contains(t, result.Content[0].(mcp.TextContent).Text, test.message)
			require.NotContains(t, result.Content[0].(mcp.TextContent).Text, sensitive)
			require.NotContains(t, logs.String(), "private.example.test")
			require.NotContains(t, logs.String(), "password")
			if test.status >= http.StatusInternalServerError {
				require.Contains(t, logs.String(), "request failed")
				require.Contains(t, logs.String(), "tool call failed")
				require.Contains(t, logs.String(), test.code)
			}
		})
	}
}

func TestBackgroundPublicErrorMessages(t *testing.T) {
	for _, test := range []struct {
		err     error
		message string
	}{
		{nil, ""}, {errors.New("private upstream response"), "backend request failed"},
		{context.Canceled, "cancelled"}, {context.DeadlineExceeded, "operation timed out"},
		{fmt.Errorf("%w: private", backend.ErrConflict), "conflict"},
	} {
		require.Equal(t, test.message, backend.PublicErrorMessage(test.err))
	}
}
