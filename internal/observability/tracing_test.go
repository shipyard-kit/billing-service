//go:build !no_apm

package observability

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

func TestResolveTracingProvider(t *testing.T) {
	t.Run("prefers OTel when both are set", func(t *testing.T) {
		t.Setenv("TRACING_PROVIDER", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://otel:4317")
		t.Setenv("OTEL_SDK_DISABLED", "")
		t.Setenv("DD_AGENT_HOST", "datakit-service.observability-sit.svc")
		if got := ResolveTracingProvider(); got != ProviderOTel {
			t.Fatalf("got %q, want %q", got, ProviderOTel)
		}
	})

	t.Run("falls back to ddtrace when OTel is absent", func(t *testing.T) {
		t.Setenv("TRACING_PROVIDER", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		t.Setenv("DD_AGENT_HOST", "datakit-service.observability-sit.svc")
		t.Setenv("DD_TRACE_ENABLED", "")
		if got := ResolveTracingProvider(); got != ProviderDDTrace {
			t.Fatalf("got %q, want %q", got, ProviderDDTrace)
		}
	})

	t.Run("defaults to none", func(t *testing.T) {
		t.Setenv("TRACING_PROVIDER", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		t.Setenv("DD_AGENT_HOST", "")
		if got := ResolveTracingProvider(); got != ProviderNone {
			t.Fatalf("got %q, want %q", got, ProviderNone)
		}
	})
}

func TestWrapHTTPHandler(t *testing.T) {
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	for _, provider := range []string{ProviderNone, ProviderOTel, ProviderDDTrace} {
		h := WrapHTTPHandler(provider, "web-saas-billing", "billing.request", base)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("provider %s: got status %d", provider, rec.Code)
		}
	}
}

func TestWrapHTTPClient(t *testing.T) {
	t.Run("ddtrace wraps transport", func(t *testing.T) {
		t.Setenv("TRACING_PROVIDER", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		t.Setenv("DD_AGENT_HOST", "datakit-service.observability-prod.svc")
		t.Setenv("DD_TRACE_ENABLED", "true")
		base := &http.Client{}
		got := WrapHTTPClient(base, "web-saas-billing")
		if got == nil || got.Transport == nil {
			t.Fatalf("expected wrapped client transport for ddtrace")
		}
	})
}

func TestConfigureSetsW3CPropagator(t *testing.T) {
	prevProvider := otel.GetTracerProvider()
	prevPropagator := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevProvider)
		otel.SetTextMapPropagator(prevPropagator)
	})
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_SDK_DISABLED", "false")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "0.1")

	shutdown, err := Configure(context.Background(), "web-saas-billing")
	if err != nil {
		t.Fatalf("Configure failed: %v", err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	fields := otel.GetTextMapPropagator().Fields()
	found := map[string]bool{}
	for _, f := range fields {
		found[f] = true
	}
	if !found["traceparent"] || !found["baggage"] {
		t.Fatalf("expected traceparent and baggage propagator fields, got %v", fields)
	}
}
