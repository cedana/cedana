package tpu

// Defines what the TPU adapters do outside this process: enter the mount namespace and the
// cgroup of a container, start the PJRT worker there, mount a host directory into it, and talk
// to the worker. Tests replace the Host with a fake worker.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cedana/cedana/pkg/cgroups"
	"github.com/cedana/cedana/pkg/pjrt"
	"golang.org/x/sys/unix"
)

type Host interface {
	Start(pid uint32, cmd *exec.Cmd) error                                        // starts cmd in the mount namespace and the cgroup of pid
	Mount(pid uint32, dir, target string) (unmount func() error, err error)       // host dir at target, in the namespace of pid
	Checkpoint(ctx context.Context, pid uint32, dir, mode string) (string, error) // sends `checkpoint <dir> <mode>`, returns the reply
	Attach(ctx context.Context, pid uint32) (string, error)                       // sends `attach`, returns the reply
	Find(pid uint32) (int, error)                                                 // PID of the worker in the namespace of pid, 0 if none
	Environ(pid uint32) ([]string, error)                                         // environment of pid
	Alive(pid int) bool                                                           // pid runs and is not a zombie
	Frozen(pid uint32) bool                                                       // the cgroup of pid is frozen
}

type linuxHost struct{}

// hostPath is the path of a file of the container with PID pid, as the host sees it
func hostPath(pid uint32, path string) string { return fmt.Sprintf("/proc/%d/root%s", pid, path) }

// inNamespace runs fn on a new OS thread in the mount namespace and the root of pid
func inNamespace(pid uint32, fn func() error) error {
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with this goroutine
		errc <- func() error {
			ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/mnt", pid))
			if err != nil {
				return fmt.Errorf("open mount namespace of PID %d: %w", pid, err)
			}
			defer ns.Close()
			root, err := os.Open(hostPath(pid, "/"))
			if err != nil {
				return fmt.Errorf("open root of PID %d: %w", pid, err)
			}
			defer root.Close()
			if err := unix.Unshare(unix.CLONE_FS); err != nil { // else setns(CLONE_NEWNS) gives EINVAL
				return fmt.Errorf("unshare CLONE_FS: %w", err)
			}
			if err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWNS); err != nil {
				return fmt.Errorf("setns to the mount namespace of PID %d: %w", pid, err)
			}
			if err := unix.Fchdir(int(root.Fd())); err != nil {
				return fmt.Errorf("fchdir to the root of PID %d: %w", pid, err)
			}
			if err := unix.Chroot("."); err != nil {
				return fmt.Errorf("chroot to the root of PID %d: %w", pid, err)
			}
			return fn()
		}()
	}()
	return <-errc
}

// Start starts cmd in the namespace, the root and the cgroup of pid. Go forks from the calling
// thread, and clone3 with CLONE_INTO_CGROUP puts the child in the cgroup before it runs.
func (linuxHost) Start(pid uint32, cmd *exec.Cmd) error {
	dir, err := cgroupDir(pid)
	if err != nil {
		return err
	}
	cgroup, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open the cgroup of PID %d: %w", pid, err)
	}
	defer cgroup.Close() // the child has it by then
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD, cmd.SysProcAttr.CgroupFD = true, int(cgroup.Fd())
	return inNamespace(pid, cmd.Start)
}

// cgroupDir is the host path of the cgroup v2 of pid. clone3 places a child only in cgroup v2.
func cgroupDir(pid uint32) (string, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(cgroups.MOUNT, &fs); err != nil || fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return "", fmt.Errorf("TPU support needs cgroup v2 at %s", cgroups.MOUNT)
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "", fmt.Errorf("read the cgroup of PID %d: %w", pid, err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return filepath.Join(cgroups.MOUNT, path), nil
		}
	}
	return "", fmt.Errorf("PID %d has no cgroup v2", pid)
}

func (linuxHost) Frozen(pid uint32) bool { return cgroups.Frozen(pid) }

func (linuxHost) Mount(pid uint32, dir, target string) (func() error, error) {
	tree, err := unix.OpenTree(unix.AT_FDCWD, dir, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_RECURSIVE)
	if err != nil {
		return nil, fmt.Errorf("open_tree %s: %w", dir, err)
	}
	defer unix.Close(tree)
	point := hostPath(pid, target)
	if err := os.Mkdir(point, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create mount point %s: %w", point, err)
	}
	err = inNamespace(pid, func() error { return unix.MoveMount(tree, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH) })
	if err != nil {
		os.Remove(point)
		return nil, fmt.Errorf("move_mount %s to %s of PID %d: %w", dir, target, pid, err)
	}
	return func() error {
		err := inNamespace(pid, func() error { return unix.Unmount(target, unix.MNT_DETACH) })
		return errors.Join(err, os.Remove(point))
	}, nil
}

// control sends 1 line to the control socket of the worker of pid and returns the reply line
func control(ctx context.Context, pid uint32, line string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", hostPath(pid, pjrt.CONTROL_PATH))
	if err != nil {
		return "", fmt.Errorf("connect to the control socket of the worker: %w", err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline) // a checkpoint replies after the freeze, the drain and the write
	if _, err := io.WriteString(conn, line+"\n"); err != nil {
		return "", fmt.Errorf("send %q to the worker: %w", line, err)
	}
	reply, err := bufio.NewReader(io.LimitReader(conn, 4096)).ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("read the reply of the worker to %q: %w", line, err)
	}
	return strings.TrimSpace(reply), nil
}

func (linuxHost) Checkpoint(ctx context.Context, pid uint32, dir, mode string) (string, error) {
	reply, err := control(ctx, pid, "checkpoint "+dir+" "+mode, CHECKPOINT_TIMEOUT)
	if err == nil && mode == MODE_EXIT && strings.HasPrefix(reply, "ok") {
		os.Remove(hostPath(pid, pjrt.SOCKET_PATH)) // the worker exits now
		os.Remove(hostPath(pid, pjrt.CONTROL_PATH))
	}
	return reply, err
}

func (linuxHost) Attach(ctx context.Context, pid uint32) (string, error) {
	return control(ctx, pid, "attach", ATTACH_TIMEOUT)
}

func (linuxHost) Find(pid uint32) (int, error) {
	ns, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/mnt", pid))
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		n, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil || uint32(n) == pid {
			continue
		}
		p := int(n)
		exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", p))
		if err != nil || !strings.HasPrefix(filepath.Base(exe), filepath.Base(pjrt.WORKER_PATH)) {
			continue
		}
		if other, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/mnt", p)); err == nil && other == ns {
			return p, nil
		}
	}
	return 0, nil
}

func (linuxHost) Environ(pid uint32) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimRight(string(data), "\x00"), "\x00"), nil
}

func (linuxHost) Alive(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(stat, ')') // the state follows the command name, which can hold spaces
	return i < 0 || i+2 >= len(stat) || stat[i+2] != 'Z'
}
