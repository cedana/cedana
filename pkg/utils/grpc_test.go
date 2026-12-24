package utils

import (
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGRPCError(t *testing.T) {
	err := status.Error(codes.NotFound, "no job x")
	for _, c := range []struct {
		got  error
		want string
	}{
		{GRPCError(err), "NotFound: no job x"},
		{GRPCError(err, " stderr\n"), "NotFound: no job x: stderr"},
		{GRPCErrorShort(err), "NotFound"},
		{GRPCErrorShort(err, "stderr"), "NotFound: stderr"},
		{GRPCErrorShort(err, " "), "NotFound"},
		{GRPCError(errors.New("plain")), "plain"},
	} {
		if c.got.Error() != c.want {
			t.Errorf("%q, want %q", c.got, c.want)
		}
	}
	if code := status.Code(GRPCErrorColored(err)); code != codes.NotFound {
		t.Errorf("the code of a colored error is %s", code)
	}
	if GRPCErrorColored(nil) != nil {
		t.Error("no error is one")
	}
}
