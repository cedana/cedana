package metrics

import (
	"cmp"
	"context"
	"os"

	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const (
	TRACER_NAME = "cedana/daemon"

	// OPERATION_KEY is the gRPC metadata naming the cluster operation a call is for. Its span is
	// tagged OPERATION_ATTRIBUTE, which is how the spoke finds an operation's traces.
	OPERATION_KEY       = "cedana-operation"
	OPERATION_ATTRIBUTE = "operation_id"
	// OPERATION_ENV names the operation for a whole process: the cedana runtime sets it when it
	// runs `cedana restore` for a restore the spoke asked for.
	OPERATION_ENV = "CEDANA_OPERATION"

	// The same, for which of the operation's tasks (a pod's containers) the work is.
	TASK_KEY       = "cedana-task"
	TASK_ATTRIBUTE = "task"
	TASK_ENV       = "CEDANA_TASK"
)

// WithOperation names the operation the calls made with ctx are for.
func WithOperation(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, OPERATION_KEY, id)
}

// WithTask names the task of the operation the calls made with ctx are for.
func WithTask(ctx context.Context, id string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, TASK_KEY, id)
}

// UnaryOperation gives a call that names its operation a logger (log.Ctx) whose lines name it too,
// which is how the spoke finds an operation's logs.
func UnaryOperation() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return handler(WithLogger(ctx, OperationOf(ctx)...), req)
	}
}

// WithLogger gives ctx a logger (log.Ctx) whose lines have the attributes; without any, ctx is as it is.
func WithLogger(ctx context.Context, attributes ...attribute.KeyValue) context.Context {
	if len(attributes) == 0 {
		return ctx
	}
	fields := log.Ctx(ctx).With()
	for _, a := range attributes {
		fields = fields.Str(string(a.Key), a.Value.AsString())
	}
	return fields.Logger().WithContext(ctx)
}

// named is what the call under ctx names with key, or "".
func named(ctx context.Context, key string) string {
	if values := metadata.ValueFromIncomingContext(ctx, key); len(values) > 0 {
		return values[0]
	}
	return ""
}

// Operation is the operation the work under ctx is for: the one the call names, else the process's
// own (OPERATION_ENV), else "".
func Operation(ctx context.Context) string {
	return cmp.Or(named(ctx, OPERATION_KEY), os.Getenv(OPERATION_ENV))
}

// OperationOf is Operation and its task as span attributes, or none.
func OperationOf(ctx context.Context) []attribute.KeyValue {
	id := Operation(ctx)
	if id == "" {
		return nil
	}
	of := []attribute.KeyValue{attribute.String(OPERATION_ATTRIBUTE, id)}
	if task := cmp.Or(named(ctx, TASK_KEY), os.Getenv(TASK_ENV)); task != "" {
		of = append(of, attribute.String(TASK_ATTRIBUTE, task))
	}
	return of
}
