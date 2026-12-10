// Package credentials holds the credential rules of the SLURM plugin for a dump engine that
// runs as root: what the engine may read or write on behalf of the job user.
package credentials

import (
	"fmt"
	"runtime"
	"unsafe"

	"github.com/cedana/cedana/pkg/utils"
	"golang.org/x/sys/unix"
)

// RunAsJobUser runs fn on an OS thread that has the file-system UID, GID, and groups of
// the job. A root engine uses it for 2 calls of the Apptainer dump adapter: InspectOverlay,
// which reads paths of the launch record, and DumpUpperDir, which reads the upper directory
// and writes the rw-layer files. The goroutine does not unlock the thread, so
// the Go runtime ends the thread and no other goroutine gets the changed credentials.
// fn must not start a goroutine: a new goroutine runs with the credentials of root.
// An engine that is not root has the credentials of the job, and fn runs directly.
func RunAsJobUser(uid, gid uint32, groups []uint32, fn func() error) error {
	if !utils.IsRootUser() || uid == 0 {
		return fn()
	}
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // No unlock: the thread ends with the goroutine.
		if err := setThreadFsCreds(uid, gid, groups); err != nil {
			done <- err
			return
		}
		done <- fn()
	}()
	return <-done
}

// setThreadFsCreds uses raw system calls, which change the calling thread only.
// syscall.Setgroups and syscall.Setuid change each thread of the process.
func setThreadFsCreds(uid, gid uint32, groups []uint32) error {
	if len(groups) == 0 {
		groups = []uint32{gid}
	}
	if _, _, e := unix.RawSyscall(unix.SYS_SETGROUPS, uintptr(len(groups)),
		uintptr(unsafe.Pointer(&groups[0])), 0); e != 0 {
		return fmt.Errorf("setgroups: %w", e)
	}
	unix.RawSyscall(unix.SYS_SETFSGID, uintptr(gid), 0, 0)
	unix.RawSyscall(unix.SYS_SETFSUID, uintptr(uid), 0, 0)
	// setfsuid and setfsgid return the value before the call and no error. A call with
	// -1 changes nothing and returns the value that is in effect.
	curGID, _, _ := unix.RawSyscall(unix.SYS_SETFSGID, ^uintptr(0), 0, 0)
	curUID, _, _ := unix.RawSyscall(unix.SYS_SETFSUID, ^uintptr(0), 0, 0)
	if uint32(curUID) != uid || uint32(curGID) != gid {
		return fmt.Errorf("file-system credentials are %d:%d, want %d:%d", curUID, curGID, uid, gid)
	}
	return nil
}
