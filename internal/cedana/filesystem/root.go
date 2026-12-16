package filesystem

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/cedana/cedana/pkg/config"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WithinRoot refuses a local checkpoint path that is not under checkpoint.root, when that
// is set: a request then cannot make the daemon write a checkpoint to, or restore one from,
// anywhere else on the host. A remote path (<scheme>://) passes.
//
// Links are followed before comparing, in the root and in as much of the path as exists.
func WithinRoot(path string) error {
	return within(config.Global.Checkpoint.Root, path)
}

func within(root, path string) error {
	if root == "" || strings.Contains(path, "://") {
		return nil
	}
	refused := status.Errorf(codes.PermissionDenied, "%s is not under the checkpoint root %s", path, root)
	if !filepath.IsAbs(path) {
		return refused
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "checkpoint root: %v", err)
	}

	// What exists of the path is resolved; the rest is yet to be made, under it
	existing, rest := filepath.Clean(path), ""
	for {
		resolved, err := filepath.EvalSymlinks(existing)
		if err == nil {
			existing = resolved
			break
		}
		if !os.IsNotExist(err) || existing == "/" {
			return refused
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = filepath.Dir(existing)
	}
	resolved := filepath.Join(existing, rest)
	if resolved != root && !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
		return refused
	}
	return nil
}
