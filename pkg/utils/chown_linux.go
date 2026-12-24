package utils

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// ChownTreeNoFollow gives path and each entry below it to uid:gid. It walks with
// directory file descriptors and follows no symbolic link in a component below path, so
// an entry that a user changes during the walk cannot send the chown out of the tree.
// For a symbolic link it changes the owner of the link.
func ChownTreeNoFollow(path string, uid, gid int) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	if err := unix.Fchown(fd, uid, gid); err != nil {
		unix.Close(fd)
		return fmt.Errorf("chown %s: %w", path, err)
	}
	return chownBelow(fd, path, uid, gid)
}

// beforeOpenSubdir runs before chownBelow opens a subdirectory. Tests replace it.
var beforeOpenSubdir = func(path string) {}

// chownBelow closes dirFD.
func chownBelow(dirFD int, name string, uid, gid int) error {
	dir := os.NewFile(uintptr(dirFD), name)
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	for _, e := range entries {
		child := filepath.Join(name, e.Name())
		if err := unix.Fchownat(dirFD, e.Name(), uid, gid, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("chown %s: %w", child, err)
		}
		if !e.IsDir() {
			continue
		}
		beforeOpenSubdir(child)
		fd, err := unix.Openat(dirFD, e.Name(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", child, err)
		}
		if err := chownBelow(fd, child, uid, gid); err != nil {
			return err
		}
	}
	return nil
}
