package gpu

import (
	"regexp"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/keys"
	"github.com/cedana/cedana/pkg/utils"
)

// resolveGPUShmDir determines the directory containing cedana-gpu.<GPUID> inside the
// dumped process's mount namespace:
//  1. Directory prefix of any open file matching <dir>/cedana-gpu.<GPUID>[.misc/...]
//  2. Canonical alternate host-shm mount (keys.GPU_HOST_SHM_MOUNT_POINT) if mounted
//     (covers mmap-only shm segments when no open FD exists under the shm dir)
//  3. Default /dev/shm.
func resolveGPUShmDir(state *daemon.ProcessState) string {
	if state != nil && state.GPUID != "" {
		pat := regexp.MustCompile(`^(/[^/].*)/cedana-gpu\.` + regexp.QuoteMeta(state.GPUID) + `(?:$|\.misc/)`)
		var fromOpen string
		utils.WalkTree(state, "OpenFiles", "Children", func(f *daemon.File) bool {
			if m := pat.FindStringSubmatch(f.Path); len(m) == 2 {
				fromOpen = m[1]
				return false
			}
			return true
		})
		if fromOpen != "" {
			return fromOpen
		}
	}
	if state != nil {
		var fromMount string
		utils.WalkTree(state, "Mounts", "Children", func(m *daemon.Mount) bool {
			if m.MountPoint == keys.GPU_HOST_SHM_MOUNT_POINT {
				fromMount = m.MountPoint
				return false
			}
			return true
		})
		if fromMount != "" {
			return fromMount
		}
	}
	return "/dev/shm"
}
