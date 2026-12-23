package cmd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	credentialclient "github.com/giantswarm/credential-api/client"
	oauthvalkey "github.com/giantswarm/mcp-oauth/storage/valkey"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/jobs/valkeytest"
)

func recordTelemetry(t *testing.T) (*tracetest.SpanRecorder, *sdkmetric.ManualReader) {
	t.Helper()
	recorder, reader := tracetest.NewSpanRecorder(), sdkmetric.NewManualReader()
	tracers, meters, propagator := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(tracers)
		otel.SetMeterProvider(meters)
		otel.SetTextMapPropagator(propagator)
	})
	return recorder, reader
}

// histogram is the float histogram name that reader collected.
func histogram(t *testing.T, reader *sdkmetric.ManualReader, name string) metricdata.Histogram[float64] {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	for _, scope := range collected.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if data, ok := metric.Data.(metricdata.Histogram[float64]); ok && metric.Name == name {
				return data
			}
		}
	}
	require.Failf(t, "no histogram", "%s", name)
	return metricdata.Histogram[float64]{}
}

func TestCredentialAPICallsCarryTheCallersTrace(t *testing.T) {
	recorder, reader := recordTelemetry(t)
	headers := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("token"), 0o600))
	client, err := newCredentialAPIClient(server.URL, token)
	require.NoError(t, err)

	ctx, parent := otel.Tracer("test").Start(t.Context(), "create_model")
	_, err = client.Status(ctx, "operation")
	parent.End()
	var refused *credentialclient.Error
	require.ErrorAs(t, err, &refused)

	span := recorder.Ended()[0]
	require.Equal(t, trace.SpanKindClient, span.SpanKind())
	require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
	require.Contains(t, (<-headers).Get("Traceparent"), span.SpanContext().SpanID().String())
	require.Len(t, histogram(t, reader, "http.client.request.duration").DataPoints, 1)
}

func TestValkeyJobStoreCommandsAreTracedWithoutTheirKeys(t *testing.T) {
	prefix := valkeytest.Prefix()
	valkeytest.Client(t, prefix)
	recorder, reader := recordTelemetry(t)
	store, closeStore, err := newJobStore(t.Context(), &oauthvalkey.Config{Address: os.Getenv("VALKEY_TEST_ADDR"), KeyPrefix: prefix})
	require.NoError(t, err)
	t.Cleanup(closeStore)

	ctx, parent := otel.Tracer("test").Start(t.Context(), "get_job")
	_, err = jobs.NewManager(jobs.WithValkey(store), jobs.WithAnonymousAccess(true)).GetFor(ctx, "secret-job")
	parent.End()
	require.Error(t, err)

	var names []string
	for _, span := range recorder.Ended() {
		if span.Parent().SpanID() != parent.SpanContext().SpanID() {
			continue
		}
		names = append(names, span.Name())
		for _, attribute := range span.Attributes() {
			require.NotContains(t, attribute.Value.String(), "secret-job")
		}
	}
	require.Contains(t, names, "GET")
	var operations []string
	for _, point := range histogram(t, reader, "valkey_command_duration_seconds").DataPoints {
		for _, attribute := range point.Attributes.ToSlice() {
			require.NotContains(t, attribute.Value.String(), "secret-job")
			require.NotContains(t, attribute.Value.String(), prefix)
		}
		operation, _ := point.Attributes.Value("operation")
		operations = append(operations, operation.AsString())
	}
	require.Contains(t, operations, "GET")
}
