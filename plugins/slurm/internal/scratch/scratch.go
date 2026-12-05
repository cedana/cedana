// Package scratch is the form of a scratch directory pattern: a per-job directory a site's Prolog
// makes and its Epilog removes, such as /scratch/slurm-%j. The patterns come from cedana-slurm's
// SPANK plugin (its scratch= arguments), which also owns the rules about where they may be, as it
// mounts the job's view of their parents. This package checks only what Expand and Matches need.
package scratch

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// JOB_ID stands for the job ID in a pattern
const JOB_ID = "%j"

// Settings are the job's scratch directories: their patterns, and the most bytes of their contents
// a checkpoint carries (0: the default)
type Settings struct {
	Patterns []string
	MaxSize  uint64
}

// VIEW_SOURCE is the source of the tmpfs the SPANK plugin mounts over the parent of a job's
// scratch directories, for a job that may be restored from another (the job's view of that
// parent). It's Cedana's, not the job's.
const VIEW_SOURCE = "cedana-scratch"

// Validate checks a pattern is an absolute, clean path with %j once, in its last component, and no
// other '%'
func Validate(pattern string) error {
	if !filepath.IsAbs(pattern) || filepath.Clean(pattern) != pattern {
		return fmt.Errorf("%q is not a clean absolute path", pattern)
	}
	if strings.Count(pattern, "%") != 1 || strings.Count(filepath.Base(pattern), JOB_ID) != 1 {
		return fmt.Errorf("%q must have %s once, in its last component, and no other '%%'", pattern, JOB_ID)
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
