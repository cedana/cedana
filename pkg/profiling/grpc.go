package profiling

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/cedana/cedana/pkg/keys"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const PROFILING_METADATA_KEY = "profiling-bin" // bin is required by gRPC when sending binary data

// Sets the profiler data from the context as a trailer in the response. Always: callers use it for
// the operation's stages, and show it only if they profile. Also of a call that failed, whose steps
// say how far it got.
func UnaryProfiler() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		name := filepath.Base(strings.ToLower(info.FullMethod))

		childCtx, end := StartTiming(ctx, name)
		resp, err := handler(childCtx, req)
		end()

		trailerErr := AttachTrailer(childCtx)
		if err != nil {
			return nil, err
		}
		if trailerErr != nil {
			return nil, trailerErr
		}

		return resp, nil
	}
}

// Attaches profiling data from the context as a grpc trailer.
func AttachTrailer(ctx context.Context) error {
	data, ok := ctx.Value(keys.PROFILING_CONTEXT_KEY).(*Data)
	if !ok {
		return nil
	}

	var md metadata.MD
	md, ok = metadata.FromOutgoingContext(ctx)
	if !ok {
		md = make(metadata.MD)
	}

	Finish(data)
	tree.Lock()
	encoded, err := json.Marshal(data)
	tree.Unlock()
	if err != nil {
		return err
	}

	md.Set(PROFILING_METADATA_KEY, string(encoded))

	return grpc.SetTrailer(ctx, md)
}

func FromTrailer(trailer metadata.MD) (*Data, error) {
	data, ok := trailer[PROFILING_METADATA_KEY]
	if !ok {
		return nil, nil
	}

	decoded := &Data{}
	return decoded, json.Unmarshal([]byte(data[0]), decoded)
}
