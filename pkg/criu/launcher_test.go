package criu

import (
	"context"
	"os"
	"testing"

	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
)

type stubSession struct {
	cmd SwrkCommand
}

func (s *stubSession) Command() SwrkCommand                                             { return s.cmd }
func (s *stubSession) OnStarted(context.Context, *os.Process)                           {}
func (s *stubSession) PrepareOpts(o *criu_proto.CriuOpts) (*criu_proto.CriuOpts, error) { return o, nil }
func (s *stubSession) OnResponse(*criu_proto.CriuResp) (*RestoredProcess, error)        { return nil, nil }
func (s *stubSession) Close()                                                           {}

type stubLauncher struct {
	cmd SwrkCommand
}

func (l *stubLauncher) Open(criu_proto.CriuReqType, int) (SwrkSession, error) {
	return &stubSession{cmd: l.cmd}, nil
}
func (l *stubLauncher) EntersNamespace(string) bool { return false }

func TestBuildSwrkCmdSetpgid(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	c := MakeCriu()
	cmd, err := c.buildSwrkCmd(context.Background(), criu_proto.CriuReqType_DUMP, devNull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Setpgid {
		t.Fatalf("default buildSwrkCmd Setpgid = %v, want false", cmd.SysProcAttr)
	}

	c.SetLauncher(&stubLauncher{cmd: SwrkCommand{
		Bin:      "/bin/true",
		Detached: true,
		Setpgid:  true,
	}})
	cmd, err = c.buildSwrkCmd(context.Background(), criu_proto.CriuReqType_RESTORE, devNull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("buildSwrkCmd Setpgid = %v, want true", cmd.SysProcAttr)
	}
	if cmd.SysProcAttr.Pdeathsig != 0 {
		t.Fatalf("detached buildSwrkCmd Pdeathsig = %v, want 0", cmd.SysProcAttr.Pdeathsig)
	}
}
