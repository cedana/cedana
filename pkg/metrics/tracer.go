package metrics

import (
	"context"
	"fmt"
	"sync"

	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
)

// initTracer creates and configures an OpenTelemetry trace provider
func initTracer(ctx context.Context, wg *sync.WaitGroup, resource *resource.Resource) error {
	traceExporter, err := otlptrace.New(
		ctx,
		otlptracehttp.NewClient(
			otlptracehttp.WithEndpointURL(endpoint("traces")),
			otlptracehttp.WithHeaders(headers()),
			otlptracehttp.WithTimeout(EXPORT_TIMEOUT),
		))
	if err != nil {
		return fmt.Errorf("failed to create trace exporter: %w", err)
	}

	traceProvider := trace.NewTracerProvider(
		trace.WithBatcher(traceExporter),
		trace.WithResource(resource),
	)

	otel.SetTracerProvider(traceProvider)

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), EXPORT_TIMEOUT)
		defer cancel()
		if err := traceProvider.Shutdown(shutdownCtx); err != nil {
			log.Warn().Str("endpoint", endpoint("traces")).Err(err).Msg("tracing shutdown failed")
		} else {
			log.Debug().Str("endpoint", endpoint("traces")).Msg("tracing shutdown")
		}
	}()

	log.Debug().Str("endpoint", endpoint("traces")).Msg("tracing initialized")

	return nil
}
