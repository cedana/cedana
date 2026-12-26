package user

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOwnsTree(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	user := &syscall.Credential{Uid: 65534, Gid: 65534}
	for name, tc := range map[string]struct {
		as     *syscall.Credential
		script string
		owns   bool
	}{
		"the user's, with a child and a zombie": {user, "sleep 60 & sh -c 'exit' & exec sleep 60", true},
		"root's":                                {nil, "exec sleep 60", false},
		"another user's":                        {&syscall.Credential{Uid: 65533, Gid: 65534}, "exec sleep 60", false},
		// Its memory may hold what its user can't read: the kernel shows it to root alone
		"the user's, from a binary only root reads": {user, "exec ./unreadable 60", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, dir := range []string{dir, filepath.Dir(dir)} { // for the user to be in
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			sleep, err := exec.LookPath("sleep")
			if err != nil {
				t.Fatal(err)
			}
			binary, err := os.ReadFile(sleep)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dir+"/unreadable", binary, 0o711); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", tc.script)
			cmd.Dir = dir
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: tc.as, Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Wait()
			defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			time.Sleep(200 * time.Millisecond)
			if err := OwnsTree(user, uint32(cmd.Process.Pid)); (err == nil) != tc.owns {
				t.Errorf("OwnsTree = %v, want nil: %v", err, tc.owns)
			}
		})
	}
}
