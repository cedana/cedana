//go:build linux

package filesystem

// Scratch directories: per-job directories a site makes in its prolog and removes in its epilog
// (e.g. /scratch/slurm-%j), carried in each checkpoint so that a restored job finds them, with
// their contents, at the paths it knew. cedana-slurm's SPANK plugin passes them down from its
// scratch= and scratch_max_size= arguments, as the slurm subcommands' --scratch-dir and
// --scratch-max-size (scratchSettings).
//
// The contents are archived from the job's directory at dump, and put back in the directory of
// the job restored into before CRIU runs. A job restored into another job ID looks for the old
// path: for a job that may be restored from another (a restore option), the SLURM plugin gives
// the job a view of each parent (a tmpfs, namespaces.IsScratchView) holding the job's own
// directories, and the restore adds a symlink to the current one at each path it had before. The
// job's environment is never changed, and nothing is left on the node.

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

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"github.com/cedana/cedana/plugins/slurm/internal/namespaces"
	slurm_keys "github.com/cedana/cedana/plugins/slurm/pkg/keys"
	"github.com/rs/zerolog/log"
	"github.com/spf13/afero"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// Lists the scratch directories whose contents are in the dump
	SCRATCH_DIRS_FILE    = "scratch_dirs.json"
	SCRATCH_DIRS_VERSION = 1
	SCRATCH_DIRS_PREFIX  = "scratch_dir"

	SCRATCH_DIRS_MAX_SIZE = 10 << 30 // without --scratch-max-size

	SCRATCH_DIR_JOB_ID = "%j" // stands for the job ID in a pattern
)

// ScratchSettings are the job's scratch directories: their patterns, and the most bytes of their
// contents a checkpoint carries (0: the default)
type ScratchSettings struct {
	Patterns []string
	MaxSize  uint64
}

// ValidateScratchDir checks a pattern is an absolute, clean path with %j once, in its last
// component, and no other '%'. Where it may be is cedana-slurm's SPANK plugin's to check, as it
// mounts the job's view of the parent.
func ValidateScratchDir(pattern string) error {
	if !filepath.IsAbs(pattern) || filepath.Clean(pattern) != pattern {
		return fmt.Errorf("%q is not a clean absolute path", pattern)
	}
	if strings.Count(pattern, "%") != 1 || strings.Count(filepath.Base(pattern), SCRATCH_DIR_JOB_ID) != 1 {
		return fmt.Errorf("%q must have %s once, in its last component, and no other '%%'", pattern, SCRATCH_DIR_JOB_ID)
	}
	return nil
}

func expandPattern(pattern string, jobID uint32) string {
	return strings.Replace(pattern, SCRATCH_DIR_JOB_ID, strconv.FormatUint(uint64(jobID), 10), 1)
}

// patternMatches tells whether path is pattern for some job ID
func patternMatches(pattern, path string) bool {
	if filepath.Dir(path) != filepath.Dir(pattern) {
		return false
	}
	prefix, suffix, _ := strings.Cut(filepath.Base(pattern), SCRATCH_DIR_JOB_ID)
	id, ok := strings.CutPrefix(filepath.Base(path), prefix)
	if !ok {
		return false
	}
	id, ok = strings.CutSuffix(id, suffix)
	return ok && id != "" && strings.Trim(id, "0123456789") == ""
}

type scratchDirs struct {
	Version int          `json:"version"`
	Dirs    []scratchDir `json:"dirs"`
}

type scratchDir struct {
	Pattern string `json:"pattern"`
	// Every path the directory has had, the current one first: the program may know any of them
	Paths   []string `json:"paths"`
	Archive string   `json:"archive"`
}

// scratchSettings is the job's scratch directories, which the slurm subcommand puts in ctx from its
// flags (none without --scratch-dir)
func scratchSettings(ctx context.Context) ScratchSettings {
	settings, _ := ctx.Value(slurm_keys.SCRATCH_CONTEXT_KEY).(ScratchSettings)
	if settings.MaxSize == 0 {
		settings.MaxSize = SCRATCH_DIRS_MAX_SIZE
	}
	return settings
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

// DumpScratchDirs carries the contents of the job's scratch directories in the dump, with the
// paths they have had. Does nothing for a job without any.
func DumpScratchDirs(next types.Dump) types.Dump {
	return func(ctx context.Context, opts types.Opts, resp *daemon.DumpResp, req *daemon.DumpReq) (code func() <-chan int, err error) {
		settings := scratchSettings(ctx)
		patterns := settings.Patterns
		if len(patterns) == 0 {
			return next(ctx, opts, resp, req)
		}

		details := req.GetDetails().GetSlurm()
		pid, jobID := details.GetPID(), details.GetJobID()
		uid, err := jobUID(pid)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get the user of the job's process %d: %v", pid, err)
		}
		engineTmp, _ := os.Stat(os.TempDir()) // nil if missing: then none of it is in a directory
		rules := scratchRules(uid, engineTmp, nil)

		var dirs []scratchDir
		var total uint64
		for _, pattern := range patterns {
			current := expandPattern(pattern, jobID)
			info, err := os.Lstat(pathInJob(pid, current))
			if errors.Is(err, fs.ErrNotExist) {
				continue // the site made none for this job
			}
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to stat scratch directory %s: %v", current, err)
			}
			if !info.IsDir() {
				return nil, status.Errorf(codes.FailedPrecondition, "scratch directory %s is not a directory", current)
			}
			// Its restore would refuse the same: fail now, while the job can still run on
			if err := noMountsBelow(pid, current); err != nil {
				return nil, status.Error(codes.FailedPrecondition, err.Error())
			}

			paths, err := pathsOf(pid, pattern, current)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to read the earlier paths of %s: %v", current, err)
			}

			// Best effort, as the job is still running; the archive itself keeps to the limit
			size, err := contentSize(pathInJob(pid, current), rules)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to get size of scratch directory %s: %v", current, unreadable(err))
			}
			total += size

			dirs = append(dirs, scratchDir{
				Pattern: pattern,
				Paths:   paths,
				Archive: fmt.Sprintf("%s-%d.tar", SCRATCH_DIRS_PREFIX, len(dirs)),
			})
		}
		if len(dirs) == 0 {
			return next(ctx, opts, resp, req)
		}

		max := settings.MaxSize
		if total > max {
			return nil, status.Errorf(codes.FailedPrecondition,
				"the job's scratch directories hold %d bytes, more than the %d a checkpoint carries (scratch_max_size= in plugstack.conf)", total, max)
		}

		if opts.DumpFs == nil {
			return nil, status.Error(codes.FailedPrecondition, "dump filesystem is nil, cannot save scratch directories")
		}
		if err := saveScratchDirs(opts.DumpFs, dirs); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to save scratch directories to dump: %v", err)
		}

		// As with the private mounts: post-dump, with the job still frozen
		dumpFs := opts.DumpFs
		opts.CRIUCallback.Include(&criu_client.NotifyCallback{
			PostDumpFunc: func(ctx context.Context, _ *criu_proto.CriuOpts) error {
				left := max
				for _, d := range dirs {
					others := 0
					written, err := archiveToDump(dumpFs, d.Archive, pathInJob(pid, d.Paths[0]), left, scratchRules(uid, engineTmp, &others))
					if err != nil {
						return fmt.Errorf("failed to dump scratch directory %s: %w", d.Paths[0], unreadable(err))
					}
					if others > 0 {
						log.Warn().Str("dir", d.Paths[0]).Int("count", others).
							Msg("left out of the dump: entries the job's user doesn't own, which its restore couldn't put back")
					}
					left -= written
				}
				return nil
			},
		})

		return next(ctx, opts, resp, req)
	}
}

// unreadable says why reading a directory as root may be refused
func unreadable(err error) error {
	if errors.Is(err, fs.ErrPermission) && os.Geteuid() == 0 {
		return fmt.Errorf("%w (root can't read it: is it on a root-squashed filesystem? Then dump as the job's user, with slurm.unprivileged)", err)
	}
	return err
}

// pathsOf is current, then the earlier paths of the directory: in a job restored from another, the
// symlinks to it in the job's view of its parent. Only names that match the pattern and point
// exactly at current count.
func pathsOf(pid uint32, pattern, current string) ([]string, error) {
	paths := []string{current}
	parent := filepath.Dir(current)
	view, err := namespaces.IsScratchView(pid, parent)
	if err != nil || !view {
		return paths, err
	}
	entries, err := os.ReadDir(pathInJob(pid, parent))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		path := filepath.Join(parent, e.Name())
		if e.Type()&fs.ModeSymlink == 0 || path == current || !patternMatches(pattern, path) {
			continue
		}
		if target, err := os.Readlink(pathInJob(pid, path)); err == nil && target == current {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// RestoreScratchDirs puts back the contents of the scratch directories in the dump, into the
// directories of the job restored into, and makes every earlier path lead there. Checks all before
// touching any. Does nothing if the dump has none.
func RestoreScratchDirs(next types.Restore) types.Restore {
	return func(ctx context.Context, opts types.Opts, resp *daemon.RestoreResp, req *daemon.RestoreReq) (code func() <-chan int, err error) {
		if opts.DumpFs == nil {
			return next(ctx, opts, resp, req)
		}
		dirs, err := loadScratchDirs(opts.DumpFs)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to load scratch directories from dump: %v", err)
		}
		if len(dirs) == 0 {
			return next(ctx, opts, resp, req)
		}

		details := req.GetDetails().GetSlurm()
		pid, jobID := details.GetPID(), details.GetJobID()
		if pid == 0 {
			return nil, status.Errorf(codes.FailedPrecondition,
				"dump has scratch directories, but no process of slurm job %d was found to restore them through", jobID)
		}
		uid, err := jobUID(pid)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get the user of the job's process %d: %v", pid, err)
		}
		patterns := scratchSettings(ctx).Patterns
		keep := restoreReads(req.GetPath())
		for _, d := range dirs {
			if err := checkRestorable(d, patterns, pid, jobID, uid, keep); err != nil {
				return nil, status.Error(codes.FailedPrecondition, err.Error())
			}
		}

		for _, d := range dirs {
			current := expandPattern(d.Pattern, jobID)
			if err := emptyDir(pathInJob(pid, current)); err != nil {
				return nil, status.Errorf(codes.FailedPrecondition, "scratch directory %s: %v", current, err)
			}
			archive, err := opts.DumpFs.Open(d.Archive)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to open %s from dump: %v", d.Archive, err)
			}
			err = extractDir(archive, pathInJob(pid, current))
			archive.Close()
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to restore scratch directory %s: %v", current, err)
			}
			for _, path := range d.Paths {
				if path == current {
					continue
				}
				if err := os.Symlink(current, pathInJob(pid, path)); err != nil {
					return nil, status.Errorf(codes.Internal, "failed to make %s lead to %s: %v", path, current, err)
				}
				log.Debug().Str("path", path).Str("dir", current).Msg("earlier path of the scratch directory")
			}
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

// checkRestorable tells why the directory can't be restored into the job, if it can't. keep are
// paths the restore needs, which must not be in the directory, as it is emptied first.
func checkRestorable(d scratchDir, patterns []string, pid, jobID, uid uint32, keep []string) error {
	configured := false
	for _, p := range patterns {
		configured = configured || p == d.Pattern
	}
	if !configured {
		return fmt.Errorf("the checkpoint has scratch directory %s, which plugstack.conf's scratch= arguments don't list on this node", d.Pattern)
	}
	current := expandPattern(d.Pattern, jobID)

	info, err := os.Lstat(pathInJob(pid, current))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the checkpoint has the contents of scratch directory %s, but job %d has no %s to restore them into (does the site's prolog make it on this node?)", d.Pattern, jobID, current)
	}
	if err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !info.IsDir() || !ok || st.Uid != uid {
		return fmt.Errorf("%s is not a directory of the job's user", current)
	}
	if err := noMountsBelow(pid, current); err != nil {
		return err
	}
	for _, path := range keep {
		if within(path, info) {
			return fmt.Errorf("%s, which the restore reads the checkpoint from, is in scratch directory %s, which the restore empties first: keep the checkpoint and TMPDIR outside the scratch directories", path, current)
		}
	}

	earlier := false
	for _, path := range d.Paths {
		if !patternMatches(d.Pattern, path) {
			return fmt.Errorf("the checkpoint lists %s as a path of scratch directory %s, which doesn't match it", path, d.Pattern)
		}
		if path == current {
			continue
		}
		earlier = true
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
			return fmt.Errorf("the job restored from the checkpoint knows %s by an earlier path, but job %d has no view of %s (is the scratch= argument on the cedana plugin's line in plugstack.conf?)",
				current, jobID, parent)
		}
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

func saveScratchDirs(dumpFs afero.Fs, dirs []scratchDir) error {
	file, err := dumpFs.Create(SCRATCH_DIRS_FILE)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewEncoder(file).Encode(scratchDirs{Version: SCRATCH_DIRS_VERSION, Dirs: dirs})
}

func loadScratchDirs(dumpFs afero.Fs) ([]scratchDir, error) {
	file, err := dumpFs.Open(SCRATCH_DIRS_FILE)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var manifest scratchDirs
	if err := json.NewDecoder(file).Decode(&manifest); err != nil {
		return nil, err
	}
	if manifest.Version != SCRATCH_DIRS_VERSION {
		return nil, fmt.Errorf("%s has version %d; this Cedana reads version %d", SCRATCH_DIRS_FILE, manifest.Version, SCRATCH_DIRS_VERSION)
	}
	for _, d := range manifest.Dirs {
		if ValidateScratchDir(d.Pattern) != nil || len(d.Paths) == 0 {
			return nil, fmt.Errorf("%s lists an invalid scratch directory %+v", SCRATCH_DIRS_FILE, d)
		}
	}
	return manifest.Dirs, nil
}

// jobUID is the real user the job's process runs as, from its status. (Not the owner of
// /proc/<pid>, which the kernel shows as root for a process that isn't dumpable.)
func jobUID(pid uint32) (uint32, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				break
			}
			uid, err := strconv.ParseUint(fields[0], 10, 32)
			if err != nil {
				return 0, fmt.Errorf("bad Uid line in the status of process %d: %q", pid, line)
			}
			return uint32(uid), nil
		}
	}
	return 0, fmt.Errorf("no Uid line in the status of process %d", pid)
}
