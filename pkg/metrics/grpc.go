package metrics

import (
	"context"
	"os"

	"go.opentelemetry.io/otel/attribute"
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
