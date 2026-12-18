package credentials

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// procRoot is /proc. Tests replace it.
var procRoot = "/proc"

const maxSeizedTasks = 65536

const (
	nsGetParent    = 0xb702 // NS_GET_PARENT, _IO(0xb7, 0x2) in linux/nsfs.h
	nsGetOwnerUID  = 0xb704 // NS_GET_OWNER_UID, _IO(0xb7, 0x4) in linux/nsfs.h
	maxUserNsDepth = 4
)

// checkSeizedTree walks root and each descendant. It has the rules of ownedTree in
// cedana-slurm without NoNewPrivs. A capability is permitted only in a user namespace
// that the job UID owns. A root job has no rule, as in ownedTree.
func checkSeizedTree(root, uid, gid uint32) error {
	if uid == 0 {
		return nil
	}
	todo := []uint32{root}
	for seen := 0; len(todo) > 0; seen++ {
		if seen >= maxSeizedTasks {
			return fmt.Errorf("more than %d tasks below pid %d", maxSeizedTasks, root)
		}
		p := todo[0]
		todo = todo[1:]
		dir := filepath.Join(procRoot, strconv.FormatUint(uint64(p), 10))
		b, err := os.ReadFile(filepath.Join(dir, "status"))
		if err != nil {
			return fmt.Errorf("pid %d: %w", p, err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			switch f[0] {
			case "Uid:", "Gid:":
				want := strconv.FormatUint(uint64(uid), 10)
				if f[0] == "Gid:" {
					want = strconv.FormatUint(uint64(gid), 10)
				}
				for _, v := range f[1:] {
					if v != want {
						return fmt.Errorf("pid %d has %s %s (the job user is %d:%d)",
							p, f[0], strings.Join(f[1:], " "), uid, gid)
					}
				}
			case "CapPrm:", "CapEff:", "CapAmb:":
				if strings.Trim(f[1], "0") != "" && !inUserNSOwnedBy(p, uid) {
					return fmt.Errorf("pid %d holds capabilities (%s %s)", p, f[0], f[1])
				}
			}
		}
		// The kernel gives the files of a task that is not dumpable to root. It does not do
		// so for the directory /proc/<pid> itself, so the owner of a file is the one to read.
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(dir, "status"), &st); err != nil || st.Uid != uid {
			return fmt.Errorf("pid %d is not dumpable", p)
		}
		kids, err := childrenOf(p)
		if err != nil {
			return fmt.Errorf("pid %d: %w", p, err)
		}
		todo = append(todo, kids...)
	}
	return nil
}

// inUserNSOwnedBy reports whether pid lives in a descendant user namespace of the engine's
// user namespace (within maxUserNsDepth hops) whose top-level child below the engine's user
// namespace is owned by uid. Capabilities there give no power in the engine's user namespace.
func inUserNSOwnedBy(pid, uid uint32) bool {
	var selfSt, targetSt syscall.Stat_t
	if err := syscall.Stat(filepath.Join(procRoot, "self", "ns", "user"), &selfSt); err != nil {
		return false
	}
	targetPath := filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "ns", "user")
	if err := syscall.Stat(targetPath, &targetSt); err != nil {
		return false
	}
	if selfSt.Dev == targetSt.Dev && selfSt.Ino == targetSt.Ino {
		return false
	}
	curFD, err := unix.Open(targetPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer func() {
		if curFD >= 0 {
			_ = unix.Close(curFD)
		}
	}()
	for range maxUserNsDepth {
		parentFD, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(curFD), nsGetParent, 0)
		if e != 0 {
			return false
		}
		var parentSt syscall.Stat_t
		if err := syscall.Fstat(int(parentFD), &parentSt); err != nil {
			_ = unix.Close(int(parentFD))
			return false
		}
		if parentSt.Dev == selfSt.Dev && parentSt.Ino == selfSt.Ino {
			_ = unix.Close(int(parentFD))
			var owner uint32
			if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(curFD), nsGetOwnerUID, uintptr(unsafe.Pointer(&owner))); e != 0 {
				return false
			}
			return owner == uid
		}
		_ = unix.Close(curFD)
		curFD = int(parentFD)
	}
	return false
}

// childrenOf reads each /proc/<pid>/task/<tid>/children file.
func childrenOf(pid uint32) ([]uint32, error) {
	files, err := filepath.Glob(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "task", "*", "children"))
	if err != nil {
		return nil, err
	}
	var out []uint32
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			if os.IsNotExist(err) {
				continue // the thread ended
			}
			return nil, err
		}
		for _, v := range strings.Fields(string(b)) {
			n, err := strconv.ParseUint(v, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("children of pid %d: %w", pid, err)
			}
			out = append(out, uint32(n))
		}
	}
	return out, nil
}
