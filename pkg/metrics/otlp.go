package metrics

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.4.0"
)

// endpoint returns the OTLP/HTTP URL a signal (traces, metrics, logs) is exported to:
// the Cedana connection's, which takes the connection's auth token.
func endpoint(signal string) string {
	return config.Global.Connection.URL + "/otlp/v1/" + signal
}

func headers() map[string]string {
	return map[string]string{"Authorization": "Bearer " + config.Global.Connection.AuthToken}
}

// local logs telemetry's own failures (a refused export, a timeout) where the
// process's logs went before the exporter was added: never to the exporter, which is what failed, and
// never to stdout or stderr directly. A shim's stdout and stderr are its reply to
// containerd (an error printed there broke the address it hands back, and every
// container start with it), and a restored container's are pipes nobody may be reading.
var local = zerolog.Nop()

// initLocal sets local up on the process's own log writer, before the exporter is added to it,
// and routes the OpenTelemetry SDK's errors (printed to stderr by default) through it.
func initLocal(service string) {
	w := logging.GlobalWriter
	if w == nil {
		w = io.Discard
	}
	local = zerolog.New(w).Level(logging.Level).With().Timestamp().Str("service", service).Logger()
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		local.Warn().Err(err).Msg("telemetry export failed")
	}))
}

const EXPORT_TIMEOUT = 2 * time.Second

// Init initializes OpenTelemetry logs, tracing and metrics, exported through the Cedana connection.
// Extra resource attributes (e.g. installed plugin versions, see
// ResourceAttributes) are attached to every log, trace and metric emitted.
func Init(ctx context.Context, wg *sync.WaitGroup, service, version string, extra ...attribute.KeyValue) {
	log := log.With().Str("service", service).Str("version", version).Logger()

	handleErr := func(err error) {
		log.Warn().Err(err).Msg("metrics will not be exported")
	}

	initLocal(service)
	initPropagator()

	if config.Global.Connection.URL == "" || config.Global.Connection.AuthToken == "" {
		handleErr(fmt.Errorf("connection URL or AuthToken unset in config/env"))
		return
	}

	// The OTLP exporters read OTEL_EXPORTER_OTLP_* from the environment before
	// applying our options. We configure them from the connection,
	// so drop any inherited values to avoid conflicting or malformed settings.
	for _, k := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_METRICS_HEADERS",
	} {
		os.Unsetenv(k)
	}

	host, err := utils.GetHost(ctx)
	if err != nil {
		handleErr(err)
		return
	}

	attrs := []attribute.KeyValue{
		semconv.HostNameKey.String(host.Hostname),
		semconv.HostIDKey.String(host.ID),
		semconv.HostArchKey.String(host.KernelArch),
		semconv.ServiceNameKey.String(service),
		semconv.ServiceVersionKey.String(version),
		semconv.K8SNodeNameKey.String(host.Hostname),
	}
	// A process run for one operation (the runtime's `cedana restore`) names it on everything it
	// exports, not only on its root span: that ends only when the restored container exits.
	if op := os.Getenv(OPERATION_ENV); op != "" {
		attrs = append(attrs, attribute.String(OPERATION_ATTRIBUTE, op))
	}
	attrs = append(attrs, extra...)

	resource, err := resource.New(ctx, resource.WithAttributes(attrs...))
	if err != nil {
		handleErr(err)
		return
	}

	err = initLogger(ctx, wg, resource)
	if err != nil {
		handleErr(err)
		return
	}

	err = initTracer(ctx, wg, resource)
	if err != nil {
		handleErr(err)
		return
	}

	err = initMeter(ctx, wg, resource)
	if err != nil {
		handleErr(err)
		return
	}
}

// ResourceAttributes converts a map of attribute key to value into OpenTelemetry
// resource attributes, suitable for passing to Init.
func ResourceAttributes(m map[string]string) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, len(m))
	for k, v := range m {
		attrs = append(attrs, attribute.String(k, v))
	}
	return attrs
}

// initPropagator initializes the OpenTelemetry propagator for context propagation
func initPropagator() {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
}
