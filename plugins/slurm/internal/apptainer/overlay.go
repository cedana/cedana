package apptainer

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/cedana/cedana/pkg/overlay"
	"github.com/cedana/cedana/plugins/slurm/internal/namespaces"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	overlayMaxSizeEnv     = "CEDANA_APPTAINER_OVERLAY_MAX_SIZE"
	overlayStageDirEnv    = "CEDANA_APPTAINER_OVERLAY_STAGE_DIR"
	defaultOverlayMaxSize = uint64(512 << 20) // 512 MiB
)

var (
	// Always-skipped internal mountpoints injected by Cedana inside the container root.
	apptainerOverlayAlwaysSkipMounts = []string{
		"/.cedana-bundle",
		"/.cedana-ready",
	}
	// Paths skipped from the overlay upperdir ONLY when they are separate mounts in the
	// container's mountinfo (e.g. Apptainer's default `mount tmp = yes` bind/tmpfs mounts).
	// Under `--no-mount tmp` or `mount tmp = no`, writes under /tmp live in upperdir and
	// must be archived with the overlay.
	apptainerOverlayMountCandidates = []string{
		"/tmp",
		"/var/tmp",
		"/dev/shm",
	}
	// hasCapSysAdminFn is overridden in unit tests to exercise both privileged and
	// unprivileged kernel-overlay opaque-marker checks.
	hasCapSysAdminFn = hasProcessCapSysAdmin
)

// overlaySkipMountsFor builds the upperdir exclusion list for a container from its live
// mountinfo: Cedana's internal markers are always skipped, while /tmp, /var/tmp, and
// /dev/shm are skipped only when mounted separately (so overlay-backed /tmp is preserved).
func overlaySkipMountsFor(payloadMounts []mountinfoEntry) []string {
	skips := append([]string(nil), apptainerOverlayAlwaysSkipMounts...)
	mounted := make(map[string]bool, len(payloadMounts))
	for _, m := range payloadMounts {
		mounted[m.Mountpoint] = true
	}
	for _, p := range apptainerOverlayMountCandidates {
		if mounted[p] {
			skips = append(skips, p)
		}
	}
	return skips
}

func hasOverlayUserXattr(rootMnt mountinfoEntry) bool {
	for _, opt := range strings.Split(rootMnt.SuperOpts, ",") {
		if opt == "userxattr" {
			return true
		}
	}
	return false
}

// hasProcessCapSysAdmin reports whether the current process holds CAP_SYS_ADMIN (bit 21)
// in its effective capability set, which the kernel requires to read trusted.* xattrs.
func hasProcessCapSysAdmin() bool {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if val, ok := strings.CutPrefix(line, "CapEff:"); ok {
			mask, err := strconv.ParseUint(strings.TrimSpace(val), 16, 64)
			return err == nil && (mask&(uint64(1)<<21)) != 0
		}
	}
	return false
}

type overlayMode string

const (
	overlayNone          overlayMode = ""
	overlayWritableTmpfs overlayMode = "writable-tmpfs"
	overlayWritableDir   overlayMode = "writable-dir"
	overlayReadOnly      overlayMode = "read-only"
)

// overlaySpec describes the container's overlay configuration captured at dump time
// and restored before launching the holder container.
type overlaySpec struct {
	Mode             overlayMode `json:"mode"`
	Backend          string      `json:"backend,omitempty"`
	OriginalArgIndex int         `json:"original_arg_index,omitempty"`
	ReadOnlyPaths    []string    `json:"read_only_paths,omitempty"`
	UpperBytes       uint64      `json:"upper_bytes,omitempty"`
	// HostDir is the host path of the writable --overlay directory (overlayWritableDir
	// only). Restore writes the checkpoint's upper layer back into HostDir/upper, so the
	// restored payload keeps writing to the directory that the user gave.
	HostDir string `json:"host_dir,omitempty"`

	// HostUpperPath is the live host-accessible path to upperdir at dump time; never serialized.
	HostUpperPath string `json:"-"`
	// SkipMounts holds the container-relative upperdir exclusions computed from the
	// payload's mountinfo at dump time; never serialized.
	SkipMounts []string `json:"-"`
	// KernelNoUserXattr records that the live root mount is kernel overlayfs without
	// userxattr (so trusted.overlay.opaque markers cannot be restored as the job UID).
	KernelNoUserXattr bool `json:"-"`
}

func (o *overlaySpec) skipMounts() []string {
	if o != nil && len(o.SkipMounts) > 0 {
		return o.SkipMounts
	}
	return apptainerOverlayAlwaysSkipMounts
}

// IsWritable reports whether the overlay captures mutable upper-layer state into rw-layer batches.
func (o *overlaySpec) IsWritable() bool {
	return o != nil && (o.Mode == overlayWritableTmpfs || o.Mode == overlayWritableDir)
}

// GetHostDir returns HostDir, or "" for a nil spec.
func (o *overlaySpec) GetHostDir() string {
	if o == nil {
		return ""
	}
	return o.HostDir
}

// maxOverlaySize reads CEDANA_APPTAINER_OVERLAY_MAX_SIZE (bytes or K/M/G suffix),
// defaulting to 512 MiB when unset or invalid.
func maxOverlaySize() uint64 {
	raw := strings.TrimSpace(os.Getenv(overlayMaxSizeEnv))
	if raw == "" {
		return defaultOverlayMaxSize
	}
	return parseByteSize(raw, defaultOverlayMaxSize)
}

func parseByteSize(raw string, fallback uint64) uint64 {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.TrimSuffix(s, "B")
	s = strings.TrimSuffix(s, "I")
	var mult uint64 = 1
	switch {
	case strings.HasSuffix(s, "K"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "K")
	case strings.HasSuffix(s, "M"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "G"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "G")
	}
	n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil || n == 0 {
		return fallback
	}
	return n * mult
}

type mountinfoEntry struct {
	Mountpoint string
	FSType     string
	Options    string
	SuperOpts  string
}

func readProcMountinfo(pid uint32) ([]mountinfoEntry, error) {
	f, err := os.Open(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "mountinfo"))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []mountinfoEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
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
		if sep < 0 || sep+2 >= len(fields) {
			continue
		}
		superOpts := ""
		if sep+3 < len(fields) {
			superOpts = fields[sep+3]
		}
		out = append(out, mountinfoEntry{
			Mountpoint: namespaces.UnescapeMountinfo(fields[4]),
			FSType:     fields[sep+1],
			Options:    fields[5],
			SuperOpts:  superOpts,
		})
	}
	return out, sc.Err()
}

func rootMount(entries []mountinfoEntry) (mountinfoEntry, bool) {
	var found mountinfoEntry
	ok := false
	for _, e := range entries {
		if e.Mountpoint == "/" {
			found = e
			ok = true
		}
	}
	return found, ok
}

// hasEnvTruthy reports whether the value that Apptainer takes for a bool flag from keys
// (firstEnvValue) is true.
func hasEnvTruthy(env []string, keys ...string) bool {
	v, ok := firstEnvValue(env, keys...)
	if !ok {
		return false
	}
	lv := strings.ToLower(strings.TrimSpace(v))
	return lv != "0" && lv != "false" && lv != "no"
}

// firstEnvValue returns the value that Apptainer takes for a flag from its environment
// variables, as its updateCmdFlagFromEnv does. keys go in Apptainer's order: every
// APPTAINER_ key, then every SINGULARITY_ key. The first key with a non-blank value wins. A
// SINGULARITY_<X> is skipped when APPTAINER_<X> is set, even to an empty value. For a key
// set twice, the first entry counts, as with os.LookupEnv.
func firstEnvValue(env []string, keys ...string) (string, bool) {
	lookup := func(key string) (string, bool) {
		for _, kv := range env {
			if k, v, ok := strings.Cut(kv, "="); ok && k == key {
				return v, true
			}
		}
		return "", false
	}
	for _, key := range keys {
		if base, ok := strings.CutPrefix(key, "SINGULARITY_"); ok {
			if _, set := lookup("APPTAINER_" + base); set {
				continue
			}
		}
		if v, set := lookup(key); set && strings.TrimSpace(v) != "" {
			return v, true
		}
	}
	return "", false
}

// splitOverlayValue splits an --overlay value on commas: Apptainer takes a list there.
func splitOverlayValue(val string) []string {
	var out []string
	for _, v := range strings.Split(val, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// parseBoolFlag parses the value of a --flag=<bool> argument as Apptainer does.
func parseBoolFlag(arg string) (bool, error) {
	_, raw, _ := strings.Cut(arg, "=")
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, status.Errorf(codes.FailedPrecondition, "apptainer argument %q has no valid bool value", arg)
	}
	return v, nil
}

const unsupportedWritableMsg = "apptainer --writable and mutable ext3 --overlay images are not checkpointable; use --writable-tmpfs, --overlay <dir>, --overlay <img.ext3>:ro, or --bind"

// inspectOverlay classifies the container's overlay configuration from both the
// recorded CLI flags and live /proc/<pid>/mountinfo, locates the host-accessible
// upperdir for writable modes, and enforces maxOverlaySize().
func inspectOverlay(payloadPID, starterPID uint32, rec *launchRecord) (*overlaySpec, error) {
	if rec == nil {
		return nil, nil
	}
	payloadMounts, err := readProcMountinfo(payloadPID)
	if err != nil {
		return nil, fmt.Errorf("read /proc/%d/mountinfo: %w", payloadPID, err)
	}
	rootMnt, _ := rootMount(payloadMounts)
	if rootMnt.FSType == "fuse.fuse2fs" {
		return nil, status.Error(codes.FailedPrecondition, unsupportedWritableMsg)
	}

	// Apptainer takes each of these from a flag or from its environment variable, and a
	// flag wins over the variable. A bool flag can carry a value (--writable-tmpfs=false).
	var (
		hasWritableFlag  = hasEnvTruthy(rec.Env, "APPTAINER_WRITABLE", "SINGULARITY_WRITABLE")
		hasWritableTmpfs = hasEnvTruthy(rec.Env, "APPTAINER_WRITABLE_TMPFS", "SINGULARITY_WRITABLE_TMPFS")
		readOnlyPaths    []string
		writableDirPath  string
		writableArgIdx   = -1
		overlayArgSeen   bool
	)
	classify := func(val string, idx int) error {
		overlayArgSeen = true
		for _, v := range splitOverlayValue(val) {
			if err := classifyOverlayArg(recordPath(rec, v), idx, &readOnlyPaths, &writableDirPath, &writableArgIdx); err != nil {
				return err
			}
		}
		return nil
	}

	args := rec.ContainerArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--writable" || a == "-w":
			hasWritableFlag = true
		case strings.HasPrefix(a, "--writable="):
			v, err := parseBoolFlag(a)
			if err != nil {
				return nil, err
			}
			hasWritableFlag = v
		case a == "--writable-tmpfs":
			hasWritableTmpfs = true
		case strings.HasPrefix(a, "--writable-tmpfs="):
			v, err := parseBoolFlag(a)
			if err != nil {
				return nil, err
			}
			hasWritableTmpfs = v
		case a == "--overlay" || a == "-o":
			if i+1 < len(args) {
				if err := classify(args[i+1], i); err != nil {
					return nil, err
				}
				i++
			}
		case strings.HasPrefix(a, "--overlay="):
			if err := classify(strings.TrimPrefix(a, "--overlay="), i); err != nil {
				return nil, err
			}
		case strings.HasPrefix(a, "-o") && len(a) > 2:
			if err := classify(a[2:], i); err != nil {
				return nil, err
			}
		case hasShortFlag(a, 'w'):
			hasWritableFlag = true
		}
	}
	// --overlay also comes from APPTAINER_OVERLAY or APPTAINER_OVERLAYIMAGE (and the
	// SINGULARITY_ forms) when no --overlay flag is given. Apptainer takes one of them, and
	// the holder mounts exactly the overlays recorded here.
	if !overlayArgSeen {
		if val, ok := firstEnvValue(rec.Env, "APPTAINER_OVERLAY", "APPTAINER_OVERLAYIMAGE",
			"SINGULARITY_OVERLAY", "SINGULARITY_OVERLAYIMAGE"); ok {
			if err := classify(val, -1); err != nil {
				return nil, err
			}
		}
	}

	if hasWritableFlag {
		return nil, status.Error(codes.FailedPrecondition, unsupportedWritableMsg)
	}

	if writableDirPath != "" && hasWritableTmpfs {
		return nil, status.Error(codes.FailedPrecondition,
			"apptainer container cannot combine --writable-tmpfs with a writable --overlay directory")
	}

	skipMounts := overlaySkipMountsFor(payloadMounts)

	// Writable directory overlay (--overlay <dir>)
	if writableDirPath != "" {
		if !filepath.IsAbs(writableDirPath) {
			return nil, status.Errorf(codes.FailedPrecondition,
				"apptainer writable --overlay directory %q is relative and the launch record has no work_dir", writableDirPath)
		}
		upperPath := filepath.Join(writableDirPath, "upper")
		if info, err := os.Stat(upperPath); err != nil || !info.IsDir() {
			return nil, status.Errorf(codes.FailedPrecondition,
				"apptainer writable --overlay directory %q has no upper/ subdirectory: %v", writableDirPath, err)
		}
		if err := checkRecordedUpperDir(upperPath, starterPID, rootMnt); err != nil {
			return nil, err
		}
		backend := detectOverlayBackend(rootMnt.FSType)
		spec := &overlaySpec{
			Mode:              overlayWritableDir,
			Backend:           backend,
			OriginalArgIndex:  writableArgIdx,
			ReadOnlyPaths:     readOnlyPaths,
			HostDir:           writableDirPath,
			HostUpperPath:     upperPath,
			SkipMounts:        skipMounts,
			KernelNoUserXattr: backend == "overlay" && !hasOverlayUserXattr(rootMnt),
		}
		if err := validateKernelOverlayOpaque(spec); err != nil {
			return nil, err
		}
		if err := enforceOverlaySizeLimit(spec); err != nil {
			return nil, err
		}
		return spec, nil
	}

	// Ephemeral tmpfs overlay (--writable-tmpfs)
	if hasWritableTmpfs || rec.OverlayStageDir != "" || hasKernelUpperDir(rootMnt) {
		upperPath, backend, err := locateTmpfsUpperDir(starterPID, rootMnt, rec)
		if err != nil {
			return nil, err
		}
		spec := &overlaySpec{
			Mode:              overlayWritableTmpfs,
			Backend:           backend,
			ReadOnlyPaths:     readOnlyPaths,
			HostUpperPath:     upperPath,
			SkipMounts:        skipMounts,
			KernelNoUserXattr: backend == "overlay" && !hasOverlayUserXattr(rootMnt),
		}
		if err := validateKernelOverlayOpaque(spec); err != nil {
			return nil, err
		}
		if err := enforceOverlaySizeLimit(spec); err != nil {
			return nil, err
		}
		return spec, nil
	}

	// Read-only --overlay <path>:ro only
	if len(readOnlyPaths) > 0 {
		return &overlaySpec{
			Mode:          overlayReadOnly,
			ReadOnlyPaths: readOnlyPaths,
		}, nil
	}

	return nil, nil
}

// locateTmpfsUpperDir finds the host upper directory of a --writable-tmpfs overlay. A
// restore holder mounts its stage directory with --overlay in place of the session tmpfs
// (launchRecord.OverlayStageDir), so its upper directory is <stage>/upper. That path must
// be the live upper directory of the container.
func locateTmpfsUpperDir(starterPID uint32, rootMnt mountinfoEntry, rec *launchRecord) (string, string, error) {
	stage := rec.OverlayStageDir
	if stage == "" {
		return locateSessionUpperDir(starterPID, rootMnt)
	}
	if !filepath.IsAbs(stage) {
		return "", "", status.Errorf(codes.FailedPrecondition,
			"apptainer launch record has a relative overlay stage directory %q", stage)
	}
	upperPath := filepath.Join(stage, "upper")
	if info, err := os.Stat(upperPath); err != nil || !info.IsDir() {
		return "", "", status.Errorf(codes.FailedPrecondition,
			"apptainer overlay stage directory %q has no upper/ subdirectory: %v", stage, err)
	}
	if err := checkRecordedUpperDir(upperPath, starterPID, rootMnt); err != nil {
		return "", "", err
	}
	return upperPath, detectOverlayBackend(rootMnt.FSType), nil
}

// recordPath gives the host path that a path value of the launch record names. Apptainer
// resolves a relative value against the working directory of the launch, which the record has.
func recordPath(rec *launchRecord, val string) string {
	if val == "" || filepath.IsAbs(val) || rec == nil || rec.WorkDir == "" {
		return val
	}
	return filepath.Join(rec.WorkDir, val)
}

func classifyOverlayArg(val string, argIdx int, roPaths *[]string, writableDir *string, writableIdx *int) error {
	if strings.HasSuffix(val, ":ro") {
		p := strings.TrimSuffix(val, ":ro")
		if _, err := os.Stat(p); err != nil {
			return status.Errorf(codes.FailedPrecondition,
				"apptainer read-only --overlay path %q is not accessible: %v", p, err)
		}
		*roPaths = append(*roPaths, p)
		return nil
	}
	info, err := os.Stat(val)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition,
			"apptainer --overlay path %q is not accessible: %v", val, err)
	}
	if !info.IsDir() {
		// Apptainer mounts a squashfs image read-only with or without :ro.
		if info.Mode().IsRegular() && isSquashfsImage(val) {
			*roPaths = append(*roPaths, val)
			return nil
		}
		return status.Error(codes.FailedPrecondition, unsupportedWritableMsg)
	}
	if *writableDir != "" {
		return status.Error(codes.FailedPrecondition,
			"apptainer checkpointing supports at most one writable --overlay directory")
	}
	*writableDir = val
	*writableIdx = argIdx
	return nil
}

// squashfsMagic is the magic number at the start of a squashfs image, little-endian.
const squashfsMagic = "hsqs"

// isSquashfsImage reports whether the file at p starts with the squashfs magic number. The
// caller checks that p is a regular file, and O_NONBLOCK keeps the open from blocking if p
// was replaced with a FIFO since.
func isSquashfsImage(p string) bool {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [len(squashfsMagic)]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return false
	}
	return string(b[:]) == squashfsMagic
}

func detectOverlayBackend(fstype string) string {
	if fstype == "overlay" {
		return "overlay"
	}
	return "fuse-overlayfs"
}

func hasKernelUpperDir(rootMnt mountinfoEntry) bool {
	if rootMnt.FSType != "overlay" {
		return false
	}
	for _, opt := range strings.Split(rootMnt.SuperOpts, ",") {
		if strings.HasPrefix(opt, "upperdir=") {
			return true
		}
	}
	return false
}

func overlayUpperOpt(rootMnt mountinfoEntry) string {
	for _, opt := range strings.Split(rootMnt.SuperOpts, ",") {
		if p, ok := strings.CutPrefix(opt, "upperdir="); ok && p != "" {
			// The kernel escapes ' ', '\t', '\n', '\\' and ',' in an option value.
			return namespaces.UnescapeMountinfo(p)
		}
	}
	return ""
}

func locateSessionUpperDir(starterPID uint32, rootMnt mountinfoEntry) (string, string, error) {
	starterRoot := filepath.Join(procRoot, strconv.FormatUint(uint64(starterPID), 10), "root")

	if rootMnt.FSType == "overlay" {
		if p := overlayUpperOpt(rootMnt); p != "" {
			hostPath := filepath.Join(starterRoot, p)
			if info, err := os.Stat(hostPath); err == nil && info.IsDir() {
				return hostPath, "overlay", nil
			}
		}
	}

	if rootMnt.FSType == "fuse" || rootMnt.FSType == "fuse.fuse-overlayfs" {
		if p := findFuseOverlayfsUpperArg(starterPID); p != "" && onTmpfs(starterPID, filepath.Join("/", p)) {
			hostPath := filepath.Join(starterRoot, p)
			if info, err := os.Stat(hostPath); err == nil && info.IsDir() {
				return hostPath, "fuse-overlayfs", nil
			}
		}
		// Standard Apptainer 1.3+ session tmpfs fallback path.
		for _, rel := range []string{
			"var/lib/apptainer/mnt/session/tmpfs/upper",
			"var/singularity/mnt/session/tmpfs/upper",
		} {
			hostPath := filepath.Join(starterRoot, rel)
			if info, err := os.Stat(hostPath); err == nil && info.IsDir() && onTmpfs(starterPID, filepath.Join("/", rel)) {
				return hostPath, "fuse-overlayfs", nil
			}
		}
	}

	return "", "", status.Errorf(codes.FailedPrecondition,
		"apptainer --writable-tmpfs upperdir could not be located under starter pid %d (root fstype=%q)",
		starterPID, rootMnt.FSType)
}

// liveUpperDir returns the upper directory that the running container uses, as a path
// below /proc/<starterPID>/root. For a kernel overlay root mount the source is the
// upperdir= option of the mount. For fuse-overlayfs the kernel has no record, and the
// source is the command line of the fuse-overlayfs child of starter.
func liveUpperDir(starterPID uint32, rootMnt mountinfoEntry) (string, bool) {
	var p string
	if rootMnt.FSType == "overlay" {
		p = overlayUpperOpt(rootMnt)
	} else {
		p = findFuseOverlayfsUpperArg(starterPID)
	}
	if p == "" {
		return "", false
	}
	return filepath.Join(procRoot, strconv.FormatUint(uint64(starterPID), 10), "root", p), true
}

// checkRecordedUpperDir refuses an upper directory of the launch record that is not the
// upper directory of the running container. os.SameFile compares device and inode, so the
// form of either path does not matter. For fuse-overlayfs both sources are under the job
// user's control: the check finds a record that does not agree with the container, and the
// credentials of RunAsJobUser are the security control.
func checkRecordedUpperDir(recorded string, starterPID uint32, rootMnt mountinfoEntry) error {
	live, ok := liveUpperDir(starterPID, rootMnt)
	if ok {
		a, errA := os.Stat(recorded)
		b, errB := os.Stat(live)
		if errA == nil && errB == nil && os.SameFile(a, b) {
			return nil
		}
	}
	return status.Errorf(codes.FailedPrecondition,
		"apptainer --overlay upper directory %q of the launch record is not the upper directory of the container (live: %q)",
		recorded, live)
}

// onTmpfs reports whether path p, in the mount namespace of pid, is on a tmpfs mount.
// The mount with the longest mount point that is a prefix of p holds p.
func onTmpfs(pid uint32, p string) bool {
	mounts, err := readProcMountinfo(pid)
	if err != nil {
		return false
	}
	var best mountinfoEntry
	for _, m := range mounts {
		prefix := strings.TrimSuffix(m.Mountpoint, "/") + "/"
		if (p == m.Mountpoint || strings.HasPrefix(p, prefix)) && len(m.Mountpoint) >= len(best.Mountpoint) {
			best = m
		}
	}
	return best.FSType == "tmpfs"
}

func findFuseOverlayfsUpperArg(starterPID uint32) string {
	children, err := readProcChildren()
	if err != nil {
		return ""
	}
	for _, pid := range children[starterPID] {
		if readProcComm(pid) != "fuse-overlayfs" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10), "cmdline"))
		if err != nil {
			continue
		}
		for _, tok := range strings.Split(string(raw), "\x00") {
			for _, part := range strings.Split(tok, ",") {
				if p, ok := strings.CutPrefix(part, "upperdir="); ok && p != "" {
					return p
				}
			}
		}
	}
	return ""
}

func validateKernelOverlayOpaque(spec *overlaySpec) error {
	if spec == nil || !spec.KernelNoUserXattr {
		return nil
	}
	if err := overlay.CheckKernelOverlayOpaque(spec.HostUpperPath, spec.skipMounts(), hasCapSysAdminFn()); err != nil {
		return status.Errorf(codes.FailedPrecondition,
			"apptainer kernel overlayfs without userxattr cannot safely checkpoint opaque directories: %v (use fuse-overlayfs or userxattr)",
			err)
	}
	return nil
}

func enforceOverlaySizeLimit(spec *overlaySpec) error {
	size, err := overlay.UpperDirContentSize(spec.HostUpperPath, spec.skipMounts())
	if err != nil {
		return fmt.Errorf("measure apptainer overlay upperdir %s: %w", spec.HostUpperPath, err)
	}
	limit := maxOverlaySize()
	if limit > 0 && size > limit {
		return status.Errorf(codes.FailedPrecondition,
			"apptainer writable overlay holds %d bytes, exceeding limit %d (set %s or write large outputs to a --bind directory)",
			size, limit, overlayMaxSizeEnv)
	}
	spec.UpperBytes = size
	return nil
}
