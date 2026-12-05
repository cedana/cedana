package scratch

import "testing"

func TestValidate(t *testing.T) {
	for _, ok := range []string{"/scratch/slurm-%j", "/scratch/%j.d", "/vast/scratch/u/%j-work"} {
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
	} {
		if err := Validate(bad); err == nil {
			t.Errorf("%q: valid, want an error", bad)
		}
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
