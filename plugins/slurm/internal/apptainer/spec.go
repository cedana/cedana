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
	containerSpecFile     = "apptainer_container.json"
	defaultNsenterPath    = "/usr/libexec/cedana/cedana-slurm-task"
	defaultCriuBundleDir  = "/usr/libexec/cedana/criu-bundle"
	defaultRecordDir      = "/tmp"
	criuModeChrootFallback = "chroot-fallback"
	criuModeHostRoot      = "host-root"
)

var (
	procRoot            = "/proc"
	recordDir           = defaultRecordDir
	bundleStampOwnerUID = uint32(0)
)

// launchRecord is the JSON metadata written by libcedana-apptainer.so when
// intercepting execve/execveat of apptainer or singularity.
type launchRecord struct {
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
	// OverlayStageDir is set only in the record of a restore holder of a --writable-tmpfs
	// checkpoint. That holder runs with --overlay <OverlayStageDir> in place of
	// --writable-tmpfs, and the directory is removed when the holder stops. ContainerArgs
	// keeps the original --writable-tmpfs, so a later dump records the overlay as temporary
	// and a later restore stages it again.
	OverlayStageDir string `json:"overlay_stage_dir,omitempty"`
}

// containerSpec is persisted as apptainer_container.json inside the checkpoint
// directory so restore can recreate the matching holder container.
type containerSpec struct {
	Version         int            `json:"version"`
	CriuMode        string         `json:"criu_mode,omitempty"`
	Binary          string         `json:"binary"`
	Subcommand      string         `json:"subcommand"`
	ContainerArgs   []string       `json:"container_args,omitempty"`
	ImagePath       string         `json:"image_path"`
	PayloadArgv     []string       `json:"payload_argv,omitempty"`
	WorkDir         string         `json:"work_dir,omitempty"`
	Env             []string       `json:"env,omitempty"`
	GPUEnabled      bool           `json:"gpu_enabled,omitempty"`
	PidShimInjected bool           `json:"pid_shim_injected,omitempty"`
	Overlay         *overlaySpec   `json:"overlay,omitempty"`
	Namespaces      *namespaceSpec `json:"namespaces,omitempty"`
}

// specFromLaunchRecord builds a containerSpec from a launchRecord.
func specFromLaunchRecord(rec *launchRecord) *containerSpec {
	return &containerSpec{
		Version:         1,
		CriuMode:        criuModeChrootFallback,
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
	uids, err := readProcUIDs(pid)
	if err != nil {
		return 0, err
	}
	if len(uids) == 0 {
		return 0, fmt.Errorf("Uid line missing in /proc/%d/status", pid)
	}
	return uids[0], nil
}

// readProcChildren scans procRoot once and returns a parent-PID -> child-PIDs map.
func readProcChildren() (map[uint32][]uint32, error) {
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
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
	return children, nil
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
	// Records live in a world-writable directory. The owner check applies to root jobs
	// too: a root job's record must be owned by root, else any local user can plant a
	// record whose binary and env a root restore then executes.
	if st.Uid != ownerUID {
		return nil, status.Errorf(codes.PermissionDenied, "launch record %s owned by uid %d, expected %d", p, st.Uid, ownerUID)
	}
	return io.ReadAll(io.LimitReader(f, maxLaunchRecordBytes))
}

func loadLaunchRecordFile(jobID, starterPID, ownerUID uint32) (*launchRecord, bool, error) {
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
		var rec launchRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, true, status.Errorf(codes.InvalidArgument, "invalid apptainer launch record %s: %v", p, err)
		}
		return &rec, true, nil
	}
	return nil, false, nil
}

// lookupLaunchForPayload walks the process ancestry of payloadPID to determine whether
// it is running inside an Apptainer container.
//
// Returns (nil, 0, 0, nil) when payloadPID is not inside an Apptainer container.
// Otherwise returns (record, starterPID, shellPID, nil) where shellPID is the parent
// of starterPID (the outer batch script shell).
func lookupLaunchForPayload(payloadPID, jobID uint32) (*launchRecord, uint32, uint32, error) {
	ownerUID, err := readProcRealUID(payloadPID)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("read uid for pid %d: %w", payloadPID, err)
	}

	cur := payloadPID
	nsenterAncestor := false
	for hop := 0; hop < 8; hop++ {
		ppid, ok := readProcPPID(cur)
		if !ok || ppid <= 1 {
			break
		}
		comm := readProcComm(ppid)
		if comm == "cedana-nsenter" {
			nsenterAncestor = true
		}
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
	if nsenterAncestor {
		return nil, 0, 0, status.Errorf(codes.FailedPrecondition,
			"process %d has cedana-nsenter ancestry (restored Apptainer container) but no matching live holder launch record was found; refusing non-Apptainer fallback",
			payloadPID)
	}

	return nil, 0, 0, nil
}

func lookupHolderRecordByMntNs(payloadPID, jobID, ownerUID uint32) (*launchRecord, uint32, error) {
	payloadMnt := readNsLink(payloadPID, "mnt")
	if payloadMnt == "" {
		return nil, 0, nil
	}
	matches, _ := filepath.Glob(filepath.Join(recordDir, fmt.Sprintf("cedana-apptainer-%d-*.json", jobID)))
	if len(matches) == 0 {
		return nil, 0, nil
	}
	children, err := readProcChildren()
	if err != nil {
		return nil, 0, nil
	}
	for _, m := range matches {
		raw, err := readRecordNoFollow(m, ownerUID)
		if err != nil {
			continue
		}
		var rec launchRecord
		if err := json.Unmarshal(raw, &rec); err != nil || rec.StarterPID <= 1 || rec.StarterPID > math.MaxInt32 {
			continue
		}
		starterPID := uint32(int32(rec.StarterPID))
		// The job user writes the record: the PID in it must be an Apptainer starter, as
		// in the ancestor walk of lookupLaunchForPayload.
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

// validateLiveContainer checks that the recorded launch command is supported and
// the container image path still exists on disk.
func validateLiveContainer(rec *launchRecord) error {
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

// verifyBundleStamp validates the Wave 1 criu-bundle directory and its reboot-stable
// (st_ino, st_size, st_mtime) bundle.stamp file against criu.real, libcedana-root.so,
// and cedana-apptainer-shim before any dump or restore side effects occur.
func verifyBundleStamp(bundleDir string) error {
	return verifyBundleStampWithUID(bundleDir, bundleStampOwnerUID)
}

func verifyBundleStampWithUID(bundleDir string, ownerUID uint32) error {
	var dirSt syscall.Stat_t
	if err := syscall.Lstat(bundleDir, &dirSt); err != nil {
		return fmt.Errorf("lstat %s: %w", bundleDir, err)
	}
	if (dirSt.Mode & syscall.S_IFMT) != syscall.S_IFDIR {
		return fmt.Errorf("%s is not a directory", bundleDir)
	}
	if dirSt.Uid != ownerUID || (dirSt.Mode&0o022) != 0 {
		return fmt.Errorf("%s has untrusted owner/mode (uid=%d mode=%#o)", bundleDir, dirSt.Uid, dirSt.Mode&0o7777)
	}

	stampPath := filepath.Join(bundleDir, "bundle.stamp")
	fd, err := syscall.Open(stampPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", stampPath, err)
	}
	f := os.NewFile(uintptr(fd), stampPath)
	defer f.Close()

	var stampSt syscall.Stat_t
	if err := syscall.Fstat(fd, &stampSt); err != nil {
		return fmt.Errorf("fstat %s: %w", stampPath, err)
	}
	if (stampSt.Mode & syscall.S_IFMT) != syscall.S_IFREG {
		return fmt.Errorf("%s is not a regular file", stampPath)
	}
	if stampSt.Uid != ownerUID || (stampSt.Mode&0o022) != 0 {
		return fmt.Errorf("%s has untrusted owner/mode (uid=%d mode=%#o)", stampPath, stampSt.Uid, stampSt.Mode&0o7777)
	}

	raw, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return fmt.Errorf("read %s: %w", stampPath, err)
	}

	keyToFile := map[string]string{
		"criu_real":      "criu.real",
		"root_shim":      "libcedana-root.so",
		"apptainer_shim": "cedana-apptainer-shim",
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 {
			return fmt.Errorf("malformed bundle.stamp line %q", line)
		}
		key := fields[0]
		fname, ok := keyToFile[key]
		if !ok {
			return fmt.Errorf("unexpected bundle.stamp key %q", key)
		}
		if seen[key] {
			return fmt.Errorf("duplicate bundle.stamp key %q", key)
		}
		wantIno, err1 := strconv.ParseUint(fields[1], 10, 64)
		wantSize, err2 := strconv.ParseInt(fields[2], 10, 64)
		wantMtime, err3 := strconv.ParseInt(fields[3], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			return fmt.Errorf("invalid bundle.stamp tuple for %s", key)
		}

		target := filepath.Join(bundleDir, fname)
		var st syscall.Stat_t
		if err := syscall.Lstat(target, &st); err != nil {
			return fmt.Errorf("lstat %s: %w", target, err)
		}
		if (st.Mode & syscall.S_IFMT) != syscall.S_IFREG {
			return fmt.Errorf("%s is not a regular file", target)
		}
		if st.Uid != ownerUID || (st.Mode&0o022) != 0 {
			return fmt.Errorf("%s has untrusted owner/mode (uid=%d mode=%#o)", target, st.Uid, st.Mode&0o7777)
		}
		if st.Ino != wantIno || st.Size != wantSize || st.Mtim.Sec != wantMtime {
			return fmt.Errorf("%s metadata mismatch against bundle.stamp (got %d/%d/%d, want %d/%d/%d)",
				target, st.Ino, st.Size, st.Mtim.Sec, wantIno, wantSize, wantMtime)
		}
		seen[key] = true
	}
	if len(seen) != len(keyToFile) {
		return fmt.Errorf("bundle.stamp incomplete: got %d entries, want %d", len(seen), len(keyToFile))
	}
	return nil
}

// saveSpecToDump writes apptainer_container.json to the dump filesystem. It uses Create,
// which every dump filesystem implements: the streaming one has no OpenFile and cannot
// write a file twice, so each dump calls this exactly once.
func saveSpecToDump(dump afero.Fs, spec *containerSpec) error {
	if dump == nil {
		return status.Error(codes.Internal, "dump filesystem is nil")
	}
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", containerSpecFile, err)
	}
	f, err := dump.Create(containerSpecFile)
	if err != nil {
		return fmt.Errorf("create %s: %w", containerSpecFile, err)
	}
	// The spec holds the job's launch environment, as the 0600 launch record does. Create
	// gives 0666&~umask, so narrow it before any byte is written. A streaming dump has no
	// file modes and refuses Chmod.
	_ = dump.Chmod(containerSpecFile, 0o600)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", containerSpecFile, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", containerSpecFile, err)
	}
	return nil
}

// loadSpecFromDump reads apptainer_container.json from the dump filesystem.
// Returns (nil, nil) if the checkpoint does not contain Apptainer metadata.
func loadSpecFromDump(dump afero.Fs) (*containerSpec, error) {
	if dump == nil {
		return nil, nil
	}
	raw, err := afero.ReadFile(dump, containerSpecFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", containerSpecFile, err)
	}
	var spec containerSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("parse %s: %w", containerSpecFile, err)
	}
	return &spec, nil
}

// hasShortFlag reports whether arg is a single-dash short-flag token (single or clustered,
// e.g. "-c" or "-cw") containing any flag in targets before a value-taking short flag
// (-B, -W, -H, -S, -o).
func hasShortFlag(arg string, targets ...byte) bool {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return false
	}
	for i := 1; i < len(arg); i++ {
		c := arg[i]
		for _, want := range targets {
			if c == want {
				return true
			}
		}
		if c == 'B' || c == 'W' || c == 'H' || c == 'S' || c == 'o' {
			break
		}
	}
	return false
}
