package utils

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	BYTE = 1.0 << (10 * iota)
	KIBIBYTE
	MEBIBYTE
	GIBIBYTE
)

func ListFilesInDir(dir string) ([]string, error) {
	var files []string

	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return fmt.Errorf("filepath.Walk() failed: %s", err)
		}
		if !info.IsDir() {
			files = append(files, path)
		}
		return nil
	})

	return files, err
}

func Kibibytes(bytes int64) int64 {
	return bytes / 1024
}

func Mebibytes(bytes int64) int64 {
	return bytes / 1024 / 1024
}

func Gibibytes(bytes int64) int64 {
	return bytes / 1024 / 1024 / 1024
}

// SizeFromPath returns the size of the file or directory at the provided path.
func SizeFromPath(path string) int64 {
	var size int64
	err := filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			size += info.Size()
		}
		return err
	})
	if err != nil {
		return 0
	}
	return size
}

func SizeStr(bytes int64) string {
	if bytes <= 0 {
		return ""
	}
	unit := ""
	value := float64(bytes)

	switch {
	case bytes >= GIBIBYTE:
		unit = "GiB"
		value = value / GIBIBYTE
	case bytes >= MEBIBYTE:
		unit = "MiB"
		value = value / MEBIBYTE
	case bytes >= KIBIBYTE:
		unit = "KiB"
		value = value / KIBIBYTE
	case bytes >= BYTE:
		unit = "bytes"
	case bytes == 0:
		return "0"
	}

	stringValue := strings.TrimSuffix(
		fmt.Sprintf("%.0f", value), ".00",
	)

	return fmt.Sprintf("%s %s", stringValue, unit)
}

func CopyFile(src, dest string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("Could not open source file: %s", err)
	}
	defer srcFile.Close()

	destFile, err := os.Create(dest)
	if err != nil {
		return fmt.Errorf("Could not create destination file: %s", err)
	}
	defer destFile.Close()

	// Set the file permissions to the source file's permissions
	if srcFileInfo, err := os.Stat(src); err == nil {
		err = destFile.Chmod(srcFileInfo.Mode())
		if err != nil {
			return fmt.Errorf("Could not set destination file permissions: %s", err)
		}
	} else {
		return fmt.Errorf("Could not get source file info: %s", err)
	}

	_, err = io.Copy(destFile, srcFile)
	if err != nil {
		return fmt.Errorf("Could not copy file contents: %s", err)
	}

	return nil
}

func PathExists(path string) bool {
	_, err := os.Stat(path)
	return !os.IsNotExist(err)
}

func WaitForFile[T any](ctx context.Context, path string, timeout <-chan T) ([]byte, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			if PathExists(path) {
				return os.ReadFile(path)
			}
		case <-timeout:
			// It may have appeared since the last tick, e.g. a pid file written right before
			// its writer exits (what timeout often is)
			if PathExists(path) {
				return os.ReadFile(path)
			}
			return nil, fmt.Errorf("timed out waiting for %s", path)
		}
	}
}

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

func ChownAll(path string, uid, gid int) error {
	return filepath.Walk(path, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return fmt.Errorf("filepath.Walk() failed: %s", err)
		}
		return os.Chown(path, uid, gid)
	})
}
