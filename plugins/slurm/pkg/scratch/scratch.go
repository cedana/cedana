// Package scratch holds the rules for slurm.scratch_dirs: per-job directories a site's Prolog
// makes and its Epilog removes, given as patterns such as /scratch/slurm-%j.
//
// The rules are shared: the SLURM plugin and cedana-slurm's setup use this package, and
// cedana-slurm's SPANK plugin (spank/cedana.c) has its own copy of Validate's rules, MAX_DIRS
// and VIEW_SOURCE, which must stay in step with these.
package scratch

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

// JOB_ID stands for the job ID in a pattern
const JOB_ID = "%j"

// MAX_DIRS is how many patterns the SPANK plugin takes
const MAX_DIRS = 8

// VIEW_SOURCE is the source of the tmpfs the SPANK plugin mounts over the parent of a job's
// scratch directories, for a job that may be restored from another (the job's view of that
// parent). It's Cedana's, not the job's.
const VIEW_SOURCE = "cedana-scratch"

// Parents a scratch directory may not be in, nor anywhere under /home: on a restore, the job's
// view of the parent holds only its own directories, so the parent must hold only per-job
// directories.
var refusedParents = map[string]bool{
	"/": true, "/tmp": true, "/var/tmp": true, "/dev/shm": true, "/run": true, "/home": true,
	"/root": true, "/proc": true, "/sys": true, "/dev": true, "/etc": true, "/usr": true, "/var": true,
	"/boot": true,
}

// Validate checks slurm.scratch_dirs: each an absolute, clean path with %j once, in its last
// component, and no other '%' or whitespace, in an allowed parent, listed once, and no parent
// inside another's
func Validate(patterns []string) error {
	if len(patterns) > MAX_DIRS {
		return fmt.Errorf("slurm.scratch_dirs: %d patterns, at most %d", len(patterns), MAX_DIRS)
	}
	for i, pattern := range patterns {
		if err := validate(pattern); err != nil {
			return fmt.Errorf("slurm.scratch_dirs: %w", err)
		}
		for _, other := range patterns[:i] {
			if pattern == other {
				return fmt.Errorf("slurm.scratch_dirs: %q is listed twice", pattern)
			}
			a, b := filepath.Dir(pattern), filepath.Dir(other)
			if strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return fmt.Errorf("slurm.scratch_dirs: %q and %q have one parent inside the other's", pattern, other)
			}
		}
	}
	return nil
}

func validate(pattern string) error {
	if !filepath.IsAbs(pattern) || filepath.Clean(pattern) != pattern {
		return fmt.Errorf("%q is not a clean absolute path", pattern)
	}
	if strings.ContainsFunc(pattern, unicode.IsSpace) {
		return fmt.Errorf("%q has whitespace", pattern)
	}
	if strings.Count(pattern, "%") != 1 || strings.Count(filepath.Base(pattern), JOB_ID) != 1 {
		return fmt.Errorf("%q must have %s once, in its last component, and no other '%%'", pattern, JOB_ID)
	}
	parent := filepath.Dir(pattern)
	if refusedParents[parent] || strings.HasPrefix(parent, "/home/") {
		return fmt.Errorf("%q is in %s, which holds more than per-job directories", pattern, parent)
	}
	return nil
}

// Expand is pattern for the job jobID
func Expand(pattern string, jobID uint32) string {
	return strings.Replace(pattern, JOB_ID, strconv.FormatUint(uint64(jobID), 10), 1)
}

// Matches tells whether path is pattern for some job ID
func Matches(pattern, path string) bool {
	if filepath.Dir(path) != filepath.Dir(pattern) {
		return false
	}
	prefix, suffix, _ := strings.Cut(filepath.Base(pattern), JOB_ID)
	id, ok := strings.CutPrefix(filepath.Base(path), prefix)
	if !ok {
		return false
	}
	id, ok = strings.CutSuffix(id, suffix)
	return ok && id != "" && strings.Trim(id, "0123456789") == ""
}
