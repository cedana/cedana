//go:build linux

package filesystem

// The scratch directory: a per-job directory a site makes in its prolog and removes in its epilog
// (e.g. /scratch/slurm-%j), carried in each checkpoint so that a restored job finds it, with its
// contents, at the path it knew. cedana-slurm's SPANK plugin passes its pattern down from its
// scratch_dir= and scratch_dir_max_size= arguments, which the slurm subcommands' --scratch-dir and
// --scratch-dir-max-size put in the request's Slurm details.
//
// The dump archives the job's directory, with a manifest of the pattern and the job IDs the
// directory has been known under. The restore empties the directory of the job restored into,
// puts the contents back before CRIU runs and, for a job restored into another job ID, adds a
// symlink to it at each earlier job's path. That path is in the job's view of the parent (a tmpfs,
// namespaces.IsScratchView), which cedana-slurm's plugin mounts for a named job or one with a
// restore option. The job's environment is never changed, and nothing is left on the node.
//
// What this relies on: one pattern, the same at dump and restore; and the real path, with no
// symlink on the way, as the view and the mounts beneath the directory are found by that path in
// the kernel's mount table.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/profiling"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/slurm/internal/namespaces"
	"github.com/rs/zerolog/log"
	"github.com/shirou/gopsutil/v4/process"
	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	SCRATCH_DIR_FILE     = "scratch_dir.json" // the manifest
	SCRATCH_DIR_VERSION  = 1
	SCRATCH_DIR_ARCHIVE  = "scratch_dir.tar"
	SCRATCH_DIR_MAX_SIZE = 10 << 30 // when the request sets none

	SCRATCH_DIR_JOB_ID = "%j" // stands for the job ID in a pattern
)

// scratchManifest is what the dump knows of the directory. Job IDs rather than paths: every path a
// restore touches is built from the request's pattern.
type scratchManifest struct {
	Version int    `json:"version"`
	Pattern string `json:"pattern"`
	// The dumped job's ID, then each earlier job the directory was known under
	JobIDs []uint32 `json:"job_ids"`
}

// validateScratchDir checks what expandPattern and jobIDOf need: an absolute, clean path with %j
// once, in its last component, and no other '%'.
func validateScratchDir(pattern string) error {
	if !filepath.IsAbs(pattern) || filepath.Clean(pattern) != pattern {
		return fmt.Errorf("scratch directory %q is not a clean absolute path", pattern)
	}
	if strings.Count(pattern, "%") != 1 || strings.Count(filepath.Base(pattern), SCRATCH_DIR_JOB_ID) != 1 {
		return fmt.Errorf("scratch directory %q must have %s once, in its last component, and no other '%%'", pattern, SCRATCH_DIR_JOB_ID)
	}
	return nil
}

func expandPattern(pattern string, jobID uint32) string {
	return strings.Replace(pattern, SCRATCH_DIR_JOB_ID, strconv.FormatUint(uint64(jobID), 10), 1)
}

// jobIDOf is the job ID in name, the last component of a path of the pattern, if it is exactly one:
// plain decimal digits, as expandPattern writes them, so slurm-007 is not job 7.
func jobIDOf(pattern, name string) (uint32, bool) {
	prefix, suffix, _ := strings.Cut(filepath.Base(pattern), SCRATCH_DIR_JOB_ID)
	digits, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return 0, false
	}
	if digits, ok = strings.CutSuffix(digits, suffix); !ok {
		return 0, false
	}
	id, err := strconv.ParseUint(digits, 10, 32)
	if err != nil || strconv.FormatUint(id, 10) != digits {
		return 0, false
	}
	return uint32(id), true
}

// scratchRules is what goes into the archive of a scratch directory: what the job's user owns,
// and none of Cedana's own (notArchived). The directory may be writable by others (e.g. mode 777):
// their files would make the restore, as the job's user, fail, and would end up in a checkpoint the
// job's user owns. Counts what of others' it leaves out, if others isn't nil.
func scratchRules(uid uint32, engineTmp fs.FileInfo, others *int) skipFunc {
	cedanas := notArchived(engineTmp)
	return func(rel string, info fs.FileInfo) bool {
		if cedanas(rel, info) {
			return true
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != uid {
			if others != nil {
				*others++
			}
			return true
		}
		return false
	}
}

// DumpScratchDir carries the contents of the job's scratch directory in the dump. Does nothing for
// a job without one.
func DumpScratchDir(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		details := req.GetDetails().GetSlurm()
		pattern := details.GetScratchDir()
		if pattern == "" {
			return next(ctx, opts, resp, req)
		}
		if err := validateScratchDir(pattern); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		pid, jobID := details.GetPID(), details.GetJobID()
		uid, err := jobUID(pid)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get the user of the job's process %d: %v", pid, err)
		}
		current := expandPattern(pattern, jobID)
		if err := noSymlinkOnTheWay(pid, current); err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		info, err := os.Lstat(pathInJob(pid, current))
		if errors.Is(err, fs.ErrNotExist) {
			return next(ctx, opts, resp, req) // the site made none for this job
		}
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to stat scratch directory %s: %v", current, err)
		}
		// Its restore would refuse the same: fail now, while the job can still run on
		if err := jobUserDir(info, uid, current); err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		if err := noMountsBelow(pid, current); err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}

		jobIDs, err := knownJobIDs(pid, pattern, current, jobID)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to read the earlier paths of %s: %v", current, err)
		}

		engineTmp, _ := os.Stat(os.TempDir()) // nil if missing: then none of it is in a directory
		max := details.GetScratchDirMaxSize()
		if max == 0 {
			max = SCRATCH_DIR_MAX_SIZE
		}
		// Best effort, as the job is still running; the archive itself keeps to the limit
		size, err := contentSize(pathInJob(pid, current), scratchRules(uid, engineTmp, nil))
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get size of scratch directory %s: %v", current, err)
		}
		if size > max {
			return nil, status.Errorf(codes.FailedPrecondition,
				"the job's scratch directory holds %d bytes, more than the %d a checkpoint carries (scratch_dir_max_size= in plugstack.conf)", size, max)
		}

		if opts.DumpFs == nil {
			return nil, status.Error(codes.FailedPrecondition, "dump filesystem is nil, cannot save the scratch directory")
		}
		manifest := scratchManifest{Version: SCRATCH_DIR_VERSION, Pattern: pattern, JobIDs: jobIDs}
		if err := saveScratchManifest(opts.DumpFs, manifest); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to save the scratch directory to dump: %v", err)
		}

		// As with the private mounts: post-dump, with the job still frozen
		dumpFs := opts.DumpFs
		opts.CRIUCallback.Include(&criu_client.NotifyCallback{
			PostDumpFunc: func(ctx context.Context, _ *criu_proto.CriuOpts) error {
				others := 0
				start := time.Now()
				written, err := archiveToDump(dumpFs, SCRATCH_DIR_ARCHIVE, pathInJob(pid, current), max, scratchRules(uid, engineTmp, &others))
				profiling.AddStep(ctx, "scratch directory dump", start, int64(written), err)
				if err != nil {
					return fmt.Errorf("failed to dump scratch directory %s: %w", current, err)
				}
				if others > 0 {
					log.Ctx(ctx).Warn().Str("dir", current).Int("count", others).
						Msg("left out of the dump: entries the job's user doesn't own, which its restore couldn't put back")
				}
				return nil
			},
		})

		return next(ctx, opts, resp, req)
	}
}

// knownJobIDs is jobID, then the earlier jobs the directory has been known under: in a job
// restored from another, a symlink to it in the job's view of its parent, at an earlier job's path.
func knownJobIDs(pid uint32, pattern, current string, jobID uint32) ([]uint32, error) {
	ids := []uint32{jobID}
	parent := filepath.Dir(current)
	view, err := namespaces.IsScratchView(pid, parent)
	if err != nil || !view {
		return ids, err
	}
	entries, err := os.ReadDir(pathInJob(pid, parent))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		id, ok := jobIDOf(pattern, e.Name())
		if !ok || id == jobID || e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		if target, err := os.Readlink(pathInJob(pid, filepath.Join(parent, e.Name()))); err == nil && target == current {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// RestoreScratchDir puts back the contents of the scratch directory in the dump, into the
// directory of the job restored into, and makes each earlier job's path lead there. Checks
// everything before touching anything. Does nothing if the dump has none.
func RestoreScratchDir(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		if opts.DumpFs == nil {
			return next(ctx, opts, resp, req)
		}
		manifest, err := loadScratchManifest(opts.DumpFs)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to load the scratch directory from dump: %v", err)
		}
		if manifest == nil {
			return next(ctx, opts, resp, req)
		}

		details := req.GetDetails().GetSlurm()
		pid, jobID := details.GetPID(), details.GetJobID()
		if pid == 0 {
			return nil, status.Errorf(codes.FailedPrecondition,
				"dump has a scratch directory, but no process of slurm job %d was found to restore it through", jobID)
		}
		uid, err := jobUID(pid)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get the user of the job's process %d: %v", pid, err)
		}
		pattern := details.GetScratchDir()
		if err := checkRestorable(*manifest, pattern, pid, jobID, uid, restoreReads(req.GetPath())); err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}

		archive, err := opts.DumpFs.Open(SCRATCH_DIR_ARCHIVE)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "the dump has the scratch directory's manifest but not its archive %s: %v", SCRATCH_DIR_ARCHIVE, err)
		}
		defer archive.Close()

		current := expandPattern(pattern, jobID)
		if err := emptyDir(pathInJob(pid, current)); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "scratch directory %s: %v", current, err)
		}
		if err := extractDir(archive, pathInJob(pid, current)); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to restore scratch directory %s: %v", current, err)
		}
		for _, id := range manifest.JobIDs {
			if id == jobID {
				continue
			}
			path := expandPattern(pattern, id)
			if err := os.Symlink(current, pathInJob(pid, path)); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to make %s lead to %s: %v", path, current, err)
			}
			log.Ctx(ctx).Debug().Str("path", path).Str("dir", current).Msg("earlier path of the scratch directory")
		}

		return next(ctx, opts, resp, req)
	}
}

// restoreReads is what a restore reads the checkpoint at path from: where the engine stages it, and
// the checkpoint itself if it is on this node (a path, absolute or from the working directory, not
// a URI)
func restoreReads(path string) []string {
	reads := []string{os.TempDir()}
	if path != "" && !strings.Contains(path, "://") {
		if abs, err := filepath.Abs(path); err == nil {
			if _, err := os.Stat(abs); err == nil {
				reads = append(reads, abs)
			}
		}
	}
	return reads
}

// checkRestorable tells why the checkpoint's directory can't be restored into the job, if it can't.
// keep are paths the restore needs, which must not be in the directory, as it is emptied first.
func checkRestorable(m scratchManifest, pattern string, pid, jobID, uid uint32, keep []string) error {
	if m.Pattern != pattern {
		return fmt.Errorf("the checkpoint has scratch directory %s, which plugstack.conf's scratch_dir= doesn't name on this node", m.Pattern)
	}
	current := expandPattern(pattern, jobID)
	if err := noSymlinkOnTheWay(pid, current); err != nil {
		return err
	}
	info, err := os.Lstat(pathInJob(pid, current))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the checkpoint has the contents of scratch directory %s, but job %d has no %s to restore them into (does the site's prolog make it on this node?)", pattern, jobID, current)
	}
	if err != nil {
		return err
	}
	if err := jobUserDir(info, uid, current); err != nil {
		return err
	}
	if err := noMountsBelow(pid, current); err != nil {
		return err
	}
	for _, path := range keep {
		if within(path, info) {
			return fmt.Errorf("%s, which the restore reads the checkpoint from, is in scratch directory %s, which the restore empties first: keep the checkpoint and TMPDIR outside the scratch directory", path, current)
		}
	}

	earlier := false
	for _, id := range m.JobIDs {
		if id == jobID {
			continue
		}
		earlier = true
		path := expandPattern(pattern, id)
		if _, err := os.Lstat(pathInJob(pid, path)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s, an earlier path of %s, is already taken in the job's view", path, current)
		}
	}
	if earlier {
		parent := filepath.Dir(current)
		view, err := namespaces.IsScratchView(pid, parent)
		if err != nil {
			return err
		}
		if !view {
			return fmt.Errorf("the job restored from the checkpoint knows %s by an earlier path, but job %d has no view of %s (is the scratch_dir= argument on the cedana plugin's line in plugstack.conf?)",
				current, jobID, parent)
		}
	}
	return nil
}

// noSymlinkOnTheWay refuses a symlink in any directory on the way to current, in the job's root:
// the mounts that matter are found by current's path, which a symlink would make another.
// Top down, so each check sees only real directories above it.
func noSymlinkOnTheWay(pid uint32, current string) error {
	var dirs []string
	for dir := filepath.Dir(current); dir != "/"; dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		info, err := os.Lstat(pathInJob(pid, dirs[i]))
		if errors.Is(err, fs.ErrNotExist) {
			return nil // nor anything below it, which the callers find
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink, on the way to scratch directory %s: scratch_dir= must name the real path", dirs[i], current)
		}
	}
	return nil
}

// jobUserDir fails unless info, the scratch directory current, is a directory of the job's user,
// which the restore needs to put the contents back.
func jobUserDir(info fs.FileInfo, uid uint32, current string) error {
	if st, ok := info.Sys().(*syscall.Stat_t); !info.IsDir() || !ok || st.Uid != uid {
		return fmt.Errorf("%s is not a directory of the job's user", current)
	}
	return nil
}

// noMountsBelow refuses a scratch directory with anything mounted beneath it. A checkpoint
// carries only what is on the directory's own filesystem, and a restore empties the directory,
// which would remove files of whatever is mounted there that no checkpoint could put back.
func noMountsBelow(pid uint32, current string) error {
	below, err := namespaces.MountsBelow(pid, current)
	if err != nil {
		return fmt.Errorf("failed to read the mounts of the job's process %d: %w", pid, err)
	}
	if len(below) > 0 {
		return fmt.Errorf("scratch directory %s has %s mounted beneath it, which a checkpoint can't carry", current, strings.Join(below, ", "))
	}
	return nil
}

// within tells whether path is dir or anywhere inside it, by identity, as the two may be reached
// by different paths (dir through the job's root). A path that doesn't exist counts by the
// nearest parent that does.
func within(path string, dir fs.FileInfo) bool {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(info, dir) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

// emptyDir removes what is in dir, e.g. left by an earlier attempt of the job whose epilog didn't
// run: only the checkpoint's contents go with the restored job. Through dir's descriptor, so no
// symlink in it leads elsewhere. An entry that can't be removed (another user's, in a directory
// writable by others) is named in the error.
func emptyDir(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := root.RemoveAll(e.Name()); err != nil {
			return fmt.Errorf("can't remove %s, left from before, to restore the checkpoint's contents: %w", e.Name(), err)
		}
	}
	if len(entries) > 0 {
		log.Info().Str("dir", dir).Int("count", len(entries)).Msg("removed what was left in the scratch directory")
	}
	return nil
}

func saveScratchManifest(dumpFs afero.Fs, m scratchManifest) error {
	file, err := dumpFs.Create(SCRATCH_DIR_FILE)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewEncoder(file).Encode(m)
}

// loadScratchManifest is the dump's manifest, nil if it has none. Refuses one the restore can't
// rely on, before anything is touched.
func loadScratchManifest(dumpFs afero.Fs) (*scratchManifest, error) {
	file, err := dumpFs.Open(SCRATCH_DIR_FILE)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var m scratchManifest
	if err := json.NewDecoder(file).Decode(&m); err != nil {
		return nil, err
	}
	if m.Version != SCRATCH_DIR_VERSION {
		return nil, fmt.Errorf("%s has version %d; this Cedana reads version %d", SCRATCH_DIR_FILE, m.Version, SCRATCH_DIR_VERSION)
	}
	if err := validateScratchDir(m.Pattern); err != nil {
		return nil, fmt.Errorf("%s: %w", SCRATCH_DIR_FILE, err)
	}
	if len(m.JobIDs) == 0 {
		return nil, fmt.Errorf("%s lists no job ID", SCRATCH_DIR_FILE)
	}
	seen := make(map[uint32]bool, len(m.JobIDs))
	for _, id := range m.JobIDs {
		if seen[id] {
			return nil, fmt.Errorf("%s lists job %d twice", SCRATCH_DIR_FILE, id)
		}
		seen[id] = true
	}
	return &m, nil
}

// jobUID is the real user the job's process runs as. (Not the owner of /proc/<pid>, which the
// kernel shows as root for a process that isn't dumpable.)
func jobUID(pid uint32) (uint32, error) {
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return 0, err
	}
	uids, err := p.Uids()
	if err != nil {
		return 0, err
	}
	return uids[0], nil
}
