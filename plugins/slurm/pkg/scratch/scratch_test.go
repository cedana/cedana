package scratch

import "testing"

func TestValidate(t *testing.T) {
	for _, ok := range [][]string{
		nil,
		{"/scratch/slurm-%j"},
		{"/scratch/%j", "/scratch/%j.d"}, // one parent
		{"/scratch/slurm-%j", "/local/job-%j-tmp"}, // two parents
		{"/vast/scratch/u/%j-work"},
	} {
		if err := Validate(ok); err != nil {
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
		if err := Validate([]string{bad}); err == nil {
			t.Errorf("%q: valid, want an error", bad)
		}
	}
	if err := Validate([]string{"/scratch/%j", "/scratch/%j"}); err == nil {
		t.Error("listed twice: valid, want an error")
	}
	// A parent inside another's would be hidden by its view
	if err := Validate([]string{"/scratch/%j", "/scratch/sub/%j"}); err == nil {
		t.Error("nested parents: valid, want an error")
	}
	if err := Validate(make([]string, MAX_DIRS+1)); err == nil {
		t.Error("too many: valid, want an error")
	}
}

func TestMatchesExpand(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"/scratch/slurm-%j", "/scratch/slurm-12", true},
		{"/scratch/slurm-%j", "/scratch/slurm-", false},
		{"/scratch/slurm-%j", "/scratch/slurm-12x", false},
		{"/scratch/slurm-%j", "/scratch/slurm-1/2", false},
		{"/scratch/slurm-%j", "/other/slurm-12", false},
		{"/scratch/slurm-%j", "/scratch/slurm-../x", false},
		{"/scratch/job-%j.d", "/scratch/job-7.d", true},
		{"/scratch/job-%j.d", "/scratch/job-7", false},
		{"/scratch/%j", "/scratch/42", true},
	} {
		if got := Matches(c.pattern, c.path); got != c.want {
			t.Errorf("Matches(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
	if got := Expand("/scratch/slurm-%j", 31); got != "/scratch/slurm-31" {
		t.Errorf("Expand = %q", got)
	}
}
