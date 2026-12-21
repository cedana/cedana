package apptainer

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// namespaceSpec captures optional Apptainer namespace isolation active on the
// container payload (Phase 2b: --pid, --containall, --ipc, --uts, --net --network=none,
// --fakeroot, and unprivileged user namespaces).
type namespaceSpec struct {
	PID              bool   `json:"pid,omitempty"`
	ContainerRootPID int32  `json:"container_root_pid,omitempty"`
	IPC              bool   `json:"ipc,omitempty"`
	UTS              bool   `json:"uts,omitempty"`
	Hostname         string `json:"hostname,omitempty"`
	NetLoopback      bool   `json:"net_loopback,omitempty"`
	Fakeroot         bool   `json:"fakeroot,omitempty"`
	UserNS           bool   `json:"user_ns,omitempty"`
}

// MaskListFor returns the namespace list for cedana-nsenter in kernel-safe entry order
// (user first, mnt last). "user" is in the list only when the caller maps to UID 0 in the
// user namespace of the payload: a root-mapped --fakeroot container and a caller that has
// the UID of the job. In each other case cedana-nsenter stays in the initial user
// namespace and keeps its capabilities there.
func (n *namespaceSpec) MaskListFor(callerUID, jobUID uint32) []string {
	if n == nil {
		return []string{"mnt"}
	}
	var out []string
	if n.Fakeroot && callerUID != 0 && callerUID == jobUID {
		out = append(out, "user")
	}
	if n.NetLoopback {
		out = append(out, "net")
	}
	if n.IPC {
		out = append(out, "ipc")
	}
	if n.UTS {
		out = append(out, "uts")
	}
	if n.PID {
		out = append(out, "pid")
	}
	out = append(out, "mnt")
	return out
}

// refuseUserNamespaceOutside fails a dump of a payload in a user namespace that
// cedana-nsenter does not join. CRIU v4.3-cedana.01 cannot dump the tasks of a user
// namespace from outside it (trial of 2026-12-09). The cases are a 1-to-1 --userns map in
// each mode and --fakeroot with a root engine. The job continues.
func refuseUserNamespaceOutside(n *namespaceSpec, callerUID, jobUID uint32) error {
	if n == nil || (!n.Fakeroot && !n.UserNS) {
		return nil
	}
	if slices.Contains(n.MaskListFor(callerUID, jobUID), "user") {
		return nil
	}
	hint := "run the job without --userns"
	if n.Fakeroot {
		hint = "checkpoint --fakeroot jobs with slurm.unprivileged=true"
	}
	return status.Errorf(codes.FailedPrecondition,
		"apptainer container runs in a user namespace that the dump engine (uid %d) does not join, and CRIU cannot dump it from outside: %s",
		callerUID, hint)
}

// sysvIPCObjectsFn counts the SysV IPC objects in the IPC namespace of a PID. Overridden in tests.
var sysvIPCObjectsFn = sysvIPCObjects

// refuseSysVIPCObjects fails a dump of an --ipc container whose IPC namespace holds SysV
// semaphore sets, message queues or shared memory segments. cedana-nsenter runs criu swrk in
// that namespace, so CRIU sees it as its own and does not save its contents, and the restore
// holder starts with an empty one. When the engine cannot join the namespace to count them it
// logs a warning and continues.
func refuseSysVIPCObjects(payloadPID uint32) error {
	n, err := sysvIPCObjectsFn(payloadPID)
	if err != nil {
		log.Warn().Err(err).Uint32("pid", payloadPID).
			Msg("cannot count the SysV IPC objects of the Apptainer container's IPC namespace; CRIU does not save them")
		return nil
	}
	if n > 0 {
		return status.Errorf(codes.FailedPrecondition,
			"apptainer container (--ipc or --containall) has %d SysV IPC objects (semaphores, message queues or shared memory) that CRIU cannot save from inside its IPC namespace; run the job without --ipc to checkpoint it",
			n)
	}
	return nil
}

// sysvIPCObjects counts the entries of /proc/sysvipc/{sem,msg,shm} in the IPC namespace of
// pid. Those files show the IPC namespace of the reading thread, so the count runs on a
// thread that joins the namespace. The thread is not used again: the goroutine ends while it
// is locked, and the Go runtime then ends the thread.
func sysvIPCObjects(pid uint32) (int, error) {
	f, err := os.Open(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "ns", "ipc"))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		runtime.LockOSThread() // no unlock
		if err := unix.Setns(int(f.Fd()), unix.CLONE_NEWIPC); err != nil {
			ch <- result{err: fmt.Errorf("join the IPC namespace of pid %d: %w", pid, err)}
			return
		}
		n := 0
		for _, kind := range []string{"sem", "msg", "shm"} {
			b, err := os.ReadFile("/proc/sysvipc/" + kind)
			if err != nil {
				ch <- result{err: err}
				return
			}
			n += countSysVIPCEntries(b)
		}
		ch <- result{n: n}
	}()
	r := <-ch
	return r.n, r.err
}

// countSysVIPCEntries counts the object lines of a /proc/sysvipc file: every non-empty line
// after the header.
func countSysVIPCEntries(b []byte) int {
	n := 0
	for i, line := range strings.Split(string(b), "\n") {
		if i > 0 && strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func readNsLink(pid uint32, nsType string) string {
	if pid == 0 {
		return ""
	}
	link, err := os.Readlink(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "ns", nsType))
	if err != nil {
		return ""
	}
	return link
}

func readInnerNSpid(pid uint32) (int32, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "status"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "NSpid:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				v, err := strconv.ParseInt(fields[len(fields)-1], 10, 32)
				if err != nil {
					return 0, err
				}
				return int32(v), nil
			}
		}
	}
	return 0, fmt.Errorf("NSpid line missing in /proc/%d/status", pid)
}

// hostPIDInNamespace returns the host PID of the task whose PID is inner in the PID namespace
// of refPID: a task in that namespace (not in a namespace nested below it) with that last
// NSpid field.
func hostPIDInNamespace(refPID uint32, inner int32) (uint32, error) {
	ns := readNsLink(refPID, "pid")
	if ns == "" {
		return 0, fmt.Errorf("read the PID namespace of pid %d", refPID)
	}
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, err
	}
	for _, e := range ents {
		p, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil || p == 0 || p > math.MaxInt32 {
			continue
		}
		pid := uint32(p)
		if readNsLink(pid, "pid") != ns {
			continue
		}
		if v, err := readInnerNSpid(pid); err == nil && v == inner {
			return pid, nil
		}
	}
	return 0, fmt.Errorf("no task with pid %d in the PID namespace %s of pid %d", inner, ns, refPID)
}

func parseNetDevNonLoopback(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var nonLo []string
	sc := bufio.NewScanner(f)
	lineNum := 0
	for sc.Scan() {
		lineNum++
		if lineNum <= 2 {
			continue // header lines
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		iface, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		iface = strings.TrimSpace(iface)
		if iface != "" && iface != "lo" {
			nonLo = append(nonLo, iface)
		}
	}
	return nonLo, sc.Err()
}

func isFakerootUIDMap(pid uint32) (isFakeroot bool, err error) {
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "uid_map"))
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		inside, err1 := strconv.ParseUint(f[0], 10, 32)
		outside, err2 := strconv.ParseUint(f[1], 10, 32)
		if err1 == nil && err2 == nil && inside == 0 && outside != 0 {
			return true, nil
		}
	}
	return false, nil
}

func hasNoMountProc(rec *launchRecord) bool {
	if rec == nil {
		return false
	}
	containsProc := func(val string) bool {
		for _, tok := range strings.Split(val, ",") {
			if strings.TrimSpace(tok) == "proc" {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(rec.ContainerArgs); i++ {
		arg := rec.ContainerArgs[i]
		if arg == "--no-mount" && i+1 < len(rec.ContainerArgs) {
			if containsProc(rec.ContainerArgs[i+1]) {
				return true
			}
			i++
		} else if v, ok := strings.CutPrefix(arg, "--no-mount="); ok {
			if containsProc(v) {
				return true
			}
		}
	}
	for _, envKey := range []string{"APPTAINER_NO_MOUNT", "SINGULARITY_NO_MOUNT"} {
		if v, ok := firstEnvValue(rec.Env, envKey); ok && containsProc(v) {
			return true
		}
	}
	return false
}

func extractHostnameArg(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "--hostname" && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(args[i], "--hostname="); ok {
			return v
		}
	}
	return ""
}

// namespaceRefPID gives a live process that has the namespaces outside the container. For
// a job's own container that is the outer batch shell, the parent of starter. A restored
// payload has no shell (shellPID is 0). The parent of its holder's starter is the restore
// engine, which launched the holder from its own namespaces and waits for the restored job.
// The dump engine itself is the last fallback.
func namespaceRefPID(starterPID, shellPID uint32) uint32 {
	if shellPID != 0 {
		return shellPID
	}
	if ppid, ok := readProcPPID(starterPID); ok && ppid > 1 {
		return ppid
	}
	if self := os.Getpid(); self > 0 && self <= math.MaxInt32 {
		return uint32(int32(self))
	}
	return 0
}

// inspectNamespaces detects optional Apptainer namespaces (pid, ipc, uts, net, user/fakeroot)
// by comparing payloadPID's /proc/<pid>/ns/* links against those of refPID, a process
// outside the container (namespaceRefPID).
// Refuses CNI non-loopback --net containers.
// Returns (nil, nil) when only the mount namespace is isolated (phase-1 behavior).
func inspectNamespaces(payloadPID, refPID uint32, rec *launchRecord) (*namespaceSpec, error) {
	spec := &namespaceSpec{}
	anyIsolated := false

	if ref := readNsLink(refPID, "pid"); ref != "" {
		if cur := readNsLink(payloadPID, "pid"); cur != "" && cur != ref {
			if hasNoMountProc(rec) {
				return nil, status.Errorf(codes.FailedPrecondition,
					"apptainer --pid/--containall with --no-mount proc is not supported in Wave 1: container must have procfs mounted at /proc")
			}
			innerPID, err := readInnerNSpid(payloadPID)
			if err != nil {
				return nil, fmt.Errorf("read container NSpid for pid %d: %w", payloadPID, err)
			}
			spec.PID = true
			spec.ContainerRootPID = innerPID
			anyIsolated = true
		}
	}

	if ref := readNsLink(refPID, "ipc"); ref != "" {
		if cur := readNsLink(payloadPID, "ipc"); cur != "" && cur != ref {
			spec.IPC = true
			anyIsolated = true
			if err := refuseSysVIPCObjects(payloadPID); err != nil {
				return nil, err
			}
		}
	}

	if ref := readNsLink(refPID, "uts"); ref != "" {
		if cur := readNsLink(payloadPID, "uts"); cur != "" && cur != ref {
			spec.UTS = true
			if rec != nil {
				spec.Hostname = extractHostnameArg(rec.ContainerArgs)
				if spec.Hostname == "" {
					if v, ok := firstEnvValue(rec.Env, "APPTAINER_HOSTNAME", "SINGULARITY_HOSTNAME"); ok {
						spec.Hostname = v
					}
				}
			}
			if spec.Hostname == "" {
				// A new UTS namespace starts with the host name of the node. The engine reads
				// its own name, and it reads no path below the root of the payload.
				if h, err := os.Hostname(); err == nil {
					spec.Hostname = h
				}
			}
			anyIsolated = true
		}
	}

	if ref := readNsLink(refPID, "net"); ref != "" {
		if cur := readNsLink(payloadPID, "net"); cur != "" && cur != ref {
			netDevPath := filepath.Join(procRoot, strconv.FormatUint(uint64(payloadPID), 10), "net", "dev")
			nonLo, err := parseNetDevNonLoopback(netDevPath)
			if err != nil {
				return nil, fmt.Errorf("inspect container network interfaces (%s): %w", netDevPath, err)
			}
			if len(nonLo) > 0 {
				return nil, status.Errorf(codes.FailedPrecondition,
					"apptainer --net with non-loopback interfaces (%s) is not checkpointable; use --net --network=none or host networking",
					strings.Join(nonLo, ","))
			}
			spec.NetLoopback = true
			anyIsolated = true
		}
	}

	if ref := readNsLink(refPID, "user"); ref != "" {
		if cur := readNsLink(payloadPID, "user"); cur != "" && cur != ref {
			spec.UserNS = true
			if fk, err := isFakerootUIDMap(payloadPID); err == nil && fk {
				spec.Fakeroot = true
			}
			anyIsolated = true
		}
	}

	if !anyIsolated {
		return nil, nil
	}
	return spec, nil
}
