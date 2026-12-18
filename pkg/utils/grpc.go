package utils

import (
	"fmt"
	"net"
	"strings"

	"github.com/cedana/cedana/pkg/style"
	"github.com/mdlayher/vsock"
	"golang.org/x/net/context"
	"google.golang.org/grpc/status"
)

func GRPCError(err error, extra ...string) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	var extraStr string
	if len(extra) > 0 {
		extraStr = strings.TrimSpace(extra[0])
	}

	if ok {
		if extraStr != "" {
			return fmt.Errorf(
				"%s: %s: %s",
				st.Code().String(),
				st.Message(),
				strings.TrimSpace(extra[0]),
			)
		} else {
			return fmt.Errorf(
				"%s: %s",
				st.Code().String(),
				st.Message(),
			)
		}
	}
	return err
}

func GRPCErrorShort(err error, extra ...string) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	var extraStr string
	if len(extra) > 0 {
		extraStr = strings.TrimSpace(extra[0])
	}
	if ok {
		if extraStr != "" {
			return fmt.Errorf(
				"%s: %s",
				st.Code().String(),
				strings.TrimSpace(extra[0]),
			)
		} else {
			return fmt.Errorf("%s", st.Code().String())
		}
	}
	return err
}

func GRPCErrorColored(err error, extra ...string) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	var extraStr string
	if len(extra) > 0 {
		extraStr = strings.TrimSpace(extra[0])
	}

	if ok {
		if extraStr != "" {
			return fmt.Errorf(
				"%s: %s: %s",
				style.NegativeColors.Sprint(st.Code().String()),
				st.Message(),
				strings.TrimSpace(extra[0]),
			)
		} else {
			return fmt.Errorf(
				"%s: %s",
				style.NegativeColors.Sprint(st.Code().String()),
				st.Message(),
			)
		}
	}
	return err
}

func VSOCKDialer(contextId uint32, port uint32) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, addr string) (net.Conn, error) {
		return vsock.Dial(contextId, port, nil)
	}
}
