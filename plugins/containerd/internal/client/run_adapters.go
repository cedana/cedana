package client

import (
	"context"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/pkg/utils"
	containerd_keys "github.com/cedana/cedana/plugins/containerd/pkg/keys"
	containerd_utils "github.com/cedana/cedana/plugins/containerd/pkg/utils"
	"github.com/containerd/containerd"
	"github.com/containerd/containerd/contrib/nvidia"
	"github.com/containerd/containerd/oci"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const waitForManageUpcomingTimeout = 2 * time.Minute

func CreateContainer(next types.Run) types.Run {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RunResp, req *daemon.RunReq) (code func() <-chan int, err error) {
		details := req.GetDetails().GetContainerd()

		client, ok := ctx.Value(containerd_keys.CLIENT_CONTEXT_KEY).(*containerd.Client)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get client from context")
		}

		var container containerd.Container
		var image containerd.Image

		switch req.Action {
		case daemon.RunAction_START_NEW:

			image, err = client.GetImage(ctx, details.GetImage().GetName())
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to get image: %v", err)
			}

			// Ensure the image is unpacked for the snapshotter in use
			var unpacked bool // here and below not with :=, or what is deferred would not see that next failed
			if unpacked, err = image.IsUnpacked(ctx, details.Snapshotter); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to check if image is unpacked: %v", err)
			}
			if !unpacked {
				if err := image.Unpack(ctx, details.Snapshotter); err != nil {
					return nil, status.Errorf(codes.Internal, "failed to unpack image for snapshotter %s: %v", details.Snapshotter, err)
				}
			}

			specOpts := []oci.SpecOpts{
				oci.WithImageConfig(image),
				oci.WithHostNamespace(specs.NetworkNamespace),
				oci.WithHostHostsFile,
				oci.WithHostResolvconf,
			}

			if len(details.Args) > 0 {
				specOpts = append(specOpts, oci.WithProcessArgs(details.Args...))
			}

			if len(details.GPUs) > 0 {
				specOpts = append(
					specOpts,
					nvidia.WithGPUs(
						nvidia.WithDevices(utils.Int32ToIntSlice(details.GPUs)...),
						nvidia.WithAllCapabilities,
					),
				)
			}

			var annotations oci.SpecOpts
			var withRuntime containerd.NewContainerOpts
			if annotations, withRuntime, err = withOCIRuntime(opts, containerd_utils.PluginForRuntime(client.Runtime()), nil); err != nil {
				return nil, err
			}
			specOpts = append(specOpts, annotations)

			container, err = client.NewContainer(
				ctx,
				details.ID,
				containerd.WithImage(image),
				// NOTE: snapshotter must be set before the new snapshot is
				// created, else it's created in the default snapshotter
				containerd.WithSnapshotter(details.Snapshotter),
				containerd.WithNewSnapshot(details.ID, image),
				containerd.WithNewSpec(specOpts...),
				withRuntime,
			)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to create container for run: %v", err)
			}
			defer func() {
				if err != nil {
					Cleanup(context.WithoutCancel(ctx), req.Details)
				}
			}()

			log.Ctx(ctx).Debug().Str("id", container.ID()).Msg("created container for run")

		case daemon.RunAction_MANAGE_EXISTING:

			container, err = client.LoadContainer(ctx, details.ID)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to load container: %v", err)
			}

		case daemon.RunAction_MANAGE_UPCOMING:
			timeout := time.After(waitForManageUpcomingTimeout)
		loop:
			for {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-opts.Lifetime.Done():
					return nil, opts.Lifetime.Err()
				case <-time.After(500 * time.Millisecond):
					container, err = client.LoadContainer(ctx, details.ID)
					if err == nil {
						break loop
					}
					log.Ctx(ctx).Trace().Str("id", details.ID).Msg("waiting for upcoming container to start managing")
				case <-timeout:
					return nil, status.Errorf(codes.DeadlineExceeded, "timed out waiting for upcoming container %s", details.ID)
				}
			}
		}

		ctx = context.WithValue(ctx, containerd_keys.CONTAINER_CONTEXT_KEY, container)

		return next(ctx, opts, resp, req)
	}
}
