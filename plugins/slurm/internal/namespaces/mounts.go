package namespaces

// Recognizes the directories SLURM's namespace plugin gives the job.
//
// job_container/tmpfs gives the job a mount namespace with its own /tmp and
// /dev/shm. Both go away with the job, so the dump carries their files (CED-2532).

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
)

// The node's mounts. Any user can read them.
const initMountinfo = "/proc/1/mountinfo"

// The one filesystem type that goes away with its mount namespace
const disposableFSType = "tmpfs"

type mount struct {
	ID         int
	Device     string // major:minor. Unique to each instance of a virtual filesystem like tmpfs
	Root       string
	Mountpoint string
	FSType     string
	Source     string
}

// scratchViewSource is the source name cedana-slurm's SPANK plugin gives the tmpfs it mounts over the
// parent of a job's scratch directory (its VIEW_SOURCE), for a job that may be restored from
// another: the job's view of that parent. The two must stay the same.
const scratchViewSource = "cedana-scratch"

// isScratchView tells whether m is the job's view of the parent of its scratch directory. It's
// Cedana's, not the job's, so it is never one of the job's private mounts.
func (m mount) isScratchView() bool {
	return m.FSType == disposableFSType && m.Source == scratchViewSource
}

// PrivateMount is a directory of the job's own, mounted into its namespace by SLURM
type PrivateMount struct {
	Mountpoint string
	FSType     string
	// Root of the mount in its filesystem
	Root string
	// major:minor of the filesystem
	Device string
}

// SlurmMounts returns the mounts of pid that SLURM's namespace plugin made for the job,
// in the order they are mounted.
func SlurmMounts(pid uint32, jobID uint32) ([]PrivateMount, error) {
	jobPath := fmt.Sprintf("/proc/%d/mountinfo", pid)
	job, err := readMountinfo(jobPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", jobPath, err)
	}
	node, err := readMountinfo(initMountinfo)
	if err != nil {
		// e.g. hidepid on /proc
		log.Warn().Err(err).Msgf("failed to read %s, recognizing the job's private mounts by their path alone", initMountinfo)
		node = nil
	}
	return slurmMounts(job, node, jobID), nil
}

// slurmMounts picks the job's own mounts: the plugin's bind mounts, by their path, and a tmpfs
// the node has no mount of. Other filesystems outlive the job (CED-2532).
func slurmMounts(job, node []mount, jobID uint32) []PrivateMount {
	id := strconv.FormatUint(uint64(jobID), 10)

	var mounts []PrivateMount
	for _, m := range job {
		var how string
		switch {
		case m.isScratchView():
			continue
		case ofJob(m.Root, id):
			how = "the root of the mount is in the plugin's directory for the job"
		case node != nil && m.FSType == disposableFSType && isAllowedDisposableMount(m.Mountpoint) && !onNode(m, node):
			how = "a tmpfs the node has no mount of"
		default:
			continue
		}
		log.Debug().Str("mountpoint", m.Mountpoint).Str("device", m.Device).Str("root", m.Root).Msgf("private mount of the job: %s", how)
		mounts = append(mounts, PrivateMount{Mountpoint: m.Mountpoint, FSType: m.FSType, Root: m.Root, Device: m.Device})
	}
	return mounts
}

// isAllowedDisposableMount restricts disposable tmpfs archiving to /tmp, /var/tmp,
// and /dev/shm (and submounts under them) so container-internal tmpfs mounts such as
// /dev or synthesized /etc bind files are never archived or overwritten.
func isAllowedDisposableMount(mp string) bool {
	for _, prefix := range []string{"/tmp", "/var/tmp", "/dev/shm"} {
		if mp == prefix || strings.HasPrefix(mp, prefix+"/") {
			return true
		}
	}
	return false
}

// onNode tells whether the node mounts m's filesystem at or above m's root
func onNode(m mount, node []mount) bool {
	for _, n := range node {
		if n.Device != m.Device {
			continue
		}
		if n.Root == m.Root || n.Root == "/" || strings.HasPrefix(m.Root, n.Root+"/") {
			return true
		}
	}
	return false
}

// ofJob tells a path with <id>/.<id> in it, followed by something
func ofJob(path, id string) bool {
	components := strings.Split(path, "/")
	for i := 0; i+2 < len(components); i++ {
		if components[i] == id && components[i+1] == "."+id && components[i+2] != "" {
			return true
		}
	}
	return false
}

// ownMountNamespace tells from the mount IDs whether pid is in a mount namespace other than init's
func ownMountNamespace(pid uint32) (bool, error) {
	jobPath := fmt.Sprintf("/proc/%d/mountinfo", pid)
	job, err := readMountinfo(jobPath)
	if err != nil {
		return false, fmt.Errorf("failed to read %s: %w", jobPath, err)
	}
	node, err := readMountinfo(initMountinfo)
	if err != nil {
		return false, fmt.Errorf("failed to read %s: %w", initMountinfo, err)
	}
	return ownMountNamespaceOf(job, node)
}

func ownMountNamespaceOf(job, node []mount) (bool, error) {
	rootID := -1
	for _, m := range job {
		if m.Mountpoint == "/" {
			rootID = m.ID
			break
		}
	}
	if rootID < 0 {
		return false, errors.New("no mount at / in the mounts of the process")
	}
	for _, m := range node {
		if m.ID == rootID {
			return false, nil
		}
	}
	return true, nil
}

func readMountinfo(path string) ([]mount, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	return parseMountinfo(file)
}

// parseMountinfo returns the mounts in the order listed, skipping any line it can't make sense of
func parseMountinfo(mountinfo io.Reader) ([]mount, error) {
	var mounts []mount

	scanner := bufio.NewScanner(mountinfo)
	for scanner.Scan() {
		// 412 98 0:4 pid:[4026532715] /var/spool/slurmd/1234/.ns/pid rw,nosuid shared:1 - nsfs nsfs rw
		// (0) (1) (2) (3: root)       (4: mountpoint)                ...optional...  (-) (fstype)
		fields := strings.Fields(scanner.Text())
		if len(fields) < 7 {
			continue
		}
		sep := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sep = i
				break
			}
		}
		if sep < 0 || sep+1 >= len(fields) {
			continue
		}
		id, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		mounts = append(mounts, mount{
			ID:         id,
			Device:     fields[2],
			Root:       UnescapeMountinfo(fields[3]),
			Mountpoint: UnescapeMountinfo(fields[4]),
			FSType:     fields[sep+1],
			Source:     sourceOf(fields, sep),
		})
	}

	return mounts, scanner.Err()
}

func sourceOf(fields []string, sep int) string {
	if sep+2 < len(fields) {
		return UnescapeMountinfo(fields[sep+2])
	}
	return ""
}

// IsScratchView tells whether dir, a path in pid's mount namespace, is the job's view of the
// parent of its scratch directory
func IsScratchView(pid uint32, dir string) (bool, error) {
	mounts, err := readMountinfo(fmt.Sprintf("/proc/%d/mountinfo", pid))
	if err != nil {
		return false, err
	}
	view := false
	for _, m := range mounts { // the last mount at a path is the one in effect
		if m.Mountpoint == dir {
			view = m.isScratchView()
		}
	}
	return view, nil
}

// MountsBelow lists what is mounted beneath dir, a path in pid's mount namespace: every mount
// point strictly inside it. dir being a mount point itself doesn't count.
func MountsBelow(pid uint32, dir string) ([]string, error) {
	mounts, err := readMountinfo(fmt.Sprintf("/proc/%d/mountinfo", pid))
	if err != nil {
		return nil, err
	}
	return mountsBelow(mounts, dir), nil
}

func mountsBelow(mounts []mount, dir string) []string {
	var below []string
	prefix := strings.TrimSuffix(dir, "/") + "/"
	for _, m := range mounts {
		if strings.HasPrefix(m.Mountpoint, prefix) && !slices.Contains(below, m.Mountpoint) {
			below = append(below, m.Mountpoint)
		}
	}
	return below
}
