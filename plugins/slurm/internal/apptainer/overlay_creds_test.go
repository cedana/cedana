package apptainer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"buf.build/gen/go/cedana/cedana/protocolbuffers/go/daemon"
	slurmpb "buf.build/gen/go/cedana/cedana/protocolbuffers/go/plugins/slurm"
	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	criu_client "github.com/cedana/cedana/pkg/criu"
	"github.com/cedana/cedana/pkg/types"
	"github.com/spf13/afero"
	"google.golang.org/protobuf/proto"
)

const credsJobUID = 1001

func chownTree(dir string, uid int) error {
	return filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, uid)
	})
}

// T12: as root with a job UID that is not 0, PrepareApptainerForDump fails on a launch record
// that names a 0700 directory of a different UID. PostDumpFunc writes rw-layer files and
// apptainer_container.json that the job UID owns, and it fails with the file name when the
// upper directory has a 0600 file of a different UID.
func TestOverlayDumpUsesJobCredentials(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root: run in the test node")
	}
	origProc, origRec, origNs, origSig := procRoot, recordDir, nsenterPath, signalProcessFn
	defer func() { procRoot, recordDir, nsenterPath, signalProcessFn = origProc, origRec, origNs, origSig }()
	signalProcessFn = func(int, syscall.Signal) error { return nil }

	base, err := os.MkdirTemp("/var/tmp", "ovl-creds-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	mkdir := func(p string, mode os.FileMode, uid int) string {
		t.Helper()
		if err := os.MkdirAll(p, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(p, uid, uid); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mkdir(base, 0o755, 0)
	procRoot = mkdir(filepath.Join(base, "proc"), 0o755, 0)
	recordDir = mkdir(filepath.Join(base, "rec"), 0o755, 0)
	nsenterPath = filepath.Join(base, "cedana-nsenter")
	if err := os.WriteFile(nsenterPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	setupTrustedApptainerConfig(t, true, 0)
	setupFakeCriuBundle(t, filepath.Join(base, "criu-bundle"), 0)

	uid := uint32(credsJobUID)
	setupFakeProc(t, procRoot, 499, 1, "cedana-slurm-ta", uid)
	setupFakeProc(t, procRoot, 500, 499, "bash", uid)
	starterDir := setupFakeProc(t, procRoot, 501, 500, "starter-suid", 0)
	payloadDir := setupFakeProc(t, procRoot, 502, 501, "sh", uid)
	fuseDir := setupFakeProc(t, procRoot, 503, 501, "fuse-overlayfs", uid)
	ns := map[string]string{"pid": "pid:[1]", "ipc": "ipc:[2]", "uts": "uts:[3]", "net": "net:[4]", "user": "user:[5]"}
	setFakeNsLinks(t, filepath.Join(procRoot, "500"), ns)
	setFakeNsLinks(t, payloadDir, ns)
	write := func(p, c string, mode os.FileMode, owner int) {
		t.Helper()
		if err := os.WriteFile(p, []byte(c), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(p, owner, owner); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(payloadDir, "mountinfo"), "1 2 0:9 / / rw - fuse fuse rw,user_id=1001\n", 0o644, 0)
	imgRel := "var/lib/apptainer/mnt/session/overlay-images/0"
	write(filepath.Join(fuseDir, "cmdline"), "fuse-overlayfs\x00-o\x00upperdir=/"+imgRel+"/upper\x00/m\x00", 0o644, 0)

	// The job's overlay directory, and a 0700 directory of another user with an upper/.
	ovDir := mkdir(filepath.Join(base, "job-ovl"), 0o755, int(uid))
	upper := mkdir(filepath.Join(ovDir, "upper"), 0o755, int(uid))
	write(filepath.Join(upper, "notes.txt"), "job data", 0o644, int(uid))
	other := mkdir(filepath.Join(base, "other-ovl"), 0o700, int(uid)+1)
	mkdir(filepath.Join(other, "upper"), 0o755, int(uid)+1)
	write(filepath.Join(other, "upper", "secret"), "secret of another user", 0o600, int(uid)+1)
	mkdir(filepath.Dir(filepath.Join(starterDir, "root", imgRel)), 0o755, 0)
	if err := os.Symlink(ovDir, filepath.Join(starterDir, "root", imgRel)); err != nil {
		t.Fatal(err)
	}
	sif := filepath.Join(base, "job.sif")
	write(sif, "sif", 0o644, 0)

	dump := func(overlayDir string) (*criu_client.NotifyCallbackMulti, string, error) {
		rec := launchRecord{Version: 1, JobID: "910", StarterPID: 501, Binary: "/usr/bin/apptainer", Subcommand: "exec",
			ContainerArgs: []string{"--overlay", overlayDir}, ImagePath: sif, WorkDir: "/tmp"}
		raw, _ := json.Marshal(rec)
		write(filepath.Join(recordDir, "cedana-apptainer-910-501.json"), string(raw), 0o600, int(uid))
		images := mkdir(filepath.Join(base, "images-"+filepath.Base(overlayDir)), 0o700, int(uid))
		cb := &criu_client.NotifyCallbackMulti{}
		opts := types.Opts{CRIU: criu_client.MakeCriu(), CRIUCallback: cb, DumpFs: afero.NewBasePathFs(afero.NewOsFs(), images)}
		req := &daemon.DumpReq{
			Criu:    &criu_proto.CriuOpts{ImagesDir: proto.String(images), LeaveRunning: proto.Bool(true)},
			Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: 910, PID: 502}},
		}
		resp := &daemon.DumpResp{State: &daemon.ProcessState{UIDs: []uint32{uid}, GIDs: []uint32{uid}}}
		_, err := PrepareApptainerForDump(func(context.Context, types.Opts, *daemon.DumpResp, *daemon.DumpReq) (func() <-chan int, error) {
			return nil, nil
		})(context.Background(), opts, resp, req)
		return cb, images, err
	}

	// A launch record that names the directory of another user: the engine reads nothing.
	if _, _, err := dump(other); err == nil {
		t.Fatal("a launch record that names a 0700 directory of another user must fail the dump")
	}

	cb, images, err := dump(ovDir)
	if err != nil {
		t.Fatalf("dump of the job's own overlay: %v", err)
	}
	// The CRIU dump handler gives the images directory to the job user before CRIU starts.
	if err := chownTree(images, int(uid)); err != nil {
		t.Fatal(err)
	}
	if err := cb.PostDump(context.Background(), nil); err != nil {
		t.Fatalf("PostDump: %v", err)
	}
	entries, _ := os.ReadDir(images)
	if len(entries) == 0 {
		t.Fatal("PostDump wrote nothing")
	}
	for _, e := range entries {
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(images, e.Name()), &st); err != nil {
			t.Fatal(err)
		}
		if st.Uid != uid || st.Gid != uid {
			t.Errorf("%s has owner %d:%d, want %d:%d", e.Name(), st.Uid, st.Gid, uid, uid)
		}
	}

	// A 0600 file of another UID in the upper directory fails the dump and names the file.
	write(filepath.Join(upper, "root-only"), "x", 0o600, int(uid)+1)
	cb, images, err = dump(ovDir)
	if err != nil {
		t.Fatalf("dump: %v", err)
	}
	if err := chownTree(images, int(uid)); err != nil {
		t.Fatal(err)
	}
	err = cb.PostDump(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "root-only") {
		t.Fatalf("PostDump with an unreadable file: %v, want an error that names root-only", err)
	}
}
