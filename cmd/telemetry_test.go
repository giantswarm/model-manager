package cmd

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	oauthvalkey "github.com/giantswarm/mcp-oauth/storage/valkey"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider, propagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(provider)
		otel.SetTextMapPropagator(propagator)
	})
	return recorder
}

func TestCredentialAPICallsCarryTheTrace(t *testing.T) {
	recorder := recordSpans(t)
	var traceparent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceparent = r.Header.Get("traceparent")
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("token"), 0o600))

	client, err := newCredentialAPIClient(server.URL, token)
	require.NoError(t, err)
	_, err = client.Status(t.Context(), "operation")
	require.Error(t, err)

	require.Len(t, recorder.Ended(), 1)
	require.Contains(t, traceparent, recorder.Ended()[0].SpanContext().TraceID().String())
}

func TestJobStoreIsTraced(t *testing.T) {
	recorder := recordSpans(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	_, _, err = newJobStore(t.Context(), &oauthvalkey.Config{Address: address, OperationTimeout: 25 * time.Millisecond, StartupTimeout: 50 * time.Millisecond})
	require.Error(t, err)

	require.NotEmpty(t, recorder.Ended())
	require.Equal(t, "valkey.dial", recorder.Ended()[0].Name())
}
