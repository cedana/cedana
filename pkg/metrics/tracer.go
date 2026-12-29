package metrics

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/cedana/cedana/pkg/door"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.4.0"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// What ServiceTracer makes other services' tracers of
var services struct {
	mu        sync.Mutex
	exporter  trace.SpanExporter // nil when nothing is exported
	resource  *resource.Resource
	providers map[string]*trace.TracerProvider
}

// ServiceTracer is a tracer whose spans are of another service on this node than this process's
// own, for one that can't send them itself.
func ServiceTracer(service string) oteltrace.Tracer {
	services.mu.Lock()
	defer services.mu.Unlock()
	if services.exporter == nil {
		return otel.Tracer(TRACER_NAME)
	}
	provider := services.providers[service]
	if provider == nil {
		res, err := resource.Merge(services.resource, resource.NewSchemaless(semconv.ServiceNameKey.String(service)))
		if err != nil {
			return otel.Tracer(TRACER_NAME)
		}
		provider = trace.NewTracerProvider(trace.WithBatcher(services.exporter), trace.WithResource(res))
		services.providers[service] = provider
	}
	return provider.Tracer(TRACER_NAME)
}

// initTracer creates and configures an OpenTelemetry trace provider
func initTracer(ctx context.Context, wg *sync.WaitGroup, resource *resource.Resource) error {
	traceExporter, err := otlptrace.New(
		ctx,
		otlptracehttp.NewClient(
			otlptracehttp.WithEndpointURL(endpoint("traces")),
			otlptracehttp.WithHTTPClient(&http.Client{Transport: door.Transport, Timeout: EXPORT_TIMEOUT}),
		))
	if err != nil {
		return fmt.Errorf("failed to create trace exporter: %w", err)
	}

	traceProvider := trace.NewTracerProvider(
		trace.WithBatcher(traceExporter),
		trace.WithResource(resource),
	)

	otel.SetTracerProvider(traceProvider)
	services.mu.Lock()
	services.exporter, services.resource, services.providers = traceExporter, resource, map[string]*trace.TracerProvider{}
	services.mu.Unlock()

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), EXPORT_TIMEOUT)
		defer cancel()
		services.mu.Lock()
		for _, provider := range services.providers {
			provider.ForceFlush(shutdownCtx)
		}
		services.exporter = nil
		services.mu.Unlock()
		if err := traceProvider.Shutdown(shutdownCtx); err != nil {
			log.Warn().Str("endpoint", endpoint("traces")).Err(err).Msg("tracing shutdown failed")
		} else {
			log.Debug().Str("endpoint", endpoint("traces")).Msg("tracing shutdown")
		}
	}()

	log.Debug().Str("endpoint", endpoint("traces")).Msg("tracing initialized")

	return nil
}
