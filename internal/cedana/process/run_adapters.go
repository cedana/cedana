package process

import (
	"context"
	"fmt"
	"os"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/types"
	"github.com/rs/zerolog/log"
)

// Adapter that writes PID to a file after the next handler is called.
func WritePIDFile(next types.Run) types.Run {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
		code, err = next(ctx, opts, resp, req)
		if err != nil {
			return code, err
		}

		if req.PidFile != "" {
			if err := os.WriteFile(req.PidFile, fmt.Append(nil, resp.PID), 0o644); err != nil {
				log.Ctx(ctx).Warn().Err(err).Msg("failed to write the PID file")
				resp.Messages = append(resp.Messages, fmt.Sprintf("Failed to write the PID file: %v", err))
			}
		}

		// Do not fail the request if we cannot write the PID file

		return code, nil
	}
}
