package gitops

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestGitOpsGitHubRequestPropagatesTraceContext(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previousProvider, previousPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})
	headers := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(upstream.Close)
	github, err := NewGitHub("fixture-token", upstream.URL+"/api/v3")
	require.NoError(t, err)

	ctx, parent := provider.Tracer("test").Start(t.Context(), "commit")
	allowed, err := github.CanReadRepository(ctx, fleet)
	parent.End()
	require.NoError(t, err)
	require.True(t, allowed)
	client := recorder.Ended()[0]
	require.Equal(t, trace.SpanKindClient, client.SpanKind())
	require.Equal(t, parent.SpanContext().SpanID(), client.Parent().SpanID())
	header := <-headers
	require.Contains(t, header.Get("Traceparent"), client.SpanContext().SpanID().String())
	require.Equal(t, "Bearer fixture-token", header.Get("Authorization"))
}

// TestGitHubReadsTheRepositoryWithThePersonsToken checks the repository on
// the configured API URL with the person's token.
func TestGitHubReadsTheRepositoryWithThePersonsToken(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		want   bool
		auth   bool
	}{
		"installed":     {status: http.StatusOK, want: true},
		"not installed": {status: http.StatusNotFound},
		"bad token":     {status: http.StatusUnauthorized, auth: true},
		"forbidden":     {status: http.StatusForbidden, auth: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v3/repos/giantswarm/lab-fleet", r.URL.Path)
				assert.Equal(t, "Bearer ghu_x", r.Header.Get("Authorization"))
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = w.Write([]byte("{}"))
				}
			}))
			defer srv.Close()
			gh, err := NewGitHub("ghu_x", srv.URL+"/api/v3")
			require.NoError(t, err)
			ok, err := gh.CanReadRepository(t.Context(), fleet)
			if tc.auth {
				var auth *forge.AuthError
				require.ErrorAs(t, err, &auth)
				assert.Equal(t, tc.status, auth.Status)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, ok)
		})
	}
}
