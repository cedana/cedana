package metrics

import (
	"context"
	"testing"

	"google.golang.org/grpc/metadata"
)

// A call made for an operation names it, and the daemon's span for the call carries it.
func TestOperationMetadata(t *testing.T) {
	out, _ := metadata.FromOutgoingContext(WithOperation(context.Background(), "op-1"))
	got := operationOf(metadata.NewIncomingContext(context.Background(), out))
	if len(got) != 1 || string(got[0].Key) != OPERATION_ATTRIBUTE || got[0].Value.AsString() != "op-1" {
		t.Errorf("attributes = %v", got)
	}
	if _, named := metadata.FromOutgoingContext(WithOperation(context.Background(), "")); named {
		t.Error("an empty operation is named")
	}
	if got := operationOf(context.Background()); got != nil {
		t.Errorf("a call without one: %v", got)
	}
}
