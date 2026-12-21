package logging

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A request whose caller has gone ends Canceled, whatever error its handler made of it.
func TestCancelled(t *testing.T) {
	internal := status.Error(codes.Internal, "failed CRIU dump: signal: killed")
	if err := cancelled(context.Background(), internal); status.Code(err) != codes.Internal {
		t.Errorf("a live request's error changed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := cancelled(ctx, internal)
	if status.Code(err) != codes.Canceled || status.Convert(err).Message() != "failed CRIU dump: signal: killed" {
		t.Errorf("cancelled: %v", err)
	}
	if err := cancelled(ctx, errors.New("plain")); status.Code(err) != codes.Canceled {
		t.Errorf("cancelled, not a status: %v", err)
	}
}
