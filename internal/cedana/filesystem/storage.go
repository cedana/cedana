package filesystem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/user"
	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"
)

// Default filesystem storage
type Storage struct{}

func (s *Storage) Open(_ context.Context, path string) (io.ReadCloser, error) {
	file, err := OpenOwned(path, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to open file: %w", err)
	}
	return file, nil
}

// OpenOwned opens a file to read, with extra flags. Where even root may not, as in a root-squashed NFS
// directory, it opens it with its owner's rights.
func OpenOwned(path string, flags int) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|flags, 0)
	if !errors.Is(err, os.ErrPermission) || os.Geteuid() != 0 {
		return file, err
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		return nil, err
	}
	owner := info.Sys().(*syscall.Stat_t)
	err = user.As(&syscall.Credential{Uid: owner.Uid, Gid: owner.Gid}, func() (err error) {
		file, err = os.OpenFile(path, os.O_RDONLY|flags, 0)
		return err
	})
	return file, err
}

func (s *Storage) Create(_ context.Context, path string) (io.WriteCloser, error) {
	// SECURITY: what is stored of a process is its user's alone to read. A checkpoint directory that users
	// write in could have a link here, for this (root) process to write through.
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, DUMP_FILE_PERMS)
	if err != nil {
		return nil, fmt.Errorf("failed to create file: %w", err)
	}
	return file, nil
}

func (s *Storage) Delete(_ context.Context, path string) error {
	// A checkpoint may be a directory (uncompressed dump), and is already gone
	// if the path does not exist
	err := os.RemoveAll(path)
	if err != nil {
		return fmt.Errorf("failed to delete file: %w", err)
	}
	return nil
}

func (s *Storage) IsDir(_ context.Context, path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("failed to stat path: %w", err)
	}
	return info.IsDir(), nil
}

func (s *Storage) ReadDir(_ context.Context, path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory: %w", err)
	}

	var files []string
	for _, entry := range entries {
		files = append(files, entry.Name())
	}
	return files, nil
}

func (s *Storage) IsRemote() bool {
	return false
}

func (s *Storage) ReadPath(_ context.Context, path string) (string, func() error, error) {
	return path, nil, nil
}

func (s *Storage) CreatePath(_ context.Context, dir, name string) (path string, cleanup func(cancel bool) error, err error) {
	// Check if the provided dir exists
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return "", nil, fmt.Errorf("dump dir does not exist: %s", dir)
	}

	return filepath.Join(dir, name), nil, nil
}

// The magics of shared filesystems that x/sys/unix has not, each from its vendor's source.
const (
	LUSTRE_SUPER_MAGIC = 0x0BD00BD0 // LL_SUPER_MAGIC, lustre_user.h
	GPFS_SUPER_MAGIC   = 0x47504653 // gpfs.h (IBM Storage Scale)
	BEEGFS_MAGIC       = 0x19830326 // FhgfsOpsSuper.h
)

// Shared filesystems known by the type they are mounted as: every FUSE filesystem has one magic,
// and WEKA publishes none.
var sharedTypes = map[string]bool{"fuse.glusterfs": true, "fuse.juicefs": true, "wekafs": true}

// Tier is the storage tier of the directory: memory for a tmpfs such as /dev/shm, NFS for a
// filesystem that machines share, whatever its kind, and otherwise local disk. One not known to be
// shared counts as local: its checkpoints restore only on the machine that wrote them.
func Tier(dir string) string {
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return cedana_io.TierLocalDisk
	}
	return tierOf(int64(fs.Type), func() string { return mountedAs(dir) })
}

func tierOf(magic int64, mountedAs func() string) string {
	switch magic {
	case unix.TMPFS_MAGIC, unix.RAMFS_MAGIC:
		return cedana_io.TierMemory
	case unix.NFS_SUPER_MAGIC, LUSTRE_SUPER_MAGIC, GPFS_SUPER_MAGIC, BEEGFS_MAGIC,
		unix.CEPH_SUPER_MAGIC, unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC:
		return cedana_io.TierNFS
	}
	if sharedTypes[mountedAs()] {
		return cedana_io.TierNFS
	}
	return cedana_io.TierLocalDisk
}

// mountedAs is the type of the filesystem the directory is on, as mount shows it ("ext4",
// "fuse.juicefs"); empty when it can't be told.
func mountedAs(dir string) string {
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return ""
	}
	mounts, err := mountinfo.GetMounts(func(m *mountinfo.Info) (skip, stop bool) {
		on := m.Major == int(unix.Major(st.Dev)) && m.Minor == int(unix.Minor(st.Dev))
		return !on, on
	})
	if err != nil || len(mounts) == 0 {
		return ""
	}
	return mounts[0].FSType
}
