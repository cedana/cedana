package apptainer

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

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

// inspectNamespaces detects optional Apptainer namespaces (pid, ipc, uts, net, user/fakeroot)
// by comparing payloadPID's /proc/<pid>/ns/* links against shellPID's namespaces.
// Refuses CNI non-loopback --net containers.
// Returns (nil, nil) when only the mount namespace is isolated (phase-1 behavior).
func inspectNamespaces(payloadPID, shellPID uint32, rec *launchRecord) (*namespaceSpec, error) {
	spec := &namespaceSpec{}
	anyIsolated := false
	refPID := shellPID
	if refPID == 0 {
		if self := os.Getpid(); self > 0 && self <= math.MaxInt32 {
			refPID = uint32(int32(self))
		}
	}

	if ref := readNsLink(refPID, "pid"); ref != "" {
		if cur := readNsLink(payloadPID, "pid"); cur != "" && cur != ref {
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
		}
	}

	if ref := readNsLink(refPID, "uts"); ref != "" {
		if cur := readNsLink(payloadPID, "uts"); cur != "" && cur != ref {
			spec.UTS = true
			if rec != nil {
				spec.Hostname = extractHostnameArg(rec.ContainerArgs)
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
