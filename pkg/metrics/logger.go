package metrics

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cedana/cedana/pkg/logging"
	"github.com/cedana/cedana/pkg/plugins"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.4.0"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

const (
	LOGGER_FLUSH_INTERVAL = 5 * time.Second
	// A burst (the GPU's logs of a restore) is sent before the interval is over, not dropped.
	LOGGER_FLUSH_LINES = 2000
	// How many lines wait for the next flush at most. Past it, lines are dropped and counted:
	// a burst, or a collector that does not answer, must not grow the process without end.
	LOGGER_MAX_BUFFERED = 10000
)

type logEntry struct {
	Timestamp      int64 // Unix nanoseconds
	SeverityText   string
	SeverityNumber int32
	Body           string
	Attributes     map[string]string
	Resources      map[string]string
}

// mapZerologLevelToOTel maps zerolog levels to OTel severity.
func mapZerologLevelToOTel(level zerolog.Level) (string, int32) {
	switch level {
	case zerolog.TraceLevel:
		return "trace", 1
	case zerolog.DebugLevel:
		return "debug", 5
	case zerolog.InfoLevel:
		return "info", 9
	case zerolog.WarnLevel:
		return "warn", 13
	case zerolog.ErrorLevel:
		return "error", 17
	case zerolog.FatalLevel:
		return "fatal", 21
	case zerolog.PanicLevel:
		return "fatal", 21 // OTel doesn't have Panic, map to FATAL
	case zerolog.NoLevel, zerolog.Disabled:
		return "unknown", 0
	default:
		return strings.ToLower(level.String()), 0 // Best effort
	}
}

// otlpWriter implements io.Writer to send logs to an OTLP/HTTP logs endpoint
type otlpWriter struct {
	httpClient *http.Client
	endpoint   string
	headers    map[string]string
	resource   map[string]string
	services   map[string]map[string]string // Resource of each other service logged through us, by service/plugin
	logBuffer  []logEntry
	dropped    int           // lines dropped since the last flush, the buffer being full
	full       chan struct{} // told when there is a burst to send

	mu sync.Mutex
}

func initLogger(ctx context.Context, wg *sync.WaitGroup, resource *resource.Resource) error {
	sw := &otlpWriter{
		httpClient: &http.Client{Timeout: EXPORT_TIMEOUT},
		endpoint:   endpoint("logs"),
		headers:    headers(),
		resource:   make(map[string]string),
		services:   make(map[string]map[string]string),
		full:       make(chan struct{}, 1),
	}

	if resource != nil {
		attrs := resource.Attributes()
		for _, attr := range attrs {
			sw.resource[string(attr.Key)] = attr.Value.AsString()
		}
	}

	ticker := time.NewTicker(LOGGER_FLUSH_INTERVAL)

	wg.Go(func() {
		for {
			select {
			case <-ticker.C:
				sw.flushBuffer()
			case <-sw.full:
				sw.flushBuffer()
			case <-ctx.Done():
				log.Debug().Str("endpoint", sw.endpoint).Msg("logging shutdown")

				ticker.Stop()
				sw.flushBuffer()
				return
			}
		}
	})

	logging.Add(sw)

	log.Debug().Str("endpoint", sw.endpoint).Msg("logging initialized")

	return nil
}

func (sw *otlpWriter) Write(p []byte) (n int, err error) {
	var zerologEntry map[string]any
	if err := json.Unmarshal(p, &zerologEntry); err != nil {
		local.Warn().Err(err).Msg("dropping a log line that is not JSON")
		return len(p), nil // Consume and drop
	}

	var tsNano int64 = time.Now().UnixNano() // Default to now

	levelStr, _ := zerologEntry[zerolog.LevelFieldName].(string)
	parsedLevel, _ := zerolog.ParseLevel(levelStr) // Handles error by defaulting to NoLevel
	severityText, severityNumber := mapZerologLevelToOTel(parsedLevel)

	body, _ := zerologEntry[zerolog.MessageFieldName].(string)
	error, _ := zerologEntry[zerolog.ErrorFieldName].(string)
	if error != "" {
		body = fmt.Sprintf("%s: %s", body, error) // Append error if present
	}

	attributes := make(map[string]string)
	resource := sw.resource
	var service string

	for k, v := range zerologEntry {
		if k == zerolog.TimestampFieldName || k == zerolog.LevelFieldName || k == zerolog.MessageFieldName || k == zerolog.ErrorFieldName {
			continue
		}
		switch k {
		case logging.SERVICE_FIELD:
			service, _ = v.(string)
		case logging.TIME_FIELD:
			at, _ := v.(string)
			if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
				tsNano = t.UnixNano()
			}
		case zerolog.CallerFieldName:
			attributes["code.filepath"], _ = v.(string)
		case zerolog.ErrorStackFieldName:
			attributes["exception.stacktrace"], _ = v.(string)
		default:
			attributes[k] = fmt.Sprintf("%v", v)
		}
	}

	if service != "" {
		resource = sw.serviceResource(service, attributes["plugin"])
	}

	logEntry := logEntry{
		Timestamp:      tsNano,
		SeverityText:   severityText,
		SeverityNumber: severityNumber,
		Body:           body,
		Attributes:     attributes,
		Resources:      resource,
	}

	sw.mu.Lock()
	if len(sw.logBuffer) < LOGGER_MAX_BUFFERED {
		sw.logBuffer = append(sw.logBuffer, logEntry)
		if len(sw.logBuffer) >= LOGGER_FLUSH_LINES {
			select {
			case sw.full <- struct{}{}:
			default:
			}
		}
	} else {
		sw.dropped++
	}
	sw.mu.Unlock()

	return len(p), nil
}

// Returns our resource as the given service, with the installed version of the plugin
// that ships it instead of ours
func (sw *otlpWriter) serviceResource(service string, plugin string) map[string]string {
	sw.mu.Lock()
	defer sw.mu.Unlock()

	key := service + "/" + plugin
	if resource, ok := sw.services[key]; ok {
		return resource
	}
	resource := maps.Clone(sw.resource)
	resource[string(semconv.ServiceNameKey)] = service
	delete(resource, string(semconv.ServiceVersionKey))
	if version, ok := sw.resource[plugins.VersionAttributeKey(strings.ToLower(plugin))]; ok && plugin != "" {
		resource[string(semconv.ServiceVersionKey)] = version
	}
	sw.services[key] = resource

	return resource
}

func (sw *otlpWriter) flushBuffer() {
	sw.mu.Lock()
	batchToSend, dropped := sw.logBuffer, sw.dropped
	sw.logBuffer, sw.dropped = nil, 0
	sw.mu.Unlock()
	if dropped > 0 {
		local.Warn().Int("lines", dropped).Msg("log lines dropped: more came between flushes than are kept")
	}
	if len(batchToSend) == 0 {
		return
	}

	data, err := proto.Marshal(otlpLogs(batchToSend))
	if err != nil {
		local.Warn().Err(err).Msg("marshalling a log batch failed")
		return
	}

	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	z.Write(data)
	z.Close()
	req, err := http.NewRequest("POST", sw.endpoint, &compressed)
	if err != nil {
		local.Warn().Err(err).Msg("creating the log export request failed")
		return
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	for k, v := range sw.headers {
		req.Header.Set(k, v)
	}

	resp, err := sw.httpClient.Do(req)
	if err != nil {
		local.Warn().Err(err).Msg("sending logs failed")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		local.Warn().Int("status", resp.StatusCode).Str("response", string(bodyBytes)).Msg("a log batch was refused")
	}
}

// otlpLogs returns the OTLP export request for a batch, its entries grouped by the
// service they were logged as.
func otlpLogs(batch []logEntry) *collogspb.ExportLogsServiceRequest {
	attributes := func(m map[string]string) []*commonpb.KeyValue {
		attrs := make([]*commonpb.KeyValue, 0, len(m))
		for k, v := range m {
			attrs = append(attrs, &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}})
		}
		return attrs
	}

	req := &collogspb.ExportLogsServiceRequest{}
	scopes := make(map[string]*logspb.ScopeLogs)
	for _, entry := range batch {
		service := entry.Resources[string(semconv.ServiceNameKey)] + "/" + entry.Resources[string(semconv.ServiceVersionKey)]
		scope, ok := scopes[service]
		if !ok {
			scope = &logspb.ScopeLogs{}
			scopes[service] = scope
			req.ResourceLogs = append(req.ResourceLogs, &logspb.ResourceLogs{
				Resource:  &resourcepb.Resource{Attributes: attributes(entry.Resources)},
				ScopeLogs: []*logspb.ScopeLogs{scope},
			})
		}
		scope.LogRecords = append(scope.LogRecords, &logspb.LogRecord{
			TimeUnixNano:   uint64(entry.Timestamp),
			SeverityText:   entry.SeverityText,
			SeverityNumber: logspb.SeverityNumber(entry.SeverityNumber),
			Body:           &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: entry.Body}},
			Attributes:     attributes(entry.Attributes),
		})
	}
	return req
}
