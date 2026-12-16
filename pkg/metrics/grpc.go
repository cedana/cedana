package metrics

import (
	"context"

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

// operationOf is the operation a call names, if any.
func operationOf(ctx context.Context) []attribute.KeyValue {
	if ids := metadata.ValueFromIncomingContext(ctx, OPERATION_KEY); len(ids) > 0 && ids[0] != "" {
		return []attribute.KeyValue{attribute.String(OPERATION_ATTRIBUTE, ids[0])}
	}
	return nil
}

func UnaryTracer(host *daemon.Host) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !config.Global.Metrics {
			return handler(ctx, req)
		}

		tracer := otel.Tracer(TRACER_NAME)

		ctx, span := tracer.Start(ctx, info.FullMethod, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(operationOf(ctx)...))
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
		_, span := tracer.Start(ctx, info.FullMethod, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(operationOf(ctx)...))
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
