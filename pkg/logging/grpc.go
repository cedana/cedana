package logging

// Defines gRPC interceptors for logging

import (
	"context"
	"encoding/json"

	"github.com/rs/zerolog/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

func StreamLogger() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		log.Trace().Str("method", info.FullMethod).Msg("gRPC stream started")

		err := handler(srv, ss)

		if err != nil {
			err = cancelled(ss.Context(), err)
			logFailed(ss.Context(), "gRPC stream", info.FullMethod, err)
		} else {
			log.Trace().Str("method", info.FullMethod).Msg("gRPC stream succeeded")
		}

		return err
	}
}

// TODO NR - this needs a deep copy to properly redact
func UnaryLogger() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		resp, err := handler(ctx, req)

		if err != nil {
			err = cancelled(ctx, err)
			logFailed(ctx, "gRPC request", info.FullMethod, err)
			// The payload (a request can carry a whole pod spec) only at debug, never on the line above
			if e := log.Ctx(ctx).Debug(); e.Enabled() {
				e.Str("method", info.FullMethod).Interface("request", RedactEnv(req)).Interface("response", RedactEnv(resp)).Msg("failed gRPC request's payload")
			}
		} else if e := log.Ctx(ctx).Trace(); e.Enabled() {
			e.Str("method", info.FullMethod).Interface("response", RedactEnv(resp)).Msg("gRPC request succeeded")
		}

		return resp, err
	}
}

// cancelled is a request's error as its caller sees it: Canceled (or DeadlineExceeded) once the
// caller has gone, whatever the handler made of its context ending (e.g. CRIU killed, Internal).
func cancelled(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	code := status.FromContextError(ctx.Err()).Code()
	if status.Code(err) == code {
		return err
	}
	return status.Error(code, status.Convert(err).Message())
}

// logFailed logs a failed request: an error, unless its caller cancelled it.
func logFailed(ctx context.Context, what, method string, err error) {
	if ctx.Err() != nil {
		log.Ctx(ctx).Info().Str("method", method).Err(err).Msg(what + " cancelled")
		return
	}
	log.Ctx(ctx).Error().Str("method", method).Err(err).Msg(what + " failed")
}

// RedactEnv recursively removes Env fields for logging
func RedactEnv(v any) any {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return v // fallback to original if marshal fails
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return v
	}
	delete(m, "Env")
	return m
}
