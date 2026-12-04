package config

import (
	"slices"
	"testing"

	"github.com/spf13/viper"
)

func TestValidateScratchDirs(t *testing.T) {
	for _, ok := range [][]string{
		nil,
		{"/scratch/slurm-%j"},
		{"/scratch/%j", "/scratch/%j.d"}, // one parent
		{"/scratch/slurm-%j", "/local/job-%j-tmp"}, // two parents
		{"/vast/scratch/u/%j-work"},
	} {
		if err := ValidateScratchDirs(ok); err != nil {
			t.Errorf("%q: %v, want valid", ok, err)
		}
	}
	for _, bad := range []string{
		"scratch/slurm-%j",     // relative
		"/scratch/../slurm-%j", // not clean
		"/scratch/slurm-%j/",   // not clean
		"/scratch/slurm",       // no %j
		"/scratch/%j/data",     // %j not in the last component
		"/scratch/%j-%j",       // twice
		"/scratch/%u-%j",       // another '%'
		"/scratch/slurm %j",    // whitespace
		"/%j",                  // in /
		"/tmp/slurm-%j",        // shared parents
		"/var/tmp/%j",
		"/dev/shm/%j",
		"/home/%j",
		"/home/alice/%j",
	} {
		if err := ValidateScratchDirs([]string{bad}); err == nil {
			t.Errorf("%q: valid, want an error", bad)
		}
	}
	if err := ValidateScratchDirs([]string{"/scratch/%j", "/scratch/%j"}); err == nil {
		t.Error("listed twice: valid, want an error")
	}
	// A parent inside another's would be hidden by its view
	if err := ValidateScratchDirs([]string{"/scratch/%j", "/scratch/sub/%j"}); err == nil {
		t.Error("nested parents: valid, want an error")
	}
	if err := ValidateScratchDirs(make([]string, MAX_SCRATCH_DIRS+1)); err == nil {
		t.Error("too many: valid, want an error")
	}
}

// slurm.scratch_dirs can be set from the environment, separated by whitespace
func TestScratchDirsFromEnv(t *testing.T) {
	originalGlobal := Global
	t.Cleanup(func() {
		viper.Reset()
		Global = originalGlobal
		setDefaults()
		bindEnvVars()
	})
	t.Setenv("CEDANA_SLURM_SCRATCH_DIRS", "/scratch/slurm-%j /local/%j")
	t.Setenv("CEDANA_SLURM_SCRATCH_DIRS_MAX_SIZE", "1048576")

	viper.Reset()
	Global = originalGlobal
	setDefaults()
	bindEnvVars()
	if err := Load(Args{ConfigDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/scratch/slurm-%j", "/local/%j"}; !slices.Equal(Global.Slurm.ScratchDirs, want) {
		t.Errorf("scratch_dirs = %q, want %q", Global.Slurm.ScratchDirs, want)
	}
	if Global.Slurm.ScratchDirsMaxSize != 1048576 {
		t.Errorf("scratch_dirs_max_size = %d, want 1048576", Global.Slurm.ScratchDirsMaxSize)
	}
}
