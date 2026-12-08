package criu

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
)

func TestNsWrapCommandAndReqTypes(t *testing.T) {
	c := MakeCriu()
	c.SetMountNamespaceWrapper("/usr/libexec/cedana/cedana-nsenter", 1234, "/host/ckpt", "/dev/shm/.cedana-abc")

	bin, args := c.nsWrap.swrkCommand(3)
	if bin != "/usr/libexec/cedana/cedana-nsenter" {
		t.Fatalf("bin=%q", bin)
	}
	wantPhase1 := []string{"1234", "/host/ckpt", "/dev/shm/.cedana-abc", "--", "swrk", "3"}
	if !slices.Equal(args, wantPhase1) {
		t.Fatalf("phase1 args=%v want %v", args, wantPhase1)
	}

	c.SetNamespaceWrapper("/usr/libexec/cedana/cedana-nsenter", 1234, "/host/ckpt", "/dev/shm/.cedana-abc", []string{"user", "net", "ipc", "uts", "pid", "mnt"})
	c.SetTargetPIDOverride(30)
	if !c.nsWrap.hasPIDNs() {
		t.Fatal("expected hasPIDNs() == true")
	}
	if c.nsWrap.targetPIDOverride != 30 {
		t.Fatalf("targetPIDOverride=%d want 30", c.nsWrap.targetPIDOverride)
	}
	_, args = c.nsWrap.swrkCommand(4)
	wantPhase2 := []string{"1234", "/host/ckpt", "/dev/shm/.cedana-abc", "user,net,ipc,uts,pid,mnt", "--", "swrk", "4"}
	if !slices.Equal(args, wantPhase2) {
		t.Fatalf("phase2 args=%v want %v", args, wantPhase2)
	}

	if isWrappedReqType(criu.CriuReqType_VERSION) {
		t.Fatal("VERSION must not be wrapped by cedana-nsenter")
	}
	if !isWrappedReqType(criu.CriuReqType_DUMP) || !isWrappedReqType(criu.CriuReqType_RESTORE) {
		t.Fatal("DUMP and RESTORE must be wrapped")
	}
}

func TestExternalsToConfigInDir(t *testing.T) {
	hostDir := t.TempDir()
	wireDir := "/dev/shm/.cedana-xyz/ckpt"

	opts := &criu.CriuOpts{
		External: []string{"mnt[/scratch]:scratch", "net[1234]:extNet"},
	}
	hostPath, err := externalsToConfigInDir(opts, hostDir, wireDir)
	if err != nil {
		t.Fatalf("externalsToConfigInDir: %v", err)
	}
	defer os.Remove(hostPath)

	if filepath.Dir(hostPath) != hostDir {
		t.Fatalf("hostPath=%q not inside %q", hostPath, hostDir)
	}
	wantWire := filepath.Join(wireDir, filepath.Base(hostPath))
	if opts.GetConfigFile() != wantWire {
		t.Fatalf("ConfigFile=%q want %q", opts.GetConfigFile(), wantWire)
	}
	if len(opts.External) != 0 {
		t.Fatalf("expected all safe externals moved to config file, got %v", opts.External)
	}
	data, err := os.ReadFile(hostPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "external mnt[/scratch]:scratch\n") {
		t.Fatalf("unexpected config content:\n%s", data)
	}
}
