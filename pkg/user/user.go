// Package user is for doing things with the rights of a user, in a process that is root's.
package user

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// OwnsTree returns why the user may not have what the process and its descendants hold in memory, nil if
// the kernel lets that user read all of it. Processes may change while it looks, unless they are stopped.
func OwnsTree(user *syscall.Credential, pid uint32) error {
	return As(user, func() error { return readable(fmt.Sprint(pid)) })
}

func readable(pid string) error {
	threads, err := filepath.Glob("/proc/" + pid + "/task/*")
	if err != nil || len(threads) == 0 {
		return fmt.Errorf("process %s does not exist", pid)
	}
	for _, thread := range threads {
		// The kernel shows this to who may read the memory. Of a zombie, too, which has none
		if _, err := os.Readlink(thread + "/ns/pid"); err != nil {
			return fmt.Errorf("process %s is not all its user's: %w", pid, err)
		}
		children, err := os.ReadFile(thread + "/children")
		if err != nil {
			return err
		}
		for _, child := range strings.Fields(string(children)) {
			if err := readable(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// As does something with the user's rights to files and processes, and none of root's
func As(user *syscall.Credential, do func() error) (err error) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The kernel keeps rights by thread. This one ends with the goroutine, as it is never unlocked, so
		// nothing else runs with them.
		runtime.LockOSThread()
		if err = become(user); err == nil {
			err = do()
		}
	}()
	<-done
	return err
}

// become gives this thread the user's rights, and takes root's from it
func become(user *syscall.Credential) error {
	groups := append([]uint32{user.Gid}, user.Groups...)
	if _, _, errno := unix.RawSyscall(unix.SYS_SETGROUPS, uintptr(len(groups)), uintptr(unsafe.Pointer(&groups[0])), 0); errno != 0 {
		return fmt.Errorf("setgroups: %w", errno)
	}
	unix.RawSyscall(unix.SYS_SETFSGID, uintptr(user.Gid), 0, 0)
	unix.RawSyscall(unix.SYS_SETFSUID, uintptr(user.Uid), 0, 0)
	// Neither says whether it worked, but both return what was set before
	gid, _, _ := unix.RawSyscall(unix.SYS_SETFSGID, ^uintptr(0), 0, 0)
	uid, _, _ := unix.RawSyscall(unix.SYS_SETFSUID, ^uintptr(0), 0, 0)
	if uint32(uid) != user.Uid || uint32(gid) != user.Gid {
		return errors.New("failed to take on the user's rights")
	}
	none := [2]unix.CapUserData{}
	return unix.Capset(&unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}, &none[0])
}
