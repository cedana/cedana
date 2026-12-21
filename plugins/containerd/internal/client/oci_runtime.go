package client

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/types"
	containerd_keys "github.com/cedana/cedana/plugins/containerd/pkg/keys"
	"github.com/containerd/containerd"
	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/oci"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const OCI_RUNTIME_PLUGIN = "oci-runtime"

// Options that run a container through cedana-oci-runtime under containerd's runc shim, which
// creates it with `cedana run/restore <runtime>` (runc or crun). The OCI runtime reads what it
// needs from the container's annotations: these, and any given.
func withOCIRuntime(opts types.Opts, runtime string, annotations map[string]string) (oci.SpecOpts, containerd.NewContainerOpts, error) {
	plugin := opts.Plugins.Get(OCI_RUNTIME_PLUGIN)
	if !plugin.IsInstalled() {
		return nil, nil, status.Errorf(codes.FailedPrecondition, "please install the %s plugin", OCI_RUNTIME_PLUGIN)
	}
	if runtime != "runc" && runtime != "crun" {
		return nil, nil, status.Errorf(codes.FailedPrecondition, "unsupported runtime %s: cedana runs containerd containers with runc or crun", runtime)
	}
	ociRuntime := plugin.BinaryPaths()[0]

	cfg := config.Global
	// NOTE: inner cedana shares the container's stdio, so would print profiling data into it, and
	// would write the daemon's profiling JSON over the daemon's own
	cfg.Profiling.Enabled, cfg.Profiling.Path = false, ""
	configJson, err := json.Marshal(cfg)
	if err != nil {
		return nil, nil, status.Errorf(codes.Internal, "failed to marshal config: %v", err)
	}
	executablePath, err := os.Executable()
	if err != nil {
		return nil, nil, status.Errorf(codes.Internal, "failed to get executable path: %v", err)
	}

	all := map[string]string{
		containerd_keys.RUNTIME_ANNOTATION:         runtime,
		containerd_keys.CONFIG_ANNOTATION:          base64.StdEncoding.EncodeToString(configJson), // For cedana-oci-runtime to call cedana with the current config
		containerd_keys.EXECUTABLE_PATH_ANNOTATION: executablePath,                                // For cedana-oci-runtime to call cedana
	}
	maps.Copy(all, annotations)

	log.Debug().Str("oci_runtime", ociRuntime).Str("runtime", runtime).Msg("using cedana OCI runtime")

	return oci.WithAnnotations(all), containerd.WithRuntime(RUNC_SHIM, &options.Options{BinaryName: ociRuntime}), nil
}

// containerd's runc shim, which runs any runc-compatible runtime binary
const RUNC_SHIM = "io.containerd.runc.v2"
