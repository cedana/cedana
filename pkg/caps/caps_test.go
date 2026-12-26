package caps

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPermittedHave(t *testing.T) {
	const status = "Name:\tcedana\nCapInh:\t0000000000000000\nCapPrm:\t0000000000080000\nCapEff:\t0000000000080000\n"
	if !PermittedHave(strings.NewReader(status), unix.CAP_SYS_PTRACE) {
		t.Error("expected CAP_SYS_PTRACE (bit 19) to be found in CapPrm 0x80000")
	}
	if PermittedHave(strings.NewReader(status), unix.CAP_SYS_ADMIN) {
		t.Error("expected CAP_SYS_ADMIN not to be found")
	}
	if PermittedHave(strings.NewReader("Name:\tcedana\n"), unix.CAP_SYS_PTRACE) {
		t.Error("expected no CapPrm line to mean no")
	}
	if PermittedHave(strings.NewReader("CapPrm:\tnot-hex\n"), unix.CAP_SYS_PTRACE) {
		t.Error("expected an unreadable CapPrm to mean no")
	}
}

func TestHasPermittedReadsOurOwn(t *testing.T) {
	var data [2]unix.CapUserData
	if err := unix.Capget(&unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}, &data[0]); err != nil {
		t.Fatal(err)
	}
	if want := data[0].Permitted&(1<<unix.CAP_SYS_PTRACE) != 0; HasPermitted(unix.CAP_SYS_PTRACE) != want {
		t.Errorf("CAP_SYS_PTRACE permitted: %v, the kernel says %v", !want, want)
	}
}

func TestSetFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	err := SetFile(path, unix.CAP_SYS_PTRACE, unix.CAP_CHECKPOINT_RESTORE)
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOTSUP) {
		t.Skipf("only root can, where the filesystem keeps them: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 64)
	n, err := unix.Getxattr(path, "security.capability", data)
	if err != nil {
		t.Fatal(err)
	}
	// As setcap cap_sys_ptrace,cap_checkpoint_restore=ep writes them
	if want := "\x01\x00\x00\x02\x00\x00\x08\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00"; string(data[:n]) != want {
		t.Errorf("got % x, want % x", data[:n], want)
	}
}
