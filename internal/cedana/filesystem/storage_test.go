package filesystem

import (
	"os"
	"path/filepath"
	"testing"

	cedana_io "github.com/cedana/cedana/pkg/io"
)

// A user who may write in the checkpoint directory can't have the daemon write another file.
func TestCreateFollowsNoLink(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "c1.manifest.json.tmp")
	if err := os.WriteFile(target, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Storage{}).Create(t.Context(), link); err == nil {
		t.Error("opened a file through a link")
	}
	if data, _ := os.ReadFile(target); string(data) != "mine" {
		t.Errorf("it now holds %q", data)
	}
}

func TestTier(t *testing.T) {
	for _, c := range []struct {
		what      string
		magic     int64
		mountedAs string
		want      string
	}{
		{"tmpfs", 0x01021994, "tmpfs", cedana_io.TierMemory},
		{"NFS", 0x6969, "nfs4", cedana_io.TierNFS},
		{"Lustre", 0x0BD00BD0, "lustre", cedana_io.TierNFS},
		{"GPFS", 0x47504653, "gpfs", cedana_io.TierNFS},
		{"BeeGFS", 0x19830326, "beegfs", cedana_io.TierNFS},
		{"CephFS", 0x00C36400, "ceph", cedana_io.TierNFS},
		{"SMB 1", 0xFF534D42, "cifs", cedana_io.TierNFS},
		{"SMB 2 and 3", 0xFE534D42, "cifs", cedana_io.TierNFS},
		{"WEKA", 0x1, "wekafs", cedana_io.TierNFS},
		{"JuiceFS", 0x65735546, "fuse.juicefs", cedana_io.TierNFS},
		{"GlusterFS", 0x65735546, "fuse.glusterfs", cedana_io.TierNFS},
		{"FUSE on this machine", 0x65735546, "fuse.ntfs-3g", cedana_io.TierLocalDisk},
		{"unnamed FUSE", 0x65735546, "fuse", cedana_io.TierLocalDisk},
		{"ext4", 0xEF53, "ext4", cedana_io.TierLocalDisk},
		{"XFS", 0x58465342, "xfs", cedana_io.TierLocalDisk},
		{"Btrfs", 0x9123683E, "btrfs", cedana_io.TierLocalDisk},
		{"unknown", 0x1, "", cedana_io.TierLocalDisk},
	} {
		if got := tierOf(c.magic, func() string { return c.mountedAs }); got != c.want {
			t.Errorf("%s: %s, want %s", c.what, got, c.want)
		}
	}
	if got := Tier("/dev/shm"); got != cedana_io.TierMemory {
		t.Errorf("/dev/shm: %s", got)
	}
	if got := mountedAs("/proc"); got != "proc" {
		t.Errorf("/proc is mounted as %q", got)
	}
	if got := Tier("/gone"); got != cedana_io.TierLocalDisk {
		t.Errorf("no such directory: %s", got)
	}
}
