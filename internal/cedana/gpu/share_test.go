package gpu

import (
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
)

func TestShareWithJob(t *testing.T) {
	id := "test-" + uuid.NewString()
	seg := fmt.Sprintf(CONTROLLER_SHM_FILE_FORMATTER, id)
	dir := fmt.Sprintf(CONTROLLER_MISC_DIR_FORMATTER, id)
	if err := os.WriteFile(seg, nil, 0o600); err != nil {
		t.Skipf("cannot create %s: %v", seg, err)
	}
	t.Cleanup(func() { os.Remove(seg); os.Remove(dir) })
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mode := func(path string) os.FileMode {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Mode().Perm()
	}
	for _, tc := range []struct {
		jobType  string
		seg, dir os.FileMode
	}{
		{"process", 0o660, 0o770},
		{"slurm", 0o660, 0o770},
		{"runc", 0o666, 0o777},
	} {
		if err := ShareWithJob(id, tc.jobType, uint32(os.Getuid()), uint32(os.Getgid())); err != nil {
			t.Fatalf("%s: %v", tc.jobType, err)
		}
		if mode(seg) != tc.seg || mode(dir) != tc.dir {
			t.Errorf("%s: segment %o, directory %o; want %o, %o", tc.jobType, mode(seg), mode(dir), tc.seg, tc.dir)
		}
	}
}
