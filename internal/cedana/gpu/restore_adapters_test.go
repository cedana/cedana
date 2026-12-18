package gpu

import (
	"regexp"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	"github.com/cedana/cedana/pkg/keys"
)

func TestResolveGPUShmDir(t *testing.T) {
	t.Run("derives arbitrary alternate shm dir from OpenFiles", func(t *testing.T) {
		state := &daemon.ProcessState{
			GPUID: "abc123",
			Mounts: []*daemon.Mount{
				{MountPoint: keys.GPU_HOST_SHM_MOUNT_POINT},
			},
			Children: []*daemon.ProcessState{
				{
					OpenFiles: []*daemon.File{
						{Path: "/custom/runtime/shm/cedana-gpu.abc123.misc/hostmem-42"},
					},
				},
			},
		}
		if got := resolveGPUShmDir(state); got != "/custom/runtime/shm" {
			t.Fatalf("resolveGPUShmDir = %q, want /custom/runtime/shm", got)
		}
	})

	t.Run("derives direct shm segment path from OpenFiles", func(t *testing.T) {
		state := &daemon.ProcessState{
			GPUID: "abc123",
			OpenFiles: []*daemon.File{
				{Path: "/alt-shm/cedana-gpu.abc123"},
			},
		}
		if got := resolveGPUShmDir(state); got != "/alt-shm" {
			t.Fatalf("resolveGPUShmDir = %q, want /alt-shm", got)
		}
	})

	t.Run("falls back to canonical host-shm mount when OpenFiles has no shm FD", func(t *testing.T) {
		state := &daemon.ProcessState{
			GPUID: "abc123",
			Mounts: []*daemon.Mount{
				{MountPoint: "/dev/shm"},
				{MountPoint: keys.GPU_HOST_SHM_MOUNT_POINT},
			},
		}
		if got := resolveGPUShmDir(state); got != keys.GPU_HOST_SHM_MOUNT_POINT {
			t.Fatalf("resolveGPUShmDir = %q, want %q", got, keys.GPU_HOST_SHM_MOUNT_POINT)
		}
	})

	t.Run("defaults to /dev/shm", func(t *testing.T) {
		state := &daemon.ProcessState{
			GPUID:  "abc123",
			Mounts: []*daemon.Mount{{MountPoint: "/dev/shm"}},
		}
		if got := resolveGPUShmDir(state); got != "/dev/shm" {
			t.Fatalf("resolveGPUShmDir = %q, want /dev/shm", got)
		}
	})
}

func TestControllerShmFilePatterns(t *testing.T) {
	hostmemRe := regexp.MustCompile(CONTROLLER_HOSTMEM_FILE_PATTERN)
	for _, p := range []string{
		"/dev/shm/cedana-gpu.g1.misc/hostmem-123",
		keys.GPU_HOST_SHM_MOUNT_POINT + "/cedana-gpu.g1.misc/hostmem-123",
		"/custom/shm/dir/cedana-gpu.g1.misc/hostmem-123",
	} {
		m := hostmemRe.FindStringSubmatch(p)
		if len(m) != 3 || m[1] != "g1" || m[2] != "123" {
			t.Errorf("hostmemRe(%q) = %v, want [full, g1, 123]", p, m)
		}
	}

	hostregRe := regexp.MustCompile(CONTROLLER_HOSTREG_FILE_PATTERN)
	for _, p := range []string{
		"/dev/shm/cedana-gpu.g1.misc/cedana-hostreg-7-2-deadbeef",
		keys.GPU_HOST_SHM_MOUNT_POINT + "/cedana-gpu.g1.misc/cedana-hostreg-7-2-deadbeef",
		"/custom/shm/dir/cedana-gpu.g1.misc/cedana-hostreg-7-2-deadbeef",
	} {
		m := hostregRe.FindStringSubmatch(p)
		if len(m) != 4 || m[1] != "g1" || m[2] != "cedana-hostreg-7-2-deadbeef" || m[3] != "deadbeef" {
			t.Errorf("hostregRe(%q) = %v, want [full, g1, cedana-hostreg-7-2-deadbeef, deadbeef]", p, m)
		}
	}
}
