package filesystem

import (
	"context"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/types"
	containerd_keys "github.com/cedana/cedana/plugins/containerd/pkg/keys"
	"github.com/containerd/containerd"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func DumpImageName(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		if req.Action != daemon.DumpAction_DUMP || opts.DumpFs == nil {
			return next(ctx, opts, resp, req)
		}

		container, ok := ctx.Value(containerd_keys.CONTAINER_CONTEXT_KEY).(containerd.Container)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get container from context")
		}
		image, err := container.Image(ctx)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get image from container: %v", err)
		}

		file, err := opts.DumpFs.Create(containerd_keys.DUMP_IMAGE_NAME_KEY)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create dump image name file: %v", err)
		}
		defer file.Close()
		_, err = file.WriteString(image.Name())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to write dump image name file: %v", err)
		}
		log.Ctx(ctx).Debug().Str("image", image.Name()).Str("container", container.ID()).Msg("wrote dump image name")

		return next(ctx, opts, resp, req)
	}
}

func DumpSnapshotter(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		if req.Action != daemon.DumpAction_DUMP || opts.DumpFs == nil {
			return next(ctx, opts, resp, req)
		}

		container, ok := ctx.Value(containerd_keys.CONTAINER_CONTEXT_KEY).(containerd.Container)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get container from context")
		}
		info, err := container.Info(ctx)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get container info: %v", err)
		}

		snapshotKey, err := opts.DumpFs.Create(containerd_keys.DUMP_SNAPSHOT_KEY)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create dump snapshot key file: %v", err)
		}
		defer snapshotKey.Close()
		_, err = snapshotKey.WriteString(info.SnapshotKey)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to write dump snapshot key file: %v", err)
		}
		log.Ctx(ctx).Debug().Str("snapshot_key", info.SnapshotKey).Str("container", container.ID()).Msg("wrote dump snapshot key")

		snapshotter, err := opts.DumpFs.Create(containerd_keys.DUMP_SNAPSHOTTER_KEY)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create dump snapshotter file: %v", err)
		}
		defer snapshotter.Close()
		_, err = snapshotter.WriteString(info.Snapshotter)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to write dump snapshotter file: %v", err)
		}
		log.Ctx(ctx).Debug().Str("snapshotter", info.Snapshotter).Str("container", container.ID()).Msg("wrote dump snapshotter")

		return next(ctx, opts, resp, req)
	}
}
