package metrics

import (
	"context"
	"os"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/utils"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const (
	TRACER_NAME = "cedana/daemon"
	METER_NAME  = "cedana/daemon"

	// OPERATION_KEY is the gRPC metadata naming the cluster operation a call is for. Its span is
	// tagged OPERATION_ATTRIBUTE, which is how the spoke finds an operation's traces.
	OPERATION_KEY       = "cedana-operation"
	OPERATION_ATTRIBUTE = "operation_id"
	// OPERATION_ENV names the operation for a whole process: the cedana runtime sets it when it
	// runs `cedana restore` for a restore the spoke asked for.
	OPERATION_ENV = "CEDANA_OPERATION"
)

// WithOperation names the operation the calls made with ctx are for.
func WithOperation(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, OPERATION_KEY, id)
}

// OperationOf is the operation the work under ctx is for, as a span attribute: the one the call
// names, else the process's own (OPERATION_ENV), else none.
func OperationOf(ctx context.Context) []attribute.KeyValue {
	id := os.Getenv(OPERATION_ENV)
	if ids := metadata.ValueFromIncomingContext(ctx, OPERATION_KEY); len(ids) > 0 && ids[0] != "" {
		id = ids[0]
	}
	if id == "" {
		return nil
	}
	return []attribute.KeyValue{attribute.String(OPERATION_ATTRIBUTE, id)}
}

func UnaryTracer(host *daemon.Host) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !config.Global.Metrics {
			return handler(ctx, req)
		}

		tracer := otel.Tracer(TRACER_NAME)

		ctx, span := tracer.Start(ctx, info.FullMethod, trace.WithSpanKind(trace.SpanKindServer))
		resp, err := handler(ctx, req)
		span.End()

		span.SetAttributes(
			attribute.String("grpc.method", info.FullMethod),
			attribute.String("grpc.request", utils.ProtoToJSON(req)),
			attribute.String("grpc.response", utils.ProtoToJSON(resp)),
			attribute.String("server.id", host.ID),
			attribute.String("server.mac", host.MAC),
			attribute.String("server.hostname", host.Hostname),
			attribute.String("config.connection.url", config.Global.Connection.URL),
		)

		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			span.RecordError(err)
		}

		return resp, err
	}
}

func StreamTracer(host *daemon.Host) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !config.Global.Metrics {
			return handler(srv, ss)
		}

		tracer := otel.Tracer(TRACER_NAME)

		ctx := ss.Context()
		ctx, span := tracer.Start(ctx, info.FullMethod, trace.WithSpanKind(trace.SpanKindServer))
		err := handler(srv, ss)
		span.End()

		span.SetAttributes(
			attribute.String("grpc.method", info.FullMethod),
			attribute.String("server.id", host.ID),
			attribute.String("server.mac", host.MAC),
			attribute.String("server.hostname", host.Hostname),
			attribute.String("config.connection.url", config.Global.Connection.URL),
		)

		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			span.RecordError(err)
		}

		return err
	}
}
