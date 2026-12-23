package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

const jobUID, jobGID = 1001, 1001

// T10: as root, RunAsJobUser gives fn a thread that cannot read a root:root 0600 file or a
// 0700 directory of a different UID, and a file that fn creates has the UID and GID of the
// job. After 200 calls each goroutine reads the file of root. As a user that is not root,
// fn runs directly.
func TestRunAsJobUser(t *testing.T) {
	if os.Getuid() != 0 {
		ran := false
		if err := RunAsJobUser(jobUID, jobGID, nil, func() error { ran = true; return nil }); err != nil || !ran {
			t.Fatalf("not root: ran=%v err=%v", ran, err)
		}
		t.Skip("the credential checks need root: run in the test node")
	}
	base, err := os.MkdirTemp("/var/tmp", "fsuser-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	must(t, os.Chmod(base, 0o755))
	secret := filepath.Join(base, "secret")
	must(t, os.WriteFile(secret, []byte("s"), 0o600))
	other := filepath.Join(base, "other")
	must(t, os.Mkdir(other, 0o700))
	must(t, os.Chown(other, jobUID+1, jobGID+1))
	out := filepath.Join(base, "out")
	must(t, os.Mkdir(out, 0o700))
	must(t, os.Chown(out, jobUID, jobGID))

	err = RunAsJobUser(jobUID, jobGID, nil, func() error {
		if _, err := os.ReadFile(secret); !errors.Is(err, os.ErrPermission) {
			t.Errorf("read root 0600 file: %v, want permission denied", err)
		}
		if _, err := os.ReadDir(other); !errors.Is(err, os.ErrPermission) {
			t.Errorf("list 0700 directory of another UID: %v, want permission denied", err)
		}
		if err := os.WriteFile(filepath.Join(base, "rootdir-file"), nil, 0o644); !errors.Is(err, os.ErrPermission) {
			t.Errorf("create in a root 0755 directory: %v, want permission denied", err)
		}
		return os.WriteFile(filepath.Join(out, "rw-layer-0.img"), []byte("x"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	must(t, syscall.Stat(filepath.Join(out, "rw-layer-0.img"), &st))
	if st.Uid != jobUID || st.Gid != jobGID {
		t.Fatalf("file of fn has owner %d:%d, want %d:%d", st.Uid, st.Gid, jobUID, jobGID)
	}

	for i := 0; i < 200; i++ {
		if err := RunAsJobUser(jobUID, jobGID, []uint32{jobGID}, func() error {
			if _, err := os.ReadFile(secret); err == nil {
				return errors.New("fn read the file of root")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	errc := make(chan error, 2000)
	for i := 0; i < 2000; i++ {
		go func() { _, err := os.ReadFile(secret); errc <- err }()
	}
	for i := 0; i < 2000; i++ {
		if err := <-errc; err != nil {
			t.Fatalf("a goroutine after RunAsJobUser cannot read the file of root: %v", err)
		}
	}
	if err := RunAsJobUser(0, 0, nil, func() error { _, err := os.ReadFile(secret); return err }); err != nil {
		t.Fatalf("a root job runs fn as root: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
