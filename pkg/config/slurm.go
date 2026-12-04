package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
)

// SCRATCH_DIR_JOB_ID stands for the job ID in a slurm.scratch_dirs pattern
const SCRATCH_DIR_JOB_ID = "%j"

// Parents a scratch directory may not be in, nor anywhere under /home: on a restore, the job's
// view of the parent holds only its own directories, so the parent must hold only per-job
// directories. The SLURM plugin applies the same rules.
var refusedScratchParents = map[string]bool{
	"/": true, "/tmp": true, "/var/tmp": true, "/dev/shm": true, "/run": true, "/home": true,
	"/root": true, "/proc": true, "/sys": true, "/dev": true, "/etc": true, "/usr": true, "/var": true,
	"/boot": true,
}

// MAX_SCRATCH_DIRS is how many slurm.scratch_dirs the SLURM plugin takes
const MAX_SCRATCH_DIRS = 8

// ValidateScratchDirs checks slurm.scratch_dirs: each an absolute, clean path with %j once, in
// its last component, and no other '%' or whitespace, in an allowed parent, listed once, and no
// parent inside another's
func ValidateScratchDirs(patterns []string) error {
	if len(patterns) > MAX_SCRATCH_DIRS {
		return fmt.Errorf("slurm.scratch_dirs: %d patterns, at most %d", len(patterns), MAX_SCRATCH_DIRS)
	}
	for i, pattern := range patterns {
		if err := validateScratchDir(pattern); err != nil {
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

func validateScratchDir(pattern string) error {
	if !filepath.IsAbs(pattern) || filepath.Clean(pattern) != pattern {
		return fmt.Errorf("%q is not a clean absolute path", pattern)
	}
	if strings.ContainsFunc(pattern, unicode.IsSpace) {
		return fmt.Errorf("%q has whitespace", pattern)
	}
	if strings.Count(pattern, "%") != 1 || strings.Count(filepath.Base(pattern), SCRATCH_DIR_JOB_ID) != 1 {
		return fmt.Errorf("%q must have %s once, in its last component, and no other '%%'", pattern, SCRATCH_DIR_JOB_ID)
	}
	parent := filepath.Dir(pattern)
	if refusedScratchParents[parent] || strings.HasPrefix(parent, "/home/") {
		return fmt.Errorf("%q is in %s, which holds more than per-job directories", pattern, parent)
	}
	return nil
}
