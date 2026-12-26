package signing

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// RootOnly reports whether only root can change the file or directory at path, or put
// another in its place: root owns it and every directory above it, and none is writable by
// others (a sticky directory above it, like /tmp, is fine). A process that is not root
// (a dump or restore without the daemon) counts its own user as it does root: what that
// user can change, it can change in the process as well.
func RootOnly(path string) bool {
	path, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	for sticky := false; ; path, sticky = filepath.Dir(path), true {
		info, err := os.Lstat(path)
		if err != nil || sticky && !info.IsDir() || !rootOnly(info, sticky) {
			return false
		}
		if path == "/" {
			return true
		}
	}
}

func rootOnly(info fs.FileInfo, sticky bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	writable := info.Mode().Perm()&0o022 != 0 && info.Mode()&fs.ModeSymlink == 0
	return ok && OwnUser(stat.Uid) && (!writable || sticky && info.Mode()&fs.ModeSticky != 0)
}

// OwnUser reports whether uid is root or the user this process runs as
func OwnUser(uid uint32) bool {
	return uid == 0 || uid == uint32(os.Geteuid())
}
