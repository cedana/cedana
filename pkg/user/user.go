// Package user is for doing things with the rights of a user, in a process that is root's.
package user

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

type key struct{}

// Caller is the user who isn't root that the request of ctx is from, whose rights it is limited to. Nil
// is root.
func Caller(ctx context.Context) *syscall.Credential {
	user, _ := ctx.Value(key{}).(*syscall.Credential)
	return user
}

// WithCaller limits what is done for ctx to the rights of the user
func WithCaller(ctx context.Context, user *syscall.Credential) context.Context {
	return context.WithValue(ctx, key{}, user)
}

// OpenFile is os.OpenFile with the rights of the user: a file that user can't open fails, and one that is
// created is that user's. For anyone but root, whose rights are that user's already, it is os.OpenFile.
func OpenFile(user *syscall.Credential, name string, flag int, perm os.FileMode) (file *os.File, err error) {
	if os.Geteuid() != 0 || user.Uid == 0 {
		return os.OpenFile(name, flag, perm)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The kernel keeps the rights to files by thread. This one ends with the goroutine, as it is never
		// unlocked, so nothing else runs with them.
		runtime.LockOSThread()
		if err = become(user); err == nil {
			file, err = os.OpenFile(name, flag, perm)
		}
	}()
	<-done
	return file, err
}

// become gives this thread the user's rights to files, and takes root's from it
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
	return nil
}

// OwnsTree returns why the user may not have what the process and its descendants hold in memory, nil if
// that is all the user's: the rule by which the kernel lets a user debug a process. Processes may change
// while it looks, unless they are stopped.
func OwnsTree(user *syscall.Credential, pid uint32) error {
	threads, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*", pid))
	if err != nil || len(threads) == 0 {
		return fmt.Errorf("process %d does not exist", pid)
	}
	for _, thread := range threads {
		if err := owns(user, thread); err != nil {
			return fmt.Errorf("process %d %w", pid, err)
		}
		children, err := os.ReadFile(thread + "/children")
		if err != nil {
			return err
		}
		for _, child := range strings.Fields(string(children)) {
			child, err := strconv.ParseUint(child, 10, 32)
			if err != nil {
				return err
			}
			if err := OwnsTree(user, uint32(child)); err != nil {
				return err
			}
		}
	}
	return nil
}

// owns is OwnsTree for the thread with that directory in /proc
func owns(user *syscall.Credential, thread string) error {
	// The kernel gives root the files of a process that may hold what its user must not see, such as one
	// that began with more rights
	var stat unix.Stat_t
	if err := unix.Stat(thread, &stat); err != nil {
		return err
	}
	if stat.Uid != user.Uid {
		return errors.New("belongs to another user, or keeps its memory from its own")
	}
	status, err := os.ReadFile(thread + "/status")
	if err != nil {
		return err
	}
	allowed := map[string][]uint32{
		"Uid:":    {user.Uid},
		"Gid:":    append([]uint32{user.Gid}, user.Groups...),
		"Groups:": append([]uint32{user.Gid}, user.Groups...),
		"CapPrm:": {0},
	}
	for line := range bytes.Lines(status) {
		fields := strings.Fields(string(line))
		if len(fields) == 0 || allowed[fields[0]] == nil {
			continue
		}
		base := 10
		if fields[0] == "CapPrm:" {
			base = 16
		}
		for _, value := range fields[1:] {
			id, err := strconv.ParseUint(value, base, 64)
			if err != nil {
				return err
			}
			if id != uint64(uint32(id)) || !slices.Contains(allowed[fields[0]], uint32(id)) {
				return fmt.Errorf("has more rights than its user (%s %s)", fields[0], strings.Join(fields[1:], " "))
			}
		}
		delete(allowed, fields[0])
	}
	if len(allowed) > 0 {
		return errors.New("does not say what rights it has")
	}
	return nil
}

// RealUID is the user who started the process
func RealUID(pid uint32) (uint32, error) {
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	for line := range bytes.Lines(status) {
		if fields := strings.Fields(string(line)); len(fields) > 1 && fields[0] == "Uid:" {
			uid, err := strconv.ParseUint(fields[1], 10, 32)
			return uint32(uid), err
		}
	}
	return 0, fmt.Errorf("process %d does not say whose it is", pid)
}
