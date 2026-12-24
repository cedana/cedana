package apptainer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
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

// T16 with a real container: CEDANA_TEST_USERNS is "<payload>,<starter>,<job>,<sif>" of a
// running apptainer exec --userns container of the test user. PrepareApptainerForDump must
// refuse it before CRIU starts and send no signal.
func TestPrepareApptainerForDumpRefusesRealUserNamespace(t *testing.T) {
	env := os.Getenv("CEDANA_TEST_USERNS")
	if env == "" {
		t.Skip("CEDANA_TEST_USERNS is not set")
	}
	f := strings.Split(env, ",")
	payload, _ := strconv.Atoi(f[0])
	starter, _ := strconv.Atoi(f[1])
	job, _ := strconv.Atoi(f[2])
	origRec, origSig, origNs := recordDir, signalProcessFn, nsenterPath
	defer func() { recordDir, signalProcessFn, nsenterPath = origRec, origSig, origNs }()
	recordDir = t.TempDir()
	nsenterPath = filepath.Join(t.TempDir(), "cedana-nsenter") // never run: the refusal comes first
	if err := os.WriteFile(nsenterPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	setupTrustedApptainerConfig(t, true, uint32(os.Getuid()))
	setupFakeCriuBundle(t, filepath.Join(t.TempDir(), "criu-bundle"), uint32(os.Getuid()))
	signalled := false
	signalProcessFn = func(int, syscall.Signal) error { signalled = true; return nil }

	raw, _ := json.Marshal(launchRecord{Version: 1, JobID: f[2], StarterPID: starter, Binary: "apptainer",
		Subcommand: "exec", ContainerArgs: []string{"--userns"}, ImagePath: f[3], WorkDir: "/tmp"})
	if err := os.WriteFile(filepath.Join(recordDir, "cedana-apptainer-"+f[2]+"-"+f[1]+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())
	called := false
	_, err := PrepareApptainerForDump(func(context.Context, types.Opts, *daemon.DumpResp, *daemon.DumpReq) (func() <-chan int, error) {
		called = true
		return nil, nil
	})(context.Background(),
		types.Opts{CRIU: criu_client.MakeCriu(), CRIUCallback: &criu_client.NotifyCallbackMulti{}, DumpFs: afero.NewMemMapFs()},
		&daemon.DumpResp{State: &daemon.ProcessState{UIDs: []uint32{uid}, GIDs: []uint32{uint32(os.Getgid())}}},
		&daemon.DumpReq{
			Criu:    &criu_proto.CriuOpts{ImagesDir: proto.String(t.TempDir()), LeaveRunning: proto.Bool(false)},
			Details: &daemon.Details{Slurm: &slurmpb.Slurm{JobID: uint32(job), PID: uint32(payload)}},
		})
	t.Logf("PrepareApptainerForDump: %v", err)
	if err == nil || !strings.Contains(err.Error(), "does not join") || called || signalled {
		t.Fatalf("err=%v next called=%v signalled=%v, want a refusal before CRIU and no signal", err, called, signalled)
	}
}
