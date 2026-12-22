package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"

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

func CreateContainerForRestore(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		details := req.GetDetails().GetContainerd()

		client, ok := ctx.Value(containerd_keys.CLIENT_CONTEXT_KEY).(*containerd.Client)
		if !ok {
			return nil, status.Errorf(codes.Internal, "failed to get client from context")
		}

		var container containerd.Container
		var image containerd.Image

		image, err = client.GetImage(ctx, details.GetImage().GetName())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get image: %v", err)
		}

		specOpts := []oci.SpecOpts{
			oci.WithImageConfig(image),
			oci.WithHostNamespace(specs.NetworkNamespace),
			oci.WithHostHostsFile,
			oci.WithHostResolvconf,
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

		req.Criu.InheritFd = nil // NOTE: Ignore previously set values as they will be added again by the inner restore

		criuOptsJson, err := json.Marshal(req.Criu)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to marshal CRIU options: %v", err)
		}

		// Read runtime from dump

		runtime := client.Runtime()

		file, err := opts.DumpFs.Open(containerd_keys.DUMP_RUNTIME_KEY)
		if err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("could not open runtime file from dump, will use %s", runtime)
		} else {
			defer file.Close()
			bytes, err := io.ReadAll(file)
			if err != nil {
				log.Ctx(ctx).Warn().Err(err).Msgf("could not read runtime from dump, will use %s", runtime)
			} else {
				log.Ctx(ctx).Debug().Str("runtime", string(bytes)).Msg("read runtime from dump")
				runtime = string(bytes)
			}
		}

		// Read runtime binary from dump (set for runtimes that run under
		// another runtime's shim, e.g. crun under io.containerd.runc.v2)

		var runtimeBinary string

		file, err = opts.DumpFs.Open(containerd_keys.DUMP_RUNTIME_BINARY_KEY)
		if err == nil {
			defer file.Close()
			bytes, err := io.ReadAll(file)
			if err != nil {
				log.Ctx(ctx).Warn().Err(err).Msg("could not read runtime binary from dump, will use the runtime's default")
			} else {
				log.Ctx(ctx).Debug().Str("binary", string(bytes)).Msg("read runtime binary from dump")
				runtimeBinary = string(bytes)
			}
		}

		snapshotKey := details.ID

		file, err = opts.DumpFs.Open(containerd_keys.DUMP_SNAPSHOT_KEY)
		if err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("could not open snapshot key file from dump, will use %s", snapshotKey)
		} else {
			defer file.Close()
			bytes, err := io.ReadAll(file)
			if err != nil {
				log.Ctx(ctx).Warn().Err(err).Msgf("could not read snapshot key from dump, will use %s", snapshotKey)
			} else {
				snapshotKey = string(bytes)
				log.Ctx(ctx).Debug().Str("snapshot_key", snapshotKey).Msg("read snapshot key from dump")
			}
		}

		snapshotter := containerd.DefaultSnapshotter

		file, err = opts.DumpFs.Open(containerd_keys.DUMP_SNAPSHOTTER_KEY)
		if err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("could not open snapshotter file from dump, will use %s", snapshotter)
		} else {
			defer file.Close()
			bytes, err := io.ReadAll(file)
			if err != nil {
				log.Ctx(ctx).Warn().Err(err).Msgf("could not read snapshotter from dump, will use %s", snapshotter)
			} else {
				log.Ctx(ctx).Debug().Str("snapshotter", string(bytes)).Msg("read snapshotter from dump")
				snapshotter = string(bytes)
			}
		}

		annotations, withRuntime, err := withOCIRuntime(opts, containerd_utils.PluginForRuntimeBinary(runtime, runtimeBinary), map[string]string{
			containerd_keys.CHECKPOINT_PATH_ANNOTATION: req.Path,                                        // For cedana-oci-runtime to know this is a restore and not a run
			containerd_keys.CRIU_OPTS_ANNOTATION:       base64.StdEncoding.EncodeToString(criuOptsJson), // For cedana-oci-runtime to pass to `cedana restore <runtime>`
		})
		if err != nil {
			return nil, err
		}
		specOpts = append(specOpts, annotations)

		// Ensure the image is unpacked for the snapshotter in use
		unpacked, err := image.IsUnpacked(ctx, snapshotter)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to check if image is unpacked: %v", err)
		}
		if !unpacked {
			if err := image.Unpack(ctx, snapshotter); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to unpack image for snapshotter %s: %v", snapshotter, err)
			}
		}

		container, err = client.NewContainer(
			ctx,
			details.ID,
			containerd.WithImage(image),
			// NOTE: snapshotter must be set before the new snapshot is
			// created, else it's created in the default snapshotter
			containerd.WithSnapshotter(snapshotter),
			containerd.WithNewSnapshot(snapshotKey, image),
			containerd.WithNewSpec(specOpts...),
			withRuntime,
		)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to create container for restore: %v", err)
		}
		defer func() {
			if err != nil {
				Cleanup(context.WithoutCancel(ctx), req.Details)
			}
		}()

		log.Ctx(ctx).Debug().Str("id", container.ID()).Msg("created container for restore")

		ctx = context.WithValue(ctx, containerd_keys.CONTAINER_CONTEXT_KEY, container)

		return next(ctx, opts, resp, req)
	}
}
