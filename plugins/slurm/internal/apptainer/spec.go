package apptainer

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	ContainerSpecFile    = "apptainer_container.json"
	DefaultNsenterPath   = "/usr/libexec/cedana/cedana-nsenter"
	DefaultCriuBundleDir = "/usr/libexec/cedana/criu-bundle"
	DefaultRecordDir     = "/tmp"
)

var (
	procRoot  = "/proc"
	recordDir = DefaultRecordDir
)

// LaunchRecord is the JSON metadata written by libcedana-apptainer.so when
// intercepting execve/execveat of apptainer or singularity.
type LaunchRecord struct {
	Version         int      `json:"version"`
	JobID           string   `json:"job_id"`
	StarterPID      int      `json:"starter_pid"`
	Binary          string   `json:"binary"`
	Subcommand      string   `json:"subcommand"`
	ContainerArgs   []string `json:"container_args"`
	ImagePath       string   `json:"image_path"`
	PayloadArgv     []string `json:"payload_argv"`
	WorkDir         string   `json:"work_dir"`
	Env             []string `json:"env"`
	GPUEnabled      bool     `json:"gpu_enabled"`
	PidShimInjected bool     `json:"pid_shim_injected"`
}

// ContainerSpec is persisted as apptainer_container.json inside the checkpoint
// directory so restore can recreate the matching holder container.
type ContainerSpec struct {
	Version         int            `json:"version"`
	Binary          string         `json:"binary"`
	Subcommand      string         `json:"subcommand"`
	ContainerArgs   []string       `json:"container_args,omitempty"`
	ImagePath       string         `json:"image_path"`
	PayloadArgv     []string       `json:"payload_argv,omitempty"`
	WorkDir         string         `json:"work_dir,omitempty"`
	Env             []string       `json:"env,omitempty"`
	GPUEnabled      bool           `json:"gpu_enabled,omitempty"`
	PidShimInjected bool           `json:"pid_shim_injected,omitempty"`
	Overlay         *OverlaySpec   `json:"overlay,omitempty"`
	Namespaces      *NamespaceSpec `json:"namespaces,omitempty"`
}

// SpecFromLaunchRecord builds a ContainerSpec from a LaunchRecord.
func SpecFromLaunchRecord(rec *LaunchRecord) *ContainerSpec {
	return &ContainerSpec{
		Version:         1,
		Binary:          rec.Binary,
		Subcommand:      rec.Subcommand,
		ContainerArgs:   append([]string(nil), rec.ContainerArgs...),
		ImagePath:       rec.ImagePath,
		PayloadArgv:     append([]string(nil), rec.PayloadArgv...),
		WorkDir:         rec.WorkDir,
		Env:             append([]string(nil), rec.Env...),
		GPUEnabled:      rec.GPUEnabled,
		PidShimInjected: rec.PidShimInjected,
	}
}

func pidToInt(pid uint32) (int, bool) {
	if pid == 0 || pid > math.MaxInt32 {
		return 0, false
	}
	return int(int32(pid)), true
}

func readProcPPID(pid uint32) (uint32, bool) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "stat"))
	if err != nil {
		return 0, false
	}
	s := string(b)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 {
		return 0, false
	}
	fields := strings.Fields(s[idx+1:])
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.ParseInt(fields[1], 10, 32)
	if err != nil || ppid <= 0 {
		return 0, false
	}
	return uint32(int32(ppid)), true
}

func readProcComm(pid uint32) string {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "comm"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// readProcUIDs returns the 4 values of the Uid: line of /proc/<pid>/status: real,
// effective, saved, and filesystem.
func readProcUIDs(pid uint32) ([]uint32, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "status"))
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "Uid:" {
			continue
		}
		var out []uint32
		for _, v := range f[1:] {
			u, err := strconv.ParseUint(v, 10, 32)
			if err != nil {
				return nil, err
			}
			out = append(out, uint32(u))
		}
		return out, nil
	}
	return nil, fmt.Errorf("Uid line missing in /proc/%d/status", pid)
}

// taskWrapperComm is the kernel comm of /usr/libexec/cedana/cedana-slurm-task (15 bytes).
const taskWrapperComm = "cedana-slurm-ta"

// shellSignalAllowed reports whether the dump engine can stop or kill shellPID: the job
// UID owns the process, and the process is below the task wrapper. A root engine thus
// sends no signal to slurmstepd or to a process of another user.
func shellSignalAllowed(shellPID, jobUID uint32) bool {
	if shellPID <= 1 {
		return false
	}
	uids, err := readProcUIDs(shellPID) // real, effective, saved, filesystem
	if err != nil || len(uids) != 4 {
		return false
	}
	for _, u := range uids {
		if u != jobUID {
			return false
		}
	}
	cur := shellPID
	for hop := 0; hop < 8; hop++ {
		ppid, ok := readProcPPID(cur)
		if !ok || ppid <= 1 {
			return false
		}
		if readProcComm(ppid) == taskWrapperComm {
			return true
		}
		cur = ppid
	}
	return false
}

func readProcRealUID(pid uint32) (uint32, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "status"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "Uid:") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				u, err := strconv.ParseUint(f[1], 10, 32)
				if err != nil {
					return 0, err
				}
				return uint32(u), nil
			}
		}
	}
	return 0, fmt.Errorf("Uid line missing in /proc/%d/status", pid)
}

const maxLaunchRecordBytes = 1 << 20

// readRecordNoFollow reads a launch record that the job user owns. It opens the path 1 time,
// follows no symbolic link, does not block on a FIFO, and examines the open file, so the
// file that it examines is the file that it reads.
func readRecordNoFollow(p string, ownerUID uint32) ([]byte, error) {
	fd, err := syscall.Open(p, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, status.Errorf(codes.PermissionDenied, "launch record %s is not a regular file", p)
		}
		return nil, err
	}
	f := os.NewFile(uintptr(fd), p)
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if (st.Mode & syscall.S_IFMT) != syscall.S_IFREG {
		return nil, status.Errorf(codes.PermissionDenied, "launch record %s is not a regular file", p)
	}
	if st.Uid != ownerUID && ownerUID != 0 {
		return nil, status.Errorf(codes.PermissionDenied, "launch record %s owned by uid %d, expected %d", p, st.Uid, ownerUID)
	}
	return io.ReadAll(io.LimitReader(f, maxLaunchRecordBytes))
}

func loadLaunchRecordFile(jobID, starterPID, ownerUID uint32) (*LaunchRecord, bool, error) {
	var candidates []string
	if jobID > 0 {
		candidates = append(candidates, filepath.Join(recordDir, fmt.Sprintf("cedana-apptainer-%d-%d.json", jobID, starterPID)))
	}
	// Also check jobID=0 fallback for local non-SLURM tests.
	candidates = append(candidates, filepath.Join(recordDir, fmt.Sprintf("cedana-apptainer-0-%d.json", starterPID)))

	for _, p := range candidates {
		raw, err := readRecordNoFollow(p, ownerUID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, true, err
		}
		var rec LaunchRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, true, status.Errorf(codes.InvalidArgument, "invalid apptainer launch record %s: %v", p, err)
		}
		return &rec, true, nil
	}
	return nil, false, nil
}

// LookupLaunchForPayload walks the process ancestry of payloadPID to determine whether
// it is running inside an Apptainer container.
//
// Returns (nil, 0, 0, nil) when payloadPID is not inside an Apptainer container.
// Otherwise returns (record, starterPID, shellPID, nil) where shellPID is the parent
// of starterPID (the outer batch script shell).
func LookupLaunchForPayload(payloadPID, jobID uint32) (*LaunchRecord, uint32, uint32, error) {
	ownerUID, err := readProcRealUID(payloadPID)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("read uid for pid %d: %w", payloadPID, err)
	}

	cur := payloadPID
	for hop := 0; hop < 8; hop++ {
		ppid, ok := readProcPPID(cur)
		if !ok || ppid <= 1 {
			break
		}
		comm := readProcComm(ppid)
		if comm != "starter" && comm != "starter-suid" {
			cur = ppid // a record for another process has no effect
			continue
		}
		rec, found, err := loadLaunchRecordFile(jobID, ppid, ownerUID)
		if err != nil {
			return nil, ppid, 0, err
		}
		if found {
			shellPID, _ := readProcPPID(ppid)
			return rec, ppid, shellPID, nil
		}
		return nil, ppid, 0, status.Errorf(codes.FailedPrecondition,
			"apptainer container (starter pid %d) has no Cedana launch record; ensure libcedana-apptainer.so is installed and use apptainer exec/run/launch rather than instance start",
			ppid)
	}

	// A restored payload is a child of cedana-nsenter, which is a child of the restore
	// engine: it is not a descendant of the holder's starter. Match a live job holder
	// launch record whose child (holder-pause) shares payloadPID's mount namespace.
	if jobID > 0 {
		if rec, starterPID, err := lookupHolderRecordByMntNs(payloadPID, jobID, ownerUID); err != nil || rec != nil {
			return rec, starterPID, 0, err
		}
	}

	return nil, 0, 0, nil
}

func lookupHolderRecordByMntNs(payloadPID, jobID, ownerUID uint32) (*LaunchRecord, uint32, error) {
	payloadMnt := readNsLink(payloadPID, "mnt")
	if payloadMnt == "" {
		return nil, 0, nil
	}
	matches, _ := filepath.Glob(filepath.Join(recordDir, fmt.Sprintf("cedana-apptainer-%d-*.json", jobID)))
	if len(matches) == 0 {
		return nil, 0, nil
	}
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, 0, nil
	}
	children := make(map[uint32][]uint32)
	for _, e := range ents {
		p32, err := strconv.ParseInt(e.Name(), 10, 32)
		if err != nil || p32 <= 0 {
			continue
		}
		p := uint32(int32(p32))
		if ppid, ok := readProcPPID(p); ok {
			children[ppid] = append(children[ppid], p)
		}
	}
	for _, m := range matches {
		raw, err := readRecordNoFollow(m, ownerUID)
		if err != nil {
			continue
		}
		var rec LaunchRecord
		if err := json.Unmarshal(raw, &rec); err != nil || rec.StarterPID <= 1 || rec.StarterPID > math.MaxInt32 {
			continue
		}
		starterPID := uint32(int32(rec.StarterPID))
		// The job user writes the record: the PID in it must be an Apptainer starter, as
		// in the ancestor walk of LookupLaunchForPayload.
		if comm := readProcComm(starterPID); comm != "starter" && comm != "starter-suid" {
			continue
		}
		for _, c := range children[starterPID] {
			if readNsLink(c, "mnt") == payloadMnt {
				return &rec, starterPID, nil
			}
		}
	}
	return nil, 0, nil
}

// ValidateLiveContainer checks that the recorded launch command is supported and
// the container image path still exists on disk.
func ValidateLiveContainer(rec *LaunchRecord) error {
	if rec == nil {
		return status.Error(codes.InvalidArgument, "nil apptainer launch record")
	}
	switch rec.Subcommand {
	case "exec", "run", "launch":
	default:
		return status.Errorf(codes.FailedPrecondition,
			"apptainer subcommand %q is not checkpointable; use exec, run, or launch", rec.Subcommand)
	}
	if rec.ImagePath == "" {
		return status.Error(codes.FailedPrecondition, "apptainer launch record has empty image_path")
	}
	if _, err := os.Stat(rec.ImagePath); err != nil {
		return status.Errorf(codes.FailedPrecondition,
			"apptainer image %q is not accessible on disk: %v", rec.ImagePath, err)
	}
	return nil
}

// SaveSpecToDump writes apptainer_container.json to the dump filesystem.
func SaveSpecToDump(dump afero.Fs, spec *ContainerSpec) error {
	if dump == nil {
		return status.Error(codes.Internal, "dump filesystem is nil")
	}
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", ContainerSpecFile, err)
	}
	if err := afero.WriteFile(dump, ContainerSpecFile, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", ContainerSpecFile, err)
	}
	return nil
}

// LoadSpecFromDump reads apptainer_container.json from the dump filesystem.
// Returns (nil, nil) if the checkpoint does not contain Apptainer metadata.
func LoadSpecFromDump(dump afero.Fs) (*ContainerSpec, error) {
	if dump == nil {
		return nil, nil
	}
	raw, err := afero.ReadFile(dump, ContainerSpecFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", ContainerSpecFile, err)
	}
	var spec ContainerSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ContainerSpecFile, err)
	}
	return &spec, nil
}
