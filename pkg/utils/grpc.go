package utils

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/cedana/cedana/pkg/style"
	"github.com/mdlayher/vsock"
	"google.golang.org/grpc/status"
)

// grpcError is a gRPC error with a message for people. It still has the status it was made of, for
// status.Code.
type grpcError struct {
	message string
	error
}

func (e *grpcError) Error() string { return e.message }
func (e *grpcError) Unwrap() error { return e.error }

// GRPCError is err as "<code>: <message>", with extra after it if given.
func GRPCError(err error, extra ...string) error {
	return grpcMessage(err, true, fmt.Sprint, extra)
}

// GRPCErrorShort is GRPCError without the message.
func GRPCErrorShort(err error, extra ...string) error {
	return grpcMessage(err, false, fmt.Sprint, extra)
}

// GRPCErrorColored is GRPCError with the code in color, for a terminal.
func GRPCErrorColored(err error, extra ...string) error {
	return grpcMessage(err, true, style.NegativeColors.Sprint, extra)
}

func grpcMessage(err error, message bool, code func(...any) string, extra []string) error {
	st, ok := status.FromError(err)
	if err == nil || !ok {
		return err
	}
	parts := []string{code(st.Code().String())}
	if message {
		parts = append(parts, st.Message())
	}
	if len(extra) > 0 {
		if e := strings.TrimSpace(extra[0]); e != "" {
			parts = append(parts, e)
		}
	}
	return &grpcError{strings.Join(parts, ": "), err}
}

func VSOCKDialer(contextId uint32, port uint32) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, addr string) (net.Conn, error) {
		return vsock.Dial(contextId, port, nil)
	}
}
