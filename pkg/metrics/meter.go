package metrics

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
)

const METER_INTERVAL = 30 * time.Second

// initMeter creates and configures an OpenTelemetry meter provider
func initMeter(ctx context.Context, wg *sync.WaitGroup, resource *resource.Resource) error {
	metricExporter, err := otlpmetrichttp.New(
		ctx,
		otlpmetrichttp.WithEndpointURL(endpoint("metrics")),
		otlpmetrichttp.WithHeaders(headers()),
		otlpmetrichttp.WithTimeout(EXPORT_TIMEOUT),
	)
	if err != nil {
		return fmt.Errorf("failed to create metric exporter: %w", err)
	}

	meterProvider := metric.NewMeterProvider(
		metric.WithReader(metric.NewPeriodicReader(metricExporter, metric.WithInterval(METER_INTERVAL))),
		metric.WithResource(resource),
	)

	otel.SetMeterProvider(meterProvider)

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), EXPORT_TIMEOUT)
		defer cancel()
		if err := meterProvider.Shutdown(shutdownCtx); err != nil {
			log.Warn().Str("endpoint", endpoint("metrics")).Err(err).Msg("metrics shutdown failed")
		} else {
			log.Debug().Str("endpoint", endpoint("metrics")).Msg("metrics shutdown")
		}
	}()

	log.Debug().Str("endpoint", endpoint("metrics")).Msg("metrics initialized")

	return nil
}
