package metrics

import (
	"context"
	"testing"

	"google.golang.org/grpc/metadata"
)

// A call made for an operation names it, and the daemon's spans for the call carry it.
func TestOperationMetadata(t *testing.T) {
	out, _ := metadata.FromOutgoingContext(WithOperation(context.Background(), "op-1"))
	got := OperationOf(metadata.NewIncomingContext(context.Background(), out))
	if len(got) != 1 || string(got[0].Key) != OPERATION_ATTRIBUTE || got[0].Value.AsString() != "op-1" {
		t.Errorf("attributes = %v", got)
	}
	if _, named := metadata.FromOutgoingContext(WithOperation(context.Background(), "")); named {
		t.Error("an empty operation is named")
	}
	if got := OperationOf(context.Background()); got != nil {
		t.Errorf("a call without one: %v", got)
	}
	// A process run for an operation names it without being told per call.
	t.Setenv(OPERATION_ENV, "op-2")
	if got := OperationOf(context.Background()); len(got) != 1 || got[0].Value.AsString() != "op-2" {
		t.Errorf("from the environment: %v", got)
	}
}
